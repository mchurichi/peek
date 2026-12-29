package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mchurichi/peek/pkg/query"
	"github.com/mchurichi/peek/pkg/storage"
)

func queryExperimentHTTPRows(count int) []*storage.LogEntry {
	messages := []string{"Database TIMEOUT", "Timeout recovered", "Café Über slow", "CAFÉ healthy", "cache hit", "request completed", "", "lost lease"}
	services := []string{"API", "api", "worker", "CAFÉ", "cafÉ", "APİ", "queue", "db"}
	origin := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	rows := make([]*storage.LogEntry, count)
	for i := range rows {
		fields := map[string]any{"status": float64(200 + i%6*100), "detail": map[string]any{"text": "nested CAFÉ", "latency": float64(i % 9)}}
		if i%5 != 0 {
			fields["service"] = services[i%len(services)]
		}
		rows[i] = &storage.LogEntry{ID: fmt.Sprintf("r%06d", i), Timestamp: origin.Add(time.Duration(i) * time.Second), Level: []string{"ERROR", "WARN", "INFO", "DEBUG"}[i%4], Message: messages[i%8] + strings.Repeat(" payload", i%9), Fields: fields}
	}
	return rows
}

var experiment098Queries = []struct {
	expr string
	ref  query.Filter
}{
	{"TiMeOuT", &query.KeywordFilter{Keyword: "TiMeOuT"}},
	{"service:CAFÉ", &query.FieldFilter{Field: "service", Value: "CAFÉ"}},
	{`service:"API"`, &query.FieldFilter{Field: "service", Value: "API", Exact: true}},
	{"NO_SUCH_LOG_1234", &query.KeywordFilter{Keyword: "NO_SUCH_LOG_1234"}},
	{"level:ERROR AND service:API", &query.AndFilter{Left: &query.FieldFilter{Field: "level", Value: "ERROR"}, Right: &query.FieldFilter{Field: "service", Value: "API"}}},
}

func experiment098Expected(rows []*storage.LogEntry, ref query.Filter) (ids []string) {
	for _, row := range rows {
		if ref.Match(row) {
			ids = append(ids, row.ID)
		}
	}
	return
}

func experiment098DB(tb testing.TB, rows []*storage.LogEntry) *storage.BadgerStorage {
	tb.Helper()
	db, err := storage.NewBadgerStorage(storage.Config{DBPath: tb.TempDir(), RetentionSize: 100 * 1024 * 1024, RetentionDays: 36500})
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = db.Close() })
	for i := 0; i < len(rows); i += 64 {
		end := min(i+64, len(rows))
		// Production synced compare-and-commit, but setup is not measured.
		var previous []byte
		if i > 0 {
			previous = []byte(fmt.Sprint(i))
		}
		if err := db.CommitSource("synthetic-query.log", previous, []byte(fmt.Sprint(end)), rows[i:end]); err != nil {
			tb.Fatal(err)
		}
	}
	return db
}

func experiment098HTTP(tb testing.TB, s *Server, body []byte, expected []string) {
	tb.Helper()
	req := httptest.NewRequest(http.MethodPost, "/query", bytes.NewReader(body))
	rr := httptest.NewRecorder()
	s.handleQuery(rr, req)
	if rr.Code != http.StatusOK {
		tb.Fatalf("HTTP %d: %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Logs  []*storage.LogEntry
		Total int
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		tb.Fatal(err)
	}
	ids := make([]string, len(resp.Logs))
	for i, row := range resp.Logs {
		ids[i] = row.ID
	}
	if resp.Total != len(expected) || !slices.Equal(ids, expected[:min(20, len(expected))]) {
		tb.Fatalf("unexpected result total=%d IDs=%v want total=%d", resp.Total, ids, len(expected))
	}
}

func BenchmarkExperiment098HTTP(b *testing.B) {
	rows := queryExperimentHTTPRows(2048)
	db := experiment098DB(b, rows)
	s := NewServer(db, nil)
	var bodies [][]byte
	var wants [][]string
	for _, tc := range experiment098Queries {
		body, err := json.Marshal(map[string]any{"query": tc.expr, "limit": 20})
		if err != nil {
			b.Fatal(err)
		}
		bodies = append(bodies, body)
		wants = append(wants, experiment098Expected(rows, tc.ref))
		experiment098HTTP(b, s, body, wants[len(wants)-1])
	}
	b.ReportAllocs()
	var times []int64
	i := 0
	for b.Loop() {
		start := time.Now()
		experiment098HTTP(b, s, bodies[i%len(bodies)], wants[i%len(wants)])
		times = append(times, time.Since(start).Nanoseconds())
		i++
	}
	slices.Sort(times)
	b.ReportMetric(float64(times[(len(times)-1)*95/100]), "p95-ns")
}

func TestExperiment098HTTPAndSubscriptions(t *testing.T) {
	rows := queryExperimentHTTPRows(64)
	s := NewServer(experiment098DB(t, rows), nil)
	for _, tc := range experiment098Queries {
		body, err := json.Marshal(map[string]any{"query": tc.expr, "limit": 20})
		if err != nil {
			t.Fatal(err)
		}
		experiment098HTTP(t, s, body, experiment098Expected(rows, tc.ref))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/logs", s.handleWebSocket)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	clients := []*websocket.Conn{}
	refs := experiment098Queries[:3]
	for _, tc := range refs {
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/logs", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		clients = append(clients, conn)
		if err := conn.WriteJSON(map[string]string{"action": "subscribe", "query": tc.expr}); err != nil {
			t.Fatal(err)
		}
		if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var initial struct {
			Type  string
			Logs  []*storage.LogEntry
			Total int
		}
		if err := conn.ReadJSON(&initial); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(initial.Logs))
		for i, row := range initial.Logs {
			ids[i] = row.ID
		}
		want := experiment098Expected(rows, tc.ref)
		if initial.Type != "results" || initial.Total != len(want) || !slices.Equal(ids, want) {
			t.Fatalf("unexpected initial %s %v", tc.expr, ids)
		}
	}
	live := queryExperimentHTTPRows(40)
	for i, row := range live {
		row.ID = fmt.Sprintf("live-%d", i)
		s.BroadcastLog(row)
	}
	// Broadcast a sentinel qualifying for each individual subscription;
	// compare ordered IDs through sentinel (not uncertain negative timeout).
	sentinels := []*storage.LogEntry{
		{ID: "end-keyword", Message: "TIMEOUT", Fields: map[string]any{}},
		{ID: "end-unicode", Fields: map[string]any{"service": "cafÉ"}},
		{ID: "end-exact", Fields: map[string]any{"service": "API"}},
	}
	for _, row := range sentinels {
		s.BroadcastLog(row)
	}
	for i, conn := range clients {
		want := experiment098Expected(append(live, sentinels...), refs[i].ref)
		for _, id := range want {
			var got struct {
				Type  string
				Entry storage.LogEntry
			}
			if err := conn.ReadJSON(&got); err != nil {
				t.Fatal(err)
			}
			if got.Type != "log" || got.Entry.ID != id {
				t.Fatalf("%s got %q want %q", refs[i].expr, got.Entry.ID, id)
			}
		}
	}
}
