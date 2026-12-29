package parser

import (
	"reflect"
	"testing"
	"time"

	"github.com/mchurichi/peek/pkg/storage"
)

// Reconstruct the pre-experiment routing (without calling Detector) as a
// behavioural oracle for the changed routing. Compare deterministic fields,
// exact timestamps when present, and fresh nonempty IDs/fallback timestamps.
func TestSingleDecodePreservesRouting(t *testing.T) {
	d := NewDetector()
	jsonParser := NewJSONParser()
	logfmt := NewLogfmtParser()
	lines := []struct {
		line       string
		fixedStamp bool
	}{
		{`{"timestamp":"2025-01-01T01:02:03Z","time":"2025-01-02T01:02:03Z","level":"warn","severity":"error","message":"hello","msg":"kept","nested":{"items":[1,true,null,"a"]},"count":3,"extra":null}`, true},
		{`{"time":"2025-01-01T01:02:03Z","severity":"info","msg":"alt"}`, true},
		{`{"time":"2025-01-01T01:02:03Z","level":23,"severity":"warn","msg":7,"message":false}`, true},
		{`{"timestamp":"bad-time","time":"2025-01-02T01:02:03Z","level":"info"}`, false},
		{`{"time":"2025-01-01T01:02:03Z","message":"first","message":"last"}`, true},
		{`{"time":"2025-01-01T01:02:03Z","level":" eRrOr ","message":"escaped \"quote\" and 日本語"}`, true},
		{`{"message":"valid JSON containing msg=hello"}`, false},
		{`time=2025-01-01T01:02:03Z level=INFO msg="logfmt wins"`, true},
		{`null`, false}, {` { } `, false}, {`[]`, false}, {`[{}]`, false},
		{`"text"`, false}, {`7`, false}, {`true`, false},
		{`{"message":"broken"`, false}, {`{"message":"valid"} trailing`, false},
		{`{"field":1e999}`, false}, {``, false}, {` \t `, false}, {`plain text`, false},
	}
	for _, tc := range lines {
		t.Run(tc.line, func(t *testing.T) {
			before := time.Now()
			var want *storage.LogEntry
			var err error
			switch {
			case logfmt.CanParse(tc.line):
				want, err = logfmt.Parse(tc.line)
			case jsonParser.CanParse(tc.line):
				want, err = jsonParser.Parse(tc.line)
			default:
				want = &storage.LogEntry{Raw: tc.line, Message: tc.line, Fields: map[string]any{}, Timestamp: before}
			}
			if err != nil {
				t.Fatal(err)
			}
			compare := func(got, expected *storage.LogEntry, fixed bool) {
				t.Helper()
				if got.ID == "" || got.Fields == nil {
					t.Fatal("missing ID or fields", got)
				}
				if got.Raw != expected.Raw || got.Message != expected.Message || got.Level != expected.Level || !reflect.DeepEqual(got.Fields, expected.Fields) {
					t.Fatalf("routing or field drift: got %#v, want %#v", got, expected)
				}
				if fixed && !got.Timestamp.Equal(expected.Timestamp) {
					t.Fatalf("timestamp drift: %v vs %v", got.Timestamp, expected.Timestamp)
				}
				if !fixed && (got.Timestamp.Before(before) || got.Timestamp.After(time.Now())) {
					t.Fatalf("timestamp not fresh: %v", got.Timestamp)
				}
			}
			got, err := d.Parse(tc.line)
			if err != nil {
				t.Fatal(err)
			}
			compare(got, want, tc.fixedStamp)
			got, err = d.ParseWithFormat(tc.line, "json")
			if !jsonParser.CanParse(tc.line) {
				if got != nil || err == nil || err.Error() != "line does not match format json" {
					t.Fatalf("changed explicit-format rejection: %#v %v", got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			expected, err := jsonParser.Parse(tc.line)
			if err != nil {
				t.Fatal(err)
			}
			compare(got, expected, expected.Timestamp.Before(before))
			// When the test fixture supplies a historical JSON timestamp, verify
			// that it is preserved rather than mistaken for a fresh timestamp.
		})
	}
}
