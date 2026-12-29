package storage

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"unicode/utf8"
)

// Private record value format, distinct from LogEntry's public JSON.
// A NUL cannot start a valid JSON record. The version marker enables mixed
// old/new values inside a protected compact store. The Badger generation
// guard in format.go prevents older versions opening new binary stores.
var storedMagic = []byte{0, 'P', 'K', 1}
var errInvalidStored = errors.New("invalid binary log record")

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
	ts, err := e.Timestamp.MarshalText()
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(e.Raw)+len(e.Message)+len(fields)+128)
	out = append(out, storedMagic...)
	out = appendText(out, e.ID)
	out = appendText(out, string(ts))
	out = appendText(out, e.Level)
	out = appendText(out, e.Message)
	out = appendText(out, string(fields))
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

func (r *storedReader) text() string {
	if r.err != nil {
		return ""
	}
	n, used := binary.Uvarint(r.data)
	if used <= 0 || n > uint64(len(r.data)-used) {
		r.err = errInvalidStored
		return ""
	}
	s := r.data[used : used+int(n)]
	r.data = r.data[used+int(n):]
	if !utf8.Valid(s) {
		r.err = errInvalidStored
		return ""
	}
	return string(s)
}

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
	ts := r.text()
	e.Level = r.text()
	e.Message = r.text()
	fields := r.text()
	e.Raw = r.text()
	if r.err != nil || len(r.data) == 0 {
		return nil, errInvalidStored
	}
	if err := e.Timestamp.UnmarshalText([]byte(ts)); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(fields), &e.Fields); err != nil {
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
