package storage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const (
	segmentFrameMagic     = uint32(0x31475350) // PSG1
	segmentHeaderSize     = 16
	segmentMaxFrame       = 32 << 20
	segmentMaxEncoded     = segmentMaxFrame + (1 << 20)
	segmentTargetBytes    = 4 << 20 // rotate by compressed size; a single large txn is indivisible
	segmentPayloadVersion = 1
)

var segmentCRC = crc32.MakeTable(crc32.Castagnoli)

type segmentRecord struct {
	key, level string
	ts         int64
	raw        []byte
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

func segmentLogKey(ts int64, id string) string {
	return strconv.FormatInt(ts, 10) + ":" + id
}

func makeSegmentRecord(e *LogEntry) (segmentRecord, error) {
	if e == nil {
		return segmentRecord{}, errors.New("nil log entry")
	}
	raw, err := e.ToJSON()
	if err != nil {
		return segmentRecord{}, err
	}
	ts := e.Timestamp.UnixNano()
	return segmentRecord{key: segmentLogKey(ts, e.ID), level: e.Level, ts: ts, raw: raw}, nil
}

type payloadBuilder struct {
	data []byte
	err  error
}

func (w *payloadBuilder) byte(x byte) {
	if w.err == nil {
		w.data = append(w.data, x)
	}
}
func (w *payloadBuilder) u32(x int) {
	if w.err != nil {
		return
	}
	if x < 0 || x > segmentMaxFrame {
		w.err = errors.New("transaction exceeds frame bound")
		return
	}
	w.data = binary.LittleEndian.AppendUint32(w.data, uint32(x))
}
func (w *payloadBuilder) i64(x int64) {
	if w.err == nil {
		w.data = binary.LittleEndian.AppendUint64(w.data, uint64(x))
	}
}
func (w *payloadBuilder) bytes(x []byte) {
	w.u32(len(x))
	if w.err != nil {
		return
	}
	if len(w.data) > segmentMaxFrame-len(x) {
		w.err = errors.New("transaction exceeds frame bound")
		return
	}
	w.data = append(w.data, x...)
}
func (w *payloadBuilder) str(x string) { w.bytes([]byte(x)) }

func encodeSegmentTxn(tx segmentTxn) ([]byte, error) {
	w := payloadBuilder{}
	w.byte(segmentPayloadVersion)
	w.u32(len(tx.records))
	for _, r := range tx.records {
		w.i64(r.ts)
		w.str(r.key)
		w.str(r.level)
		w.bytes(r.raw)
	}
	w.u32(len(tx.checkpoints))
	for _, c := range tx.checkpoints {
		w.str(c.path)
		w.bytes(c.state)
	}
	w.byte(tx.delete.kind)
	switch tx.delete.kind {
	case 0, 1:
	case 2:
		w.i64(tx.delete.cutoff)
	case 3:
		w.str(tx.delete.level)
	case 4:
		w.u32(len(tx.delete.keys))
		for _, k := range tx.delete.keys {
			w.str(k)
		}
	default:
		return nil, errors.New("invalid delete operation")
	}
	if w.err != nil {
		return nil, w.err
	}
	if len(w.data) > segmentMaxFrame {
		return nil, errors.New("transaction exceeds frame bound")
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
	if r.byte() != segmentPayloadVersion {
		return tx, errors.New("unrecognised segment transaction version")
	}
	n := r.u32()
	if n > (len(data)-r.at)/20 {
		return tx, errors.New("invalid record count")
	}
	tx.records = make([]segmentRecord, 0, n)
	for i := 0; i < n; i++ {
		v := segmentRecord{ts: r.i64(), key: r.str(), level: r.str(), raw: r.bytes()}
		if r.err != nil {
			return tx, r.err
		}
		prefix := strconv.FormatInt(v.ts, 10) + ":"
		if !strings.HasPrefix(v.key, prefix) || len(v.raw) == 0 {
			return tx, errors.New("invalid indexed record")
		}
		tx.records = append(tx.records, v)
	}
	n = r.u32()
	if n > (len(data)-r.at)/8 {
		return tx, errors.New("invalid checkpoint count")
	}
	tx.checkpoints = make([]segmentCheckpoint, 0, n)
	for i := 0; i < n; i++ {
		p := r.str()
		v := r.bytes()
		if len(v) == 0 {
			v = nil
		}
		tx.checkpoints = append(tx.checkpoints, segmentCheckpoint{path: p, state: v})
	}
	tx.delete.kind = r.byte()
	switch tx.delete.kind {
	case 0, 1:
	case 2:
		tx.delete.cutoff = r.i64()
	case 3:
		tx.delete.level = r.str()
	case 4:
		n = r.u32()
		if n > (len(data)-r.at)/4 {
			return tx, errors.New("invalid deletion count")
		}
		tx.delete.keys = make([]string, 0, n)
		for i := 0; i < n; i++ {
			tx.delete.keys = append(tx.delete.keys, r.str())
		}
	default:
		return tx, errors.New("invalid delete kind")
	}
	if r.err != nil {
		return tx, r.err
	}
	if r.at != len(data) {
		return tx, errors.New("trailing transaction data")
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

func frameHeader(encoded, raw int, checksum uint32) []byte {
	var h [segmentHeaderSize]byte
	binary.LittleEndian.PutUint32(h[0:4], segmentFrameMagic)
	binary.LittleEndian.PutUint32(h[4:8], uint32(encoded))
	binary.LittleEndian.PutUint32(h[8:12], uint32(raw))
	binary.LittleEndian.PutUint32(h[12:16], checksum)
	return h[:]
}

func parseFrameHeader(h []byte) (encoded, raw int, checksum uint32, err error) {
	if len(h) != segmentHeaderSize || binary.LittleEndian.Uint32(h[:4]) != segmentFrameMagic {
		return 0, 0, 0, errors.New("invalid frame header")
	}
	encoded = int(binary.LittleEndian.Uint32(h[4:8]))
	raw = int(binary.LittleEndian.Uint32(h[8:12]))
	checksum = binary.LittleEndian.Uint32(h[12:16])
	if encoded <= 0 || encoded > segmentMaxEncoded || raw <= 0 || raw > segmentMaxFrame {
		return 0, 0, 0, errors.New("frame size outside bounds")
	}
	return
}

// readFrame checks both the encoded bytes and the decoded length before
// exposing records to callers. A checksum failure is never silently skipped.
func readSegmentFrame(f *os.File, meta segmentFrame, dec *zstd.Decoder) (segmentTxn, error) {
	var zero segmentTxn
	encoded := make([]byte, meta.encoded)
	if _, err := f.ReadAt(encoded, meta.offset+segmentHeaderSize); err != nil {
		return zero, err
	}
	if crc32.Checksum(encoded, segmentCRC) != meta.checksum {
		return zero, errors.New("compressed frame checksum mismatch")
	}
	data, err := dec.DecodeAll(encoded, make([]byte, 0, meta.raw))
	if err != nil {
		return zero, err
	}
	if len(data) != meta.raw {
		return zero, fmt.Errorf("decoded length mismatch: %d != %d", len(data), meta.raw)
	}
	return decodeSegmentTxn(data)
}
