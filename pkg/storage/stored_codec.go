package storage

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/bits"
	"unicode/utf8"
)

// Private record value format, distinct from LogEntry's public JSON.
// A NUL cannot start a valid JSON record. The version marker enables mixed
// old/new values inside a protected compact store. The Badger generation
// guard in format.go prevents older versions opening new binary stores.
var storedMagic = []byte{0, 'P', 'K', 1}
var errInvalidStored = errors.New("invalid binary log record")

func lengthPrefixSize(n int) int {
	return max(1, (bits.Len(uint(n))+6)/7)
}

func textSize(n int) int { return n + lengthPrefixSize(n) }

func appendBytes(dst, value []byte) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(value)))
	return append(dst, value...)
}

func appendText(dst []byte, s string) []byte {
	if !utf8.ValidString(s) {
		// encoding/json replaces each invalid UTF-8 byte with U+FFFD.
		s = string([]rune(s))
	}
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func encodeStored(e *LogEntry) ([]byte, error) {
	fields, err := json.Marshal(e.Fields)
	if err != nil {
		return nil, err
	}
	// Same RFC3339Nano text and validity constraints as public JSON.
	var timestamp [64]byte
	ts, err := e.Timestamp.AppendText(timestamp[:0])
	if err != nil {
		return nil, err
	}
	// Include source path/generation and length prefixes. The old capacity
	// estimate caused growth for ordinary file-source records.
	size := len(storedMagic) + 1 + textSize(len(e.ID)) + textSize(len(ts)) +
		textSize(len(e.Level)) + textSize(len(e.Message)) + textSize(len(fields)) + textSize(len(e.Raw))
	if e.Source != nil {
		size += textSize(len(e.Source.Name)) + textSize(len(e.Source.Path)) +
			textSize(len(e.Source.Generation)) + 2*binary.MaxVarintLen64
	}
	out := make([]byte, 0, size)
	out = append(out, storedMagic...)
	out = appendText(out, e.ID)
	out = appendBytes(out, ts)
	out = appendText(out, e.Level)
	out = appendText(out, e.Message)
	out = appendBytes(out, fields)
	out = appendText(out, e.Raw)
	if e.Source == nil {
		return append(out, 0), nil
	}
	out = append(out, 1)
	out = appendText(out, e.Source.Name)
	out = appendText(out, e.Source.Path)
	out = appendText(out, e.Source.Generation)
	out = binary.AppendVarint(out, e.Source.Offset)
	out = binary.AppendVarint(out, e.Source.End)
	return out, nil
}

type storedReader struct {
	data []byte
	err  error
}

func (r *storedReader) bytes() []byte {
	if r.err != nil {
		return nil
	}
	n, used := binary.Uvarint(r.data)
	if used <= 0 || n > uint64(len(r.data)-used) {
		r.err = errInvalidStored
		return nil
	}
	s := r.data[used : used+int(n)]
	r.data = r.data[used+int(n):]
	if !utf8.Valid(s) {
		r.err = errInvalidStored
		return nil
	}
	return s
}

func (r *storedReader) text() string { return string(r.bytes()) }

func (r *storedReader) number() int64 {
	if r.err != nil {
		return 0
	}
	x, used := binary.Varint(r.data)
	if used <= 0 {
		r.err = errInvalidStored
		return 0
	}
	r.data = r.data[used:]
	return x
}

func decodeStored(data []byte) (*LogEntry, error) {
	if len(data) == 0 || data[0] != storedMagic[0] {
		return FromJSON(data)
	}
	if !bytes.HasPrefix(data, storedMagic) {
		return nil, errInvalidStored
	}
	r := storedReader{data: data[len(storedMagic):]}
	e := &LogEntry{}
	e.ID = r.text()
	ts := r.bytes()
	e.Level = r.text()
	e.Message = r.text()
	fields := r.bytes()
	e.Raw = r.text()
	if r.err != nil || len(r.data) == 0 {
		return nil, errInvalidStored
	}
	if err := e.Timestamp.UnmarshalText(ts); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(fields, &e.Fields); err != nil {
		return nil, err
	}
	presence := r.data[0]
	r.data = r.data[1:]
	switch presence {
	case 0:
	case 1:
		e.Source = &FileSource{Name: r.text(), Path: r.text(), Generation: r.text(), Offset: r.number(), End: r.number()}
	default:
		return nil, errInvalidStored
	}
	if r.err != nil || len(r.data) != 0 {
		return nil, errInvalidStored
	}
	return e, nil
}
