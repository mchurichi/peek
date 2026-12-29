package follow

import (
	"fmt"
	"strings"
	"testing"
)

func TestAdaptiveBatchRecovery(t *testing.T) {
	h := setup(t)
	h.write("", "")
	h.start(true)
	var input strings.Builder
	want := make([]string, 0, 700)
	for i := 0; i < 700; i++ {
		line := fmt.Sprintf("%04d %s", i, strings.Repeat("x", 300))
		want = append(want, line)
		input.WriteString(line + "\n")
	}
	h.write("", input.String()+"partial")
	h.now = h.now.Add(pollInterval)
	h.m.step(h.Context(), h.now, true)
	if len(h.published) <= batchRecords || len(h.published) > catchUpRecords {
		t.Fatalf("expected a larger bounded round, got %d", len(h.published))
	}
	h.start(true)
	h.rows(want...)
	if got := h.state().Generations[0].Offset; got != int64(input.Len()) {
		t.Fatalf("checkpoint %d != %d", got, input.Len())
	}
	h.append("", " line\n")
	h.tick()
	h.rows(append(want, "partial line")...)
}

func TestAdaptiveBatchLimits(t *testing.T) {
	m := &Manager{sources: map[string]*source{"one": {}}, open: map[string]*cursor{"one": {}}}
	for _, tc := range []struct {
		backlog        int64
		bytes, records int
	}{
		{0, chunkSize, batchRecords}, {catchUpChunk - 1, chunkSize, batchRecords}, {catchUpChunk, catchUpChunk, catchUpRecords},
	} {
		b, r := m.batchLimits(tc.backlog)
		if b != tc.bytes || r != tc.records {
			t.Fatalf("backlog %d: %d/%d", tc.backlog, b, r)
		}
	}
	m.sources["two"] = &source{}
	if b, r := m.batchLimits(10 * catchUpChunk); b != chunkSize || r != batchRecords {
		t.Fatal("multi-source cap changed")
	}
	delete(m.sources, "two")
	m.open["drain"] = &cursor{}
	if b, r := m.batchLimits(10 * catchUpChunk); b != chunkSize || r != batchRecords {
		t.Fatal("rotation cap changed")
	}
}
