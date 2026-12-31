package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const (
	segmentFrameMagic       = uint32(0x47455350) // PSEG
	segmentHeaderSize       = 24
	segmentFramingVersion   = 1
	segmentCodecZstd        = 1
	segmentMaxFrame         = 32 << 20
	segmentMaxEncoded       = segmentMaxFrame + (1 << 20)
	segmentTargetBytes      = 4 << 20 // rotate by compressed size; a single large txn is indivisible
	segmentPayloadVersion   = 1
	segmentRecordVersion    = 1
	segmentRecordHeaderSize = 8
	segmentMaxRecords       = 65536
	segmentMaxExtensions    = 1 << 20
	segmentLogType          = 1
	// Values 2 and 3 are reserved for metrics and traces; this reader rejects them.
	segmentCheckpointType = 16
	segmentDeleteType     = 17
)

var segmentCRC = crc32.MakeTable(crc32.Castagnoli)

type segmentRecord struct {
	key, level string
	ts         int64
	raw        []byte
	extension  []byte // versioned optional log extensions, preserved on compaction
}

type segmentCheckpoint struct {
	path  string
	state []byte // nil means reset
}

type segmentDelete struct {
	kind   byte // 0 none, 1 all, 2 before, 3 level, 4 explicit keys
	cutoff int64
	level  string
	keys   []string
}

type segmentTxn struct {
	records     []segmentRecord
	checkpoints []segmentCheckpoint
	delete      segmentDelete
}

// The fixed 16 hexadecimal digits are the signed nanoseconds biased into
// unsigned order. Lexical comparison therefore orders every representable
// timestamp correctly, including negative nanos and different digit counts.
func segmentKeyPrefix(ts int64) string {
	const hex = "0123456789abcdef"
	var b [17]byte
	n := uint64(ts) ^ (uint64(1) << 63)
	for i := 15; i >= 0; i-- {
		b[i] = hex[n&15]
		n >>= 4
	}
	b[16] = ':'
	return string(b[:])
}
func segmentLogKey(ts int64, id string) string {
	return segmentKeyPrefix(ts) + id
}

func makeSegmentRecord(e *LogEntry) (segmentRecord, error) {
	if e == nil {
		return segmentRecord{}, errors.New("nil log entry")
	}
	raw, err := e.ToJSON()
	if err != nil {
		return segmentRecord{}, err
	}
	if err := ValidateTimestamp(e.Timestamp); err != nil {
		return segmentRecord{}, err
	}
	ts := e.Timestamp.UnixNano()
	return segmentRecord{key: segmentLogKey(ts, e.ID), level: e.Level, ts: ts, raw: raw}, nil
}

type payloadBuilder struct {
	data []byte
	err  error
}

func (w *payloadBuilder) bound(n int) bool {
	if w.err != nil {
		return false
	}
	if n < 0 || n > segmentMaxFrame-len(w.data) {
		w.err = errors.New("transaction exceeds frame bound")
		return false
	}
	return true
}
func (w *payloadBuilder) byte(x byte) {
	if w.bound(1) {
		w.data = append(w.data, x)
	}
}
func (w *payloadBuilder) u16(x uint16) {
	if w.bound(2) {
		w.data = binary.LittleEndian.AppendUint16(w.data, x)
	}
}
func (w *payloadBuilder) u32(x int) {
	if x < 0 || x > segmentMaxFrame {
		w.err = errors.New("transaction exceeds frame bound")
		return
	}
	if w.bound(4) {
		w.data = binary.LittleEndian.AppendUint32(w.data, uint32(x))
	}
}
func (w *payloadBuilder) i64(x int64) {
	if w.bound(8) {
		w.data = binary.LittleEndian.AppendUint64(w.data, uint64(x))
	}
}
func (w *payloadBuilder) bytes(x []byte) {
	w.u32(len(x))
	if w.bound(len(x)) {
		w.data = append(w.data, x...)
	}
}
func (w *payloadBuilder) str(x string) { w.bytes([]byte(x)) }

// Each typed record is independently length-delimited. Unknown types, versions,
// or flags fail closed because dropping them could lose data or progress.
func (w *payloadBuilder) record(kind byte, body func()) {
	start := len(w.data)
	w.byte(kind)
	w.byte(segmentRecordVersion)
	w.u16(0)
	w.u32(0)
	body()
	if w.err == nil {
		binary.LittleEndian.PutUint32(w.data[start+4:start+8], uint32(len(w.data)-start-segmentRecordHeaderSize))
	}
}

// Optional per-log additions have a tag (high bit signifies mandatory) and a
// length-delimited value. Unknown optional tags are preserved as opaque bytes;
// unknown mandatory tags fail closed. No other record is silently ignored.
func validateLogExtensions(data []byte) error {
	if len(data) > segmentMaxExtensions {
		return errors.New("log extension exceeds bound")
	}
	for len(data) > 0 {
		if len(data) < 6 {
			return io.ErrUnexpectedEOF
		}
		tag := binary.LittleEndian.Uint16(data[:2])
		n := binary.LittleEndian.Uint32(data[2:6])
		if tag == 0 || tag&0x8000 != 0 {
			return errors.New("unknown mandatory or invalid log extension")
		}
		data = data[6:]
		if uint64(n) > uint64(len(data)) {
			return io.ErrUnexpectedEOF
		}
		data = data[int(n):]
	}
	return nil
}
func encodeSegmentTxn(tx segmentTxn) ([]byte, error) {
	w := payloadBuilder{}
	count := len(tx.records) + len(tx.checkpoints)
	if tx.delete.kind != 0 {
		count++
	}
	if count == 0 || count > segmentMaxRecords {
		return nil, errors.New("transaction record count outside bounds")
	}
	w.byte(segmentPayloadVersion)
	w.u32(count)
	for _, r := range tx.records {
		if err := validateLogExtensions(r.extension); err != nil {
			return nil, err
		}
		w.record(segmentLogType, func() {
			w.i64(r.ts)
			w.str(r.key)
			w.str(r.level)
			w.bytes(r.raw)
			w.bytes(r.extension)
		})
	}
	for _, c := range tx.checkpoints {
		w.record(segmentCheckpointType, func() {
			w.str(c.path)
			w.bytes(c.state)
		})
	}
	if tx.delete.kind != 0 {
		w.record(segmentDeleteType, func() {
			w.byte(tx.delete.kind)
			switch tx.delete.kind {
			case 1:
			case 2:
				w.i64(tx.delete.cutoff)
			case 3:
				w.str(tx.delete.level)
			case 4:
				if len(tx.delete.keys) > segmentMaxRecords {
					w.err = errors.New("too many deletion keys")
					return
				}
				w.u32(len(tx.delete.keys))
				for _, k := range tx.delete.keys {
					w.str(k)
				}
			default:
				w.err = errors.New("invalid delete operation")
			}
		})
	}
	if w.err != nil {
		return nil, w.err
	}
	return w.data, nil
}

type payloadReader struct {
	data []byte
	at   int
	err  error
}

func (r *payloadReader) take(n int) []byte {
	if r.err != nil {
		return nil
	}
	if n < 0 || n > len(r.data)-r.at {
		r.err = io.ErrUnexpectedEOF
		return nil
	}
	p := r.data[r.at : r.at+n]
	r.at += n
	return p
}
func (r *payloadReader) byte() byte {
	v := r.take(1)
	if v == nil {
		return 0
	}
	return v[0]
}
func (r *payloadReader) u32() int {
	v := r.take(4)
	if v == nil {
		return 0
	}
	n := binary.LittleEndian.Uint32(v)
	if n > segmentMaxFrame {
		r.err = errors.New("invalid frame length")
		return 0
	}
	return int(n)
}
func (r *payloadReader) i64() int64 {
	v := r.take(8)
	if v == nil {
		return 0
	}
	return int64(binary.LittleEndian.Uint64(v))
}
func (r *payloadReader) bytes() []byte { return r.take(r.u32()) }
func (r *payloadReader) str() string   { return string(r.bytes()) }

func decodeSegmentTxn(data []byte) (segmentTxn, error) {
	r := payloadReader{data: data}
	var tx segmentTxn
	if len(data) > segmentMaxFrame || r.byte() != segmentPayloadVersion {
		return tx, errors.New("unrecognised or oversized segment transaction")
	}
	n := r.u32()
	if n <= 0 || n > segmentMaxRecords || n > (len(data)-r.at)/segmentRecordHeaderSize {
		return tx, errors.New("invalid transaction record count")
	}
	// Log, then checkpoint, then one deletion is the canonical operation
	// order used by apply; reject out-of-order records rather than reordering.
	var phase byte
	for i := 0; i < n; i++ {
		kind := r.byte()
		version := r.byte()
		flags := r.take(2)
		body := r.bytes()
		if r.err != nil {
			return tx, r.err
		}
		if version != segmentRecordVersion || binary.LittleEndian.Uint16(flags) != 0 {
			return tx, errors.New("unknown segment record version or flags")
		}
		if kind < phase || phase == segmentDeleteType {
			return tx, errors.New("invalid segment record order")
		}
		phase = kind
		b := payloadReader{data: body}
		switch kind {
		case segmentLogType:
			v := segmentRecord{ts: b.i64(), key: b.str(), level: b.str(), raw: b.bytes(), extension: b.bytes()}
			if b.err != nil {
				return tx, b.err
			}
			prefix := segmentKeyPrefix(v.ts)
			if !strings.HasPrefix(v.key, prefix) || len(v.raw) == 0 {
				return tx, errors.New("invalid indexed record")
			}
			if err := validateLogExtensions(v.extension); err != nil {
				return tx, err
			}
			if tx.records == nil {
				tx.records = make([]segmentRecord, 0, n)
			}
			tx.records = append(tx.records, v)
		case segmentCheckpointType:
			p := b.str()
			v := b.bytes()
			if len(v) == 0 {
				v = nil
			}
			tx.checkpoints = append(tx.checkpoints, segmentCheckpoint{path: p, state: v})
		case segmentDeleteType:
			tx.delete.kind = b.byte()
			switch tx.delete.kind {
			case 1:
			case 2:
				tx.delete.cutoff = b.i64()
			case 3:
				tx.delete.level = b.str()
			case 4:
				k := b.u32()
				if k > segmentMaxRecords || k > (len(body)-b.at)/4 {
					return tx, errors.New("invalid deletion count")
				}
				tx.delete.keys = make([]string, 0, k)
				for i := 0; i < k; i++ {
					tx.delete.keys = append(tx.delete.keys, b.str())
				}
			default:
				return tx, errors.New("invalid delete kind")
			}
		default:
			return tx, fmt.Errorf("unknown segment record type %d", kind)
		}
		if b.err != nil {
			return tx, b.err
		}
		if b.at != len(body) {
			return tx, errors.New("trailing typed record data")
		}
	}
	if r.err != nil || r.at != len(data) {
		return tx, errors.New("invalid or trailing transaction data")
	}
	return tx, nil
}

type segmentFrame struct {
	file         string
	offset       int64
	encoded, raw int
	checksum     uint32
	minTS, maxTS int64
	live         int
}

// Header layout little-endian: magic, framing version, codec ID,
// reserved uint16 flags, encoded bytes, uncompressed bytes, CRC32C of
// compressed payload, CRC32C of the first 20 header bytes. A valid header
// is necessary before an incomplete payload can be recognised as a torn tail.
func frameHeader(encoded, raw int, checksum uint32) []byte {
	var h [segmentHeaderSize]byte
	binary.LittleEndian.PutUint32(h[0:4], segmentFrameMagic)
	h[4] = segmentFramingVersion
	h[5] = segmentCodecZstd
	binary.LittleEndian.PutUint32(h[8:12], uint32(encoded))
	binary.LittleEndian.PutUint32(h[12:16], uint32(raw))
	binary.LittleEndian.PutUint32(h[16:20], checksum)
	binary.LittleEndian.PutUint32(h[20:24], crc32.Checksum(h[:20], segmentCRC))
	return h[:]
}

func parseFrameHeader(h []byte) (encoded, raw int, checksum uint32, err error) {
	if len(h) != segmentHeaderSize || binary.LittleEndian.Uint32(h[:4]) != segmentFrameMagic {
		return 0, 0, 0, errors.New("invalid frame header")
	}
	if crc32.Checksum(h[:20], segmentCRC) != binary.LittleEndian.Uint32(h[20:24]) {
		return 0, 0, 0, errors.New("frame header checksum mismatch")
	}
	if h[4] != segmentFramingVersion || h[5] != segmentCodecZstd || binary.LittleEndian.Uint16(h[6:8]) != 0 {
		return 0, 0, 0, errors.New("unknown frame version, codec, or flags")
	}
	encoded = int(binary.LittleEndian.Uint32(h[8:12]))
	raw = int(binary.LittleEndian.Uint32(h[12:16]))
	checksum = binary.LittleEndian.Uint32(h[16:20])
	if encoded <= 0 || encoded > segmentMaxEncoded || raw <= 0 || raw > segmentMaxFrame {
		return 0, 0, 0, errors.New("frame size outside bounds")
	}
	return
}

// Recheck the header and payload at every read; do not accept unknown formats,
// mutable length metadata, oversized decoded payloads, or corrupted blocks.
func readSegmentFrame(f *os.File, meta segmentFrame, dec *zstd.Decoder) (segmentTxn, error) {
	return readSegmentFrameWithScratch(f, meta, dec, nil)
}

// Scratch is owned only by the serial replay loop. A returned transaction's
// raw record and checkpoint bytes borrow the decoded buffer until the next
// read; apply must consume it immediately and clone retained checkpoint state.
// Unusually large frames are not retained in the scratch buffers.
type segmentReplayScratch struct {
	block, decoded []byte
}

const replayScratchLimit = 1 << 20

func replayBuffer(buf *[]byte, n int) []byte {
	if n > replayScratchLimit {
		return make([]byte, n)
	}
	if cap(*buf) < n {
		*buf = make([]byte, n)
	}
	return (*buf)[:n]
}

func readSegmentFrameWithScratch(f *os.File, meta segmentFrame, dec *zstd.Decoder, scratch *segmentReplayScratch) (segmentTxn, error) {
	var zero segmentTxn
	if meta.encoded <= 0 || meta.encoded > segmentMaxEncoded || meta.raw <= 0 || meta.raw > segmentMaxFrame {
		return zero, errors.New("frame metadata outside bounds")
	}
	var block []byte
	if scratch == nil {
		block = make([]byte, segmentHeaderSize+meta.encoded)
	} else {
		block = replayBuffer(&scratch.block, segmentHeaderSize+meta.encoded)
	}
	if _, err := f.ReadAt(block, meta.offset); err != nil {
		return zero, err
	}
	n, raw, sum, err := parseFrameHeader(block[:segmentHeaderSize])
	if err != nil {
		return zero, err
	}
	if n != meta.encoded || raw != meta.raw || sum != meta.checksum {
		return zero, errors.New("frame header changed since indexing")
	}
	encoded := block[segmentHeaderSize:]
	if crc32.Checksum(encoded, segmentCRC) != meta.checksum {
		return zero, errors.New("compressed frame checksum mismatch")
	}
	var dst []byte
	if scratch == nil {
		dst = make([]byte, 0, meta.raw)
	} else {
		dst = replayBuffer(&scratch.decoded, meta.raw)[:0:meta.raw]
	}
	data, err := dec.DecodeAll(encoded, dst)
	if err != nil {
		return zero, err
	}
	if len(data) != meta.raw {
		return zero, fmt.Errorf("decoded length mismatch: %d != %d", len(data), meta.raw)
	}
	return decodeSegmentTxn(data)
}
