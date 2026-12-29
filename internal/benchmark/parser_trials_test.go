//go:build experimentParser

package benchmark

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mchurichi/peek/internal/ingest"
)

// parserTrialCorpus is deterministic and varies service, severity, field
// width, payload size, timestamps and record format. It is not user data.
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
