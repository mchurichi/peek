package storage

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
)

func BenchmarkStoredEnvelope(b *testing.B) {
	rng := rand.New(rand.NewSource(104))
	rows := make([]*LogEntry, 100)
	oldValues := make([][]byte, len(rows))
	newValues := make([][]byte, len(rows))
	var oldBytes, newBytes int
	for i := range rows {
		msg := fmt.Sprintf("log %d café ", i) + strings.Repeat("abc", rng.Intn(1400))
		fields := map[string]any{"request_id": fmt.Sprint(i), "nested": map[string]any{"tags": []any{"edge", i, true, nil}, "float": 3.14}}
		if i%10 == 7 {
			fields = nil
		}
		rows[i] = &LogEntry{ID: fmt.Sprintf("%032x", i), Timestamp: time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC), Message: msg, Level: "INFO", Raw: fmt.Sprintf("message=%q request_id=%d", msg, i), Fields: fields}
		if i%3 != 0 {
			rows[i].Source = &FileSource{Name: "app.log", Path: "/mock/absolute/path/app.log", Generation: "abcd", Offset: int64(i * 4096), End: int64(i*4096 + len(msg))}
		}
		var err error
		oldValues[i], err = rows[i].ToJSON()
		if err != nil {
			b.Fatal(err)
		}
		newValues[i], err = encodeStored(rows[i])
		if err != nil {
			b.Fatal(err)
		}
		oldBytes += len(oldValues[i])
		newBytes += len(newValues[i])
	}
	for _, tc := range []struct {
		name   string
		encode func(*LogEntry) ([]byte, error)
		decode func([]byte) (*LogEntry, error)
		values [][]byte
		bytes  int
	}{
		{"JSON", func(e *LogEntry) ([]byte, error) { return e.ToJSON() }, FromJSON, oldValues, oldBytes},
		{"Binary", encodeStored, decodeStored, newValues, newBytes},
	} {
		b.Run(tc.name+"/Encode", func(b *testing.B) {
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				if _, err := tc.encode(rows[i%len(rows)]); err != nil {
					b.Fatal(err)
				}
				i++
			}
			b.ReportMetric(float64(tc.bytes)/float64(len(rows)), "value_B/row")
		})
		b.Run(tc.name+"/Decode", func(b *testing.B) {
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				if _, err := tc.decode(tc.values[i%len(rows)]); err != nil {
					b.Fatal(err)
				}
				i++
			}
			b.ReportMetric(float64(tc.bytes)/float64(len(rows)), "value_B/row")
		})
	}
}
