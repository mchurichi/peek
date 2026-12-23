package benchmark

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mchurichi/peek/pkg/parser"
	"github.com/mchurichi/peek/pkg/query"
	"github.com/mchurichi/peek/pkg/storage"
)

// verify uses the actual parser and query engine against model expectations.
// Reject excessive inputs before splitting. Random Peek IDs and text ingestion
// timestamps are deliberately outside the fixture identity.
func verify(input string, m manifest) ([]*storage.LogEntry, error) {
	if len(input) > records*512 || !strings.HasSuffix(input, "\n") {
		return nil, fmt.Errorf("invalid framing")
	}
	lines := strings.Split(strings.TrimSuffix(input, "\n"), "\n")
	if len(lines) != m.Records {
		return nil, fmt.Errorf("record count %d", len(lines))
	}
	formats, levels, services := map[string]int{}, map[string]int{}, map[string]int{}
	sizes := map[int]int{}
	detector := parser.NewDetector()
	var entries []*storage.LogEntry
	for i, line := range lines {
		sizes[len(line)+1]++
		e, err := detector.Parse(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", i, err)
		}
		id, _, ok := strings.Cut(e.Message, " ")
		if !ok || id != fmt.Sprintf("p0-%d", i) {
			return nil, fmt.Errorf("unexpected sequence at %d", i)
		}
		switch {
		case strings.HasPrefix(line, "{"):
			if !json.Valid([]byte(line)) {
				return nil, fmt.Errorf("malformed JSON at %d", i)
			}
			formats["json"]++
		case strings.HasPrefix(line, "time="):
			formats["logfmt"]++
		default:
			if e.Message != line || len(e.Fields) != 0 {
				return nil, fmt.Errorf("raw fallback at %d", i)
			}
			formats["text"]++
			entries = append(entries, e)
			continue
		}
		service, ok := e.Fields["service"].(string)
		if !ok || e.Fields["request_id"] != fmt.Sprintf("req-%d", i) || !e.Timestamp.Equal(m.Origin.Add(time.Duration(i/2)*time.Second)) {
			return nil, fmt.Errorf("unexpected fields at %d", i)
		}
		services[service]++
		levels[e.Level]++
		entries = append(entries, e)
	}
	if !maps.Equal(formats, m.Formats) || !maps.Equal(sizes, m.LineBytes) || !maps.Equal(levels, m.Levels) || !maps.Equal(services, m.Services) {
		return nil, fmt.Errorf("distribution mismatch")
	}
	for expr, want := range m.Results {
		filter, err := query.Parse(expr)
		if err != nil {
			return nil, fmt.Errorf("parse %q: %w", expr, err)
		}
		var got []string
		for _, e := range entries {
			if filter.Match(e) {
				id, _, _ := strings.Cut(e.Message, " ")
				got = append(got, id)
			}
		}
		if !slices.Equal(got, want) {
			return nil, fmt.Errorf("%s matched %v, want %v", expr, got, want)
		}
	}
	if len(input) != m.Bytes || fmt.Sprintf("%x", sha256.Sum256([]byte(input))) != m.SHA256 {
		return nil, fmt.Errorf("content mismatch")
	}
	return entries, nil
}

func TestFixtures(t *testing.T) {
	// Pin v1 independently of the generator so accidental drift fails across runs.
	for _, tc := range []struct {
		p      profile
		digest string
	}{
		{standard, "acd6f66706d6ed82380c7cc9fbe79c03997107aa9f8da2b73a4c9cc44164b8a8"},
		{mixed, "89523d4c0db1d9a03d25591e1c166d63abcc10371d00dd16ed8ba6df6689b03c"},
		{profile{"standard", 42, 100, false}, "65da55a0dd770dc76f84e377636a965518802987bab03df6069746dc11237662"},
		{profile{"standard", 42, 10, true}, "df2d4104e65f9cb9c19f26e1ce660a5c82aa173660e8f83d8a5c642bed3d3924"},
	} {
		p, digest := tc.p, tc.digest
		f := generate(p)
		if f.manifest.SHA256 != digest {
			t.Fatalf("fixture drift for %+v: %s", p, f.manifest.SHA256)
		}
		if !reflect.DeepEqual(f, generate(p)) {
			t.Fatal("non-reproducible fixture", p)
		}
		if _, err := verify(f.input, f.manifest); err != nil {
			t.Fatal(p, err)
		}
		if len(f.manifest.Services) != p.Services {
			t.Fatal("cardinality", p)
		}
		data, err := json.Marshal(f.manifest)
		if err != nil {
			t.Fatal(err)
		}
		t.Log(string(data))
	}
}

func TestSeed(t *testing.T) {
	p := standard
	p.Seed++
	if generate(p).input == generate(standard).input {
		t.Fatal("seed had no effect")
	}
}

func TestOracle(t *testing.T) {
	f := generate(mixed)
	lines := strings.SplitAfter(f.input, "\n")
	for name, input := range map[string]string{
		"missing":      f.input[len(lines[0]):],
		"duplicate":    lines[1] + f.input[len(lines[0]):],
		"malformed":    strings.Replace(f.input, "{", "!", 1),
		"corrupt":      strings.Replace(f.input, "xxxxx", "yxxxx", 1),
		"raw identity": strings.Replace(f.input, "p0-9 ", "p0-8 ", 1),
	} {
		if _, err := verify(input, f.manifest); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
	f.manifest.Results[exactQuery] = []string{"p0-10"}
	if _, err := verify(f.input, f.manifest); err == nil {
		t.Fatal("accepted wrong query manifest")
	}
}

func dataset(tb testing.TB, p profile) []*storage.LogEntry {
	tb.Helper()
	f := generate(p)
	entries, err := verify(f.input, f.manifest)
	if err != nil {
		tb.Fatal(err)
	}
	return entries
}

func openDB(tb testing.TB) *storage.BadgerStorage {
	tb.Helper()
	db, err := storage.NewBadgerStorage(storage.Config{DBPath: tb.TempDir()})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		if err := db.Close(); err != nil {
			tb.Error(err)
		}
	})
	return db
}

func TestInclusiveWindow(t *testing.T) {
	db := openDB(t)
	rows := dataset(t, standard)
	for _, e := range rows[:8] {
		if err := db.Store(e); err != nil {
			t.Fatal(err)
		}
	}
	tr := &storage.TimeRange{Start: rows[2].Timestamp, End: rows[4].Timestamp}
	got, n, err := db.QueryWithTimeRange(storage.AllFilter{}, tr, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range got {
		ids = append(ids, e.Fields["request_id"].(string))
	}
	slices.Sort(ids)
	if n != 4 || !slices.Equal(ids, []string{"req-2", "req-3", "req-4", "req-5"}) {
		t.Fatalf("total %d, got %v", n, ids)
	}
}
