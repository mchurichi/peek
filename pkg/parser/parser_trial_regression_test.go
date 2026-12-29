package parser

import (
	"encoding/json"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mchurichi/peek/pkg/storage"
)

func referenceJSONForParserTrials(line string) (*storage.LogEntry, error) {
	var obj map[string]interface{}
	if err := json.Unmarshal([]byte(line), &obj); err != nil {
		return nil, err
	}
	entry := &storage.LogEntry{Fields: make(map[string]interface{}), Raw: line}
	if ts, ok := obj["timestamp"].(string); ok {
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			entry.Timestamp = t
		}
		delete(obj, "timestamp")
	} else if ts, ok := obj["time"].(string); ok {
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			entry.Timestamp = t
		}
		delete(obj, "time")
	}
	if level, ok := obj["level"].(string); ok {
		entry.Level = strings.ToUpper(level)
		delete(obj, "level")
	} else if level, ok := obj["severity"].(string); ok {
		entry.Level = strings.ToUpper(level)
		delete(obj, "severity")
	}
	if msg, ok := obj["message"].(string); ok {
		entry.Message = msg
		delete(obj, "message")
	} else if msg, ok := obj["msg"].(string); ok {
		entry.Message = msg
		delete(obj, "msg")
	}
	for k, v := range obj {
		entry.Fields[k] = v
	}
	return entry, nil
}

func referenceAutoForParserTrials(line string) *storage.LogEntry {
	p := NewLogfmtParser()
	if p.CanParse(line) {
		entry, err := p.Parse(line)
		if err != nil {
			panic(err)
		}
		// Normalise dynamically generated timestamp when no timestamp parsed.
		return entry
	}
	if entry, err := referenceJSONForParserTrials(line); err == nil {
		return entry
	}
	return &storage.LogEntry{Message: line, Raw: line, Fields: make(map[string]interface{})}
}

func TestParserTrialBaselineEquivalence(t *testing.T) {
	id := regexp.MustCompile("^[0-9a-f]{16}$")
	lines := []string{
		"{}", "null", " \t\r\nnull\t ", "\ufeffnull", "\u00a0null", "NULL", "nullx",
		"null {}", " \t", "", "plain log", "2025-01-01 INFO service started",
		"msg=hello", "level=warn time=2025-01-01T00:00:00Z msg=\"quoted value\"",
		"{\"message\":\"msg=ambiguous\",\"time\":\"2025-01-01T00:00:00Z\"}",
		" ［］", "[]", "[null,{}]", "true", "false", "42", "3.1415", "\"string\"", "\"msg=ambiguous\"",
		"{", "{\"msg\":", "{\"message\":\"truncated\"",
		"{\"message\":\"hello\"} trailing", "{}{}",
		"{\"timestamp\":\"invalid\",\"time\":\"2025-01-01T00:00:00Z\",\"level\":\"warn\",\"severity\":\"error\",\"message\":\"first\",\"msg\":\"second\"}",
		"{\"timestamp\":12,\"time\":\"2025-01-01T00:00:00Z\",\"level\":false,\"severity\":\"warn\",\"message\":42,\"msg\":\"fallback\"}",
		"{\"message\":\"one\",\"message\":\"two\",\"nested\":{\"key\":1,\"key\":[null,true,3.2]},\"field\":null}",
		"{\"message\":\"caf\u00e9\",\"\u96ea\":\"\u03bb\",\"@fields.x\":true,\"@source.name\":\"other\"}",
		"{\"timestamp\":\"2025-01-01T01:00:00+01:00\",\"level\":\"\u00e9rror\",\"msg\":\"with zones\"}",
		"{\"message\":\"" + strings.Repeat("x", 220<<10) + "\"}",
		strings.Repeat("p", 220<<10),
		"{\"nest\":" + strings.Repeat("[", 128) + "0" + strings.Repeat("]", 128) + "}",
		"{\"message\":\"\xff\"}", "\xffplain",
	}
	d := NewDetector()
	for i, line := range lines {
		t.Run(fmtNameForTrial(i), func(t *testing.T) {
			before := time.Now()
			ref := referenceAutoForParserTrials(line)
			got, err := d.Parse(line)
			if err != nil {
				t.Fatal(err)
			}
			checkTrialEntry(t, id, before, ref, got)
			refExplicit, wantErr := referenceJSONForParserTrials(line)
			gotExplicit, err := d.ParseWithFormat(line, "json")
			if (err == nil) != (wantErr == nil) {
				t.Fatalf("explicit JSON error mismatch %v != %v", err, wantErr)
			}
			if err == nil {
				checkTrialEntry(t, id, before, refExplicit, gotExplicit)
			}
		})
	}
	// Modifying an entry must not modify subsequent parses, and empty
	// Fields must still marshal to an object rather than null.
	a, _ := d.Parse("null")
	a.Fields["added"] = true
	b, _ := d.Parse("null")
	wire, err := b.ToJSON()
	if err != nil || len(b.Fields) != 0 || !strings.Contains(string(wire), `"fields":{}`) {
		t.Fatalf("unexpected empty fields or ownership: %s, %v", wire, err)
	}
}

func fmtNameForTrial(i int) string {
	// Names avoid expanding long lines in test output.
	return strconv.Itoa(i)
}

func checkTrialEntry(t *testing.T, id *regexp.Regexp, before time.Time, ref, got *storage.LogEntry) {
	t.Helper()
	if !id.MatchString(got.ID) {
		t.Fatalf("invalid ID %q", got.ID)
	}
	if ref.Timestamp.IsZero() || !ref.Timestamp.Before(before) {
		if got.Timestamp.Before(before) || got.Timestamp.After(time.Now()) {
			t.Fatalf("unexpected dynamic timestamp %v", got.Timestamp)
		}
	} else if !got.Timestamp.Equal(ref.Timestamp) {
		t.Fatalf("timestamp mismatch %v != %v", got.Timestamp, ref.Timestamp)
	}
	ref.Timestamp = got.Timestamp
	ref.ID = got.ID
	if got.Fields == nil || !reflect.DeepEqual(ref, got) {
		t.Fatalf("entry mismatch: got level %q, fields %#v; want %q %#v", got.Level, got.Fields, ref.Level, ref.Fields)
	}
}
