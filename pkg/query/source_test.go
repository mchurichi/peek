package query

import (
	"testing"

	"github.com/mchurichi/peek/pkg/storage"
)

func TestSourceMetadata(t *testing.T) {
	e := &storage.LogEntry{Fields: map[string]any{"source": "app", "@source.name": "collision"}, Source: &storage.FileSource{Name: "api.log", Path: "/logs folder/api.log", Generation: "abcd", Offset: 34}}
	for _, q := range []string{"source:app", "@fields.@source.name:collision", "@source.name:api*", "@source.generation:*", "@source.name:/^api/", "@source.offset > 30", `@source.path:"/logs folder/api.log"`} {
		f, err := Parse(q)
		if err != nil || !f.Match(e) {
			t.Errorf("query %q: %v", q, err)
		}
	}
	if e.QueryFields()["@fields.@source.name"] != "collision" || e.Fields["@source.name"] != "collision" {
		t.Fatal("application field overwritten")
	}
}
