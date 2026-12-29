package benchmark

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mchurichi/peek/internal/ingest"
)

// parserTrialCorpus is the deterministic 512-record experimental workload
// from #107/#108, now part of normal CI. It varies severity, field width,
// payload size, timestamps and record format. It contains no user data.
// Keep the fixture byte-for-byte comparable to the original experiments.
func parserTrialCorpus(mix string) []string {
	const n = 512
	rows := make([]string, n)
	for i := range rows {
		kind := i % 10
		jsonCount, logfmtCount := 6, 3
		switch mix {
		case "JSON90":
			jsonCount, logfmtCount = 9, 1
		case "Text70":
			jsonCount, logfmtCount = 1, 2
		}
		ts := time.Date(2025, 1, 1, 0, 0, i/5, (i%5)*1000000, time.UTC).Format(time.RFC3339Nano)
		level := []string{"INFO", "WARN", "ERROR", "DEBUG"}[i%4]
		msg := fmt.Sprintf("row-%d café request completed %s", i, strings.Repeat("x", []int{24, 80, 180, 400, 900}[i%5]))
		if kind < jsonCount {
			obj := map[string]any{"timestamp": ts, "level": level, "message": msg, "request_id": fmt.Sprintf("req-%d", i)}
			if i%3 == 0 {
				obj["nested"] = map[string]any{"ok": true, "n": i, "tags": []string{"edge", "café"}}
			}
			// Different-sized field maps exercise small and larger allocations.
			for j := 0; j < i%13; j++ {
				obj[fmt.Sprintf("field%d", j)] = i + j
			}
			wire, err := json.Marshal(obj)
			if err != nil {
				panic(err)
			}
			rows[i] = string(wire)
		} else if kind < jsonCount+logfmtCount {
			rows[i] = fmt.Sprintf("time=%s level=%s service=worker request_id=req-%d msg=%q", ts, level, i, msg)
		} else {
			rows[i] = msg
		}
	}
	return rows
}

func BenchmarkParserTrials(b *testing.B) {
	p := ingest.New(nil, "auto", nil)
	for _, mix := range []string{"JSON90", "Mixed", "Text70"} {
		rows := parserTrialCorpus(mix)
		b.Run(mix, func(b *testing.B) {
			var total int64
			for _, r := range rows {
				total += int64(len(r))
			}
			b.SetBytes(total / int64(len(rows)))
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				raw := rows[i%len(rows)]
				entry, err := p.Parse(raw)
				if err != nil || entry.Raw != raw || entry.Fields == nil {
					b.Fatalf("invalid parse %v", err)
				}
				i++
			}
		})
	}
}

// Validate the corpus independently of timing: no benchmark gain is credible
// if it comes from losing structured fields or taking the wrong detector route.
func TestParserTrialCorpus(t *testing.T) {
	cases := []struct {
		name               string
		json, logfmt, text int
	}{
		{"JSON90", 461, 51, 0},
		{"Mixed", 308, 153, 51},
		{"Text70", 52, 103, 357},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := parserTrialCorpus(tc.name)
			if len(rows) != 512 || !reflect.DeepEqual(rows, parserTrialCorpus(tc.name)) {
				t.Fatal("fixture is not deterministic")
			}
			p := ingest.New(nil, "auto", nil)
			var jsonCount, logfmtCount, textCount int
			for i, raw := range rows {
				e, err := p.Parse(raw)
				msg := fmt.Sprintf("row-%d café request completed %s", i, strings.Repeat("x", []int{24, 80, 180, 400, 900}[i%5]))
				if err != nil || e.Raw != raw || e.Message != msg || e.ID == "" || e.Fields == nil {
					t.Fatalf("unexpected parse at %d: %+v (%v)", i, e, err)
				}
				if strings.HasPrefix(raw, "{") {
					jsonCount++
					fields := map[string]any{"request_id": fmt.Sprintf("req-%d", i)}
					if i%3 == 0 {
						fields["nested"] = map[string]any{"ok": true, "n": float64(i), "tags": []any{"edge", "café"}}
					}
					for j := 0; j < i%13; j++ {
						fields[fmt.Sprintf("field%d", j)] = float64(i + j)
					}
					if !reflect.DeepEqual(e.Fields, fields) {
						t.Fatalf("unexpected JSON fields at %d", i)
					}
				} else if strings.HasPrefix(raw, "time=") {
					logfmtCount++
					fields := map[string]any{"request_id": fmt.Sprintf("req-%d", i), "service": "worker"}
					if !reflect.DeepEqual(e.Fields, fields) {
						t.Fatalf("unexpected logfmt fields at %d", i)
					}
				} else {
					textCount++
					if e.Level != "" || len(e.Fields) != 0 || e.Timestamp.IsZero() {
						t.Fatalf("unexpected plain entry at %d", i)
					}
					continue
				}
				wantTime := time.Date(2025, 1, 1, 0, 0, i/5, (i%5)*1000000, time.UTC)
				wantLevel := []string{"INFO", "WARN", "ERROR", "DEBUG"}[i%4]
				if !e.Timestamp.Equal(wantTime) || e.Level != wantLevel {
					t.Fatalf("unexpected metadata at %d", i)
				}
			}
			if jsonCount != tc.json || logfmtCount != tc.logfmt || textCount != tc.text {
				t.Fatalf("unexpected distribution: %d/%d/%d", jsonCount, logfmtCount, textCount)
			}
		})
	}
}
