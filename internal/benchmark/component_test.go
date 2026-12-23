package benchmark

import (
	"bytes"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mchurichi/peek/pkg/parser"
	"github.com/mchurichi/peek/pkg/query"
	"github.com/mchurichi/peek/pkg/storage"
)

func BenchmarkParse(b *testing.B) {
	rows := dataset(b, mixed)
	for _, tc := range []struct {
		name   string
		parse  func(string) (*storage.LogEntry, error)
		sample *storage.LogEntry
	}{
		{"JSON", parser.NewJSONParser().Parse, rows[0]},
		{"Logfmt", parser.NewLogfmtParser().Parse, rows[6]},
		{"DetectJSON", parser.NewDetector().Parse, rows[0]},
		{"DetectLogfmt", parser.NewDetector().Parse, rows[6]},
		{"DetectText", parser.NewDetector().Parse, rows[9]},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				got, err := tc.parse(tc.sample.Raw)
				if err != nil {
					b.Fatal(err)
				}
				if got.Message != tc.sample.Message || got.Level != tc.sample.Level {
					b.Fatal("unexpected parse")
				}
			}
		})
	}
}

func BenchmarkCodec(b *testing.B) {
	row := dataset(b, standard)[0]
	data, err := row.ToJSON()
	if err != nil {
		b.Fatal(err)
	}
	b.Run("Encode", func(b *testing.B) {
		b.ReportAllocs()
		var encoded []byte
		for b.Loop() {
			encoded, err = row.ToJSON()
			if err != nil {
				b.Fatal(err)
			}
		}
		if !bytes.Equal(encoded, data) {
			b.Fatal("unexpected encoding")
		}
	})
	b.Run("Decode", func(b *testing.B) {
		b.ReportAllocs()
		var decoded *storage.LogEntry
		for b.Loop() {
			decoded, err = storage.FromJSON(data)
			if err != nil {
				b.Fatal(err)
			}
		}
		if !reflect.DeepEqual(decoded, row) {
			b.Fatal("unexpected decoding")
		}
	})
}

func BenchmarkQuery(b *testing.B) {
	rows := dataset(b, standard)
	const expr = errorQuery + " AND " + exactQuery
	b.Run("Parse", func(b *testing.B) {
		b.ReportAllocs()
		var filter query.Filter
		var err error
		for b.Loop() {
			filter, err = query.Parse(expr)
			if err != nil {
				b.Fatal(err)
			}
		}
		if !filter.Match(rows[1]) || filter.Match(rows[0]) {
			b.Fatal("unexpected filter")
		}
	})
	filter, err := query.Parse(expr)
	if err != nil {
		b.Fatal(err)
	}
	b.Run("Match", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if !filter.Match(rows[1]) {
				b.Fatal("expected match")
			}
		}
	})
}

// BenchmarkStorage measures a bounded key set, including overwrites after
// the first pass. Each sub-benchmark uses production synchronous writes.
func BenchmarkStorage(b *testing.B) {
	rows := dataset(b, standard)
	b.Run("Store", func(b *testing.B) {
		db := openDB(b)
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			if err := db.Store(rows[i%records]); err != nil {
				b.Fatal(err)
			}
			i++
		}
		got, total, err := db.Query(storage.AllFilter{}, records, 0)
		if err != nil {
			b.Fatal(err)
		}
		if total != min(i, records) || len(got) != total {
			b.Fatalf("stored %d of %d", total, i)
		}
	})
	b.Run("CommitSource16", func(b *testing.B) {
		db := openDB(b)
		path := filepath.Join(db.GetDBPath(), "synthetic.log")
		// Alternate opaque snapshots to exercise the compare-and-commit contract.
		states := [2][]byte{[]byte("a"), []byte("b")}
		var previous []byte
		i := 0
		b.ReportAllocs()
		for b.Loop() {
			next := states[i%2]
			if err := db.CommitSource(path, previous, next, rows[:16]); err != nil {
				b.Fatal(err)
			}
			previous = next
			i++
		}
		state, err := db.SourceCheckpoint(path)
		if err != nil {
			b.Fatal(err)
		}
		got, n, err := db.Query(storage.AllFilter{}, 16, 0)
		if err != nil {
			b.Fatal(err)
		}
		if !bytes.Equal(previous, state) || n != 16 || len(got) != 16 {
			b.Fatal("incomplete checkpoint batch")
		}
	})
	b.Run("Query", func(b *testing.B) {
		db := openDB(b)
		for _, row := range rows {
			if err := db.Store(row); err != nil {
				b.Fatal(err)
			}
		}
		filter, err := query.Parse(exactQuery)
		if err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for b.Loop() {
			got, total, err := db.Query(filter, 10, 0)
			if err != nil {
				b.Fatal(err)
			}
			if total != 1 || len(got) != 1 || got[0].ID != rows[1].ID {
				b.Fatal("unexpected query result")
			}
		}
	})
}
