//go:build experiment094

package benchmark

import (
	"testing"

	"github.com/mchurichi/peek/pkg/parser"
)

// BenchmarkExperiment094 measures explicit JSON and the full mixed fixture
// with identical benchmark-only code in baseline and variant binaries.
func BenchmarkExperiment094(b *testing.B) {
	rows := dataset(b, mixed)
	d := parser.NewDetector()
	b.Run("ExplicitJSON", func(b *testing.B) {
		b.ReportAllocs()
		row := rows[0]
		b.SetBytes(int64(len(row.Raw)))
		for b.Loop() {
			got, err := d.ParseWithFormat(row.Raw, "json")
			if err != nil || got.Message != row.Message || got.Level != row.Level {
				b.Fatal("unexpected parse", err)
			}
		}
	})
	b.Run("Mixed", func(b *testing.B) {
		b.ReportAllocs()
		var total int64
		for _, row := range rows {
			total += int64(len(row.Raw))
		}
		b.SetBytes(total / int64(len(rows)))
		i := 0
		for b.Loop() {
			row := rows[i%len(rows)]
			got, err := d.Parse(row.Raw)
			if err != nil || got.Message != row.Message || got.Level != row.Level {
				b.Fatal("unexpected parse", err)
			}
			i++
		}
	})
}
