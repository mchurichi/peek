//go:build experiment098

package benchmark

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/mchurichi/peek/pkg/query"
	"github.com/mchurichi/peek/pkg/storage"
)

// Diverse fixed corpus: varying case, Unicode, sparse fields, and nested/numeric
// values; every workload covers both matches and misses except the deliberate miss.
func queryExperimentRows() []*storage.LogEntry {
	messages := []string{"Database TIMEOUT", "timeout recovered", "Café Über slow", "CAFÉ healthy", "cache hit", "configuration changed", "", "request completed"}
	levels := []string{"ERROR", "WARN", "INFO", "DEBUG"}
	services := []string{"API", "api", "Worker", "APİ", "Cafe", "CAFÉ", "queue", "missing"}
	rows := make([]*storage.LogEntry, 256)
	for i := range rows {
		fields := map[string]any{"status": 200 + i%6*100, "detail": map[string]any{"latency": i % 9, "text": "nested CAFÉ"}, "seq": i}
		if i%5 != 0 {
			fields["service"] = services[i%len(services)]
		}
		rows[i] = &storage.LogEntry{
			ID: strconv.Itoa(i), Level: levels[i%len(levels)],
			Message: messages[i%len(messages)] + strings.Repeat(" payload", i%7), Fields: fields,
		}
	}
	return rows
}

type queryExperimentCase struct {
	name, expr string
	reference  query.Filter
}

func queryExperimentCases() []queryExperimentCase {
	return []queryExperimentCase{
		{"FieldUpper", "level:ERROR", &query.FieldFilter{Field: "level", Value: "ERROR"}},
		{"FieldLower", "level:error", &query.FieldFilter{Field: "level", Value: "error"}},
		{"FieldUnicode", "service:CAFÉ", &query.FieldFilter{Field: "service", Value: "CAFÉ"}},
		{"KeywordMixed", "TiMeOuT", &query.KeywordFilter{Keyword: "TiMeOuT"}},
		{"KeywordMiss", "NO_SUCH_LOG_1234", &query.KeywordFilter{Keyword: "NO_SUCH_LOG_1234"}},
		{"KeywordLower", "timeout", &query.KeywordFilter{Keyword: "timeout"}},
		{"QuotedKeyword", `"CAFÉ ÜBER"`, &query.KeywordFilter{Keyword: "CAFÉ ÜBER"}},
		{"QuotedExact", `service:"API"`, &query.FieldFilter{Field: "service", Value: "API", Exact: true}},
		{"NestedField", "detail:CAFÉ", &query.FieldFilter{Field: "detail", Value: "CAFÉ"}},
		{"NumericField", "status:400", &query.FieldFilter{Field: "status", Value: "400"}},
		{"Compound", "level:ERROR AND service:API", &query.AndFilter{Left: &query.FieldFilter{Field: "level", Value: "ERROR"}, Right: &query.FieldFilter{Field: "service", Value: "API"}}},
	}
}

func TestExperiment098ParsedEquivalence(t *testing.T) {
	rows := queryExperimentRows()
	for _, tc := range queryExperimentCases() {
		t.Run(tc.name, func(t *testing.T) {
			q, err := query.Parse(tc.expr)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				if got, want := q.Match(row), tc.reference.Match(row); got != want {
					t.Fatalf("ID %s: %v != %v", row.ID, got, want)
				}
			}
		})
	}
	// Public standalone filters remain mutable and case-sensitive exact match
	// still compares original spelling.
	row := &storage.LogEntry{Message: "CAFÉ", Level: "ERROR"}
	k := query.KeywordFilter{Keyword: "cafÉ"}
	f := query.FieldFilter{Field: "level", Value: "error"}
	if !k.Match(row) || !f.Match(row) {
		t.Fatal("direct construction")
	}
	k.Keyword = "absent"
	f.Exact = true
	if k.Match(row) || f.Match(row) {
		t.Fatal("direct modification stale")
	}
	f.Value = "ERROR"
	if !f.Match(row) {
		t.Fatal("exact direct modification")
	}
}

func BenchmarkExperiment098Match(b *testing.B) {
	rows := queryExperimentRows()
	for _, tc := range queryExperimentCases() {
		q, err := query.Parse(tc.expr)
		if err != nil {
			b.Fatal(err)
		}
		want := 0
		for _, row := range rows {
			if tc.reference.Match(row) {
				want++
			}
			if q.Match(row) != tc.reference.Match(row) {
				b.Fatal(fmt.Sprintf("mismatch ID %s", row.ID))
			}
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			i, count := 0, 0
			for b.Loop() {
				if q.Match(rows[i%len(rows)]) {
					count++
				}
				i++
			}
			if i%len(rows) == 0 && count != i/len(rows)*want {
				b.Fatal("match count changed")
			}
		})
	}
}
