package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mchurichi/peek/pkg/storage"
)

type sseMessage struct {
	Type  string             `json:"type"`
	Logs  []storage.LogEntry `json:"logs"`
	Total int                `json:"total"`
	Entry storage.LogEntry   `json:"entry"`
}

func openSSE(t *testing.T, ctx context.Context, url, q, start, end string) (*http.Response, *bufio.Reader) {
	t.Helper()
	body := mustJSON(t, map[string]string{"action": "subscribe", "query": q, "start": start, "end": end})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		_ = resp.Body.Close()
		t.Fatalf("unexpected HTTP response: %v %v", resp.StatusCode, resp.Header)
	}
	return resp, bufio.NewReader(resp.Body)
}

func nextSSE(t *testing.T, reader *bufio.Reader) sseMessage {
	t.Helper()
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, "data: ") {
		t.Fatalf("unexpected frame: %q", line)
	}
	var msg sseMessage
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &msg); err != nil {
		t.Fatal(err)
	}
	if blank, err := reader.ReadString('\n'); err != nil || blank != "\n" {
		t.Fatalf("bad frame terminator %q: %v", blank, err)
	}
	return msg
}

func TestSSESubscriptionRangeHistoricalReconnect(t *testing.T) {
	db := newTestStorage(t)
	now := time.Now().UTC().Truncate(time.Second)
	fresh := now.Add(-time.Minute)
	s := NewServer(db, &fresh)
	mux := http.NewServeMux()
	mux.HandleFunc("/logs/sse", s.handleSSE)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	storeLog(t, db, "too-old", "ERROR", "excluded", now.Add(-5*time.Minute), nil)
	storeLog(t, db, "keep", "ERROR", "keep", now.Add(-5*time.Second), nil)
	storeLog(t, db, "info", "INFO", "ignore", now.Add(-4*time.Second), nil)
	url := ts.URL + "/logs/sse"
	resp, reader := openSSE(t, ctx, url, "level:ERROR", now.Add(-20*time.Second).Format(time.RFC3339), now.Add(time.Second).Format(time.RFC3339))
	defer resp.Body.Close()
	first := nextSSE(t, reader)
	if first.Type != "results" || first.Total != 1 || len(first.Logs) != 1 || first.Logs[0].ID != "keep" {
		t.Fatalf("initial: %+v", first)
	}
	for _, entry := range []*storage.LogEntry{
		{ID: "skip1", Level: "INFO", Timestamp: now},
		{ID: "skip2", Level: "ERROR", Timestamp: now.Add(time.Minute)},
		{ID: "late", Level: "ERROR", Timestamp: now.Add(-15 * time.Second), Message: "Unicode café\nnewline"},
	} {
		if err := db.Store(entry); err != nil {
			t.Fatal(err)
		}
		s.BroadcastLog(entry)
	}
	live := nextSSE(t, reader)
	if live.Type != "log" || live.Entry.ID != "late" || live.Entry.Message != "Unicode café\nnewline" {
		t.Fatalf("live: %+v", live)
	}

	// Re-subscribe via a new POST; persisted data while disconnected must
	// appear in fresh query results, within the original snapshot limit.
	_ = resp.Body.Close()
	storeLog(t, db, "offline", "INFO", "offline", now, nil)
	resp2, reader2 := openSSE(t, ctx, url, "level:INFO", "", "")
	defer resp2.Body.Close()
	next := nextSSE(t, reader2)
	if next.Type != "results" || next.Total != 3 || len(next.Logs) != 3 {
		t.Fatalf("new subscription: %+v", next)
	}
	got := map[string]bool{}
	for _, l := range next.Logs {
		got[l.ID] = true
	}
	for _, id := range []string{"info", "skip1", "offline"} {
		if !got[id] {
			t.Fatalf("missing %s", id)
		}
	}
	e := &storage.LogEntry{ID: "new", Level: "INFO", Timestamp: now}
	s.BroadcastLog(e)
	if msg := nextSSE(t, reader2); msg.Entry.ID != "new" || msg.Type != "log" {
		t.Fatalf("new live: %+v", msg)
	}
}

func TestSSEInvalidRequests(t *testing.T) {
	s := NewServer(newTestStorage(t), nil)
	for _, tc := range []struct {
		method, body string
		status       int
	}{
		{"GET", "", 405}, {"POST", "{", 400}, {"POST", `{"action":"unsubscribe"}`, 400},
		{"POST", `{"action":"subscribe","query":"level:[bad"}`, 400},
	} {
		w := httptest.NewRecorder()
		s.handleSSE(w, httptest.NewRequest(tc.method, "/logs/sse", strings.NewReader(tc.body)))
		if w.Code != tc.status {
			t.Fatalf("got %d for %q want %d", w.Code, tc.body, tc.status)
		}
	}
	req := httptest.NewRequest("POST", "/logs/sse", strings.NewReader(`{"action":"subscribe"}`))
	req.Header.Set("Origin", "https://another.example")
	w := httptest.NewRecorder()
	s.handleSSE(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin response %d", w.Code)
	}

}

func TestSSESlowSubscriberCancelsWithoutBlocking(t *testing.T) {
	// Deterministic queue pressure tests both paths without depending on TCP
	// buffer sizes. A fresh snapshot on reconnect is tested separately.
	for _, initializing := range []bool{false, true} {
		s := NewServer(newTestStorage(t), nil)
		ctx, cancel := context.WithCancel(context.Background())
		c := &client{cancel: cancel, initializing: initializing, filter: &storage.AllFilter{}, send: make(chan interface{}, 1), done: make(chan struct{})}
		s.sseClients[c] = struct{}{}
		s.BroadcastLog(&storage.LogEntry{ID: "first"})
		s.BroadcastLog(&storage.LogEntry{ID: "second"})
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
			t.Fatal("full queue did not cancel slow subscriber")
		}
		cancel()
	}
}

func TestSSEShutdownJoinsOpenStream(t *testing.T) {
	s := NewServer(newTestStorage(t), nil)
	ln, err := s.Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- s.Serve(ln) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer s.Shutdown(ctx)
	resp, reader := openSSE(t, ctx, fmt.Sprintf("http://127.0.0.1:%d/logs/sse", ln.Addr().(*net.TCPAddr).Port), "*", "", "")
	defer resp.Body.Close()
	if msg := nextSSE(t, reader); msg.Type != "results" {
		t.Fatalf("initial: %+v", msg)
	}
	s.Shutdown(ctx)
	if err := <-serveDone; err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	n := len(s.sseClients)
	s.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d streams survived shutdown", n)
	}
}

// Exercise an actual HTTP/1.1 client which stops reading after the snapshot.
// Queue cancellation must not stall publication; the write deadline bounds
// network backpressure cleanup even if the peer never consumes more bytes.
func TestSSESlowNetworkCloses(t *testing.T) {
	s := NewServer(newTestStorage(t), nil)
	ts := httptest.NewServer(http.HandlerFunc(s.handleSSE))
	defer ts.Close()
	addr := strings.TrimPrefix(ts.URL, "http://")
	tcpAddr, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.DialTCP("tcp", nil, tcpAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadBuffer(1024); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	body := `{"action":"subscribe","query":"*"}`
	if _, err := fmt.Fprintf(conn, "POST /logs/sse HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", addr, len(body), body); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if msg := nextSSE(t, bufio.NewReader(response.Body)); msg.Type != "results" {
		t.Fatalf("initial: %+v", msg)
	}
	// Stop reading entirely. Reuse a single immutable 32 KiB payload so
	// this test measures queue pressure, not fixture allocation cost.
	payload := strings.Repeat("x", 32*1024)
	start := time.Now()
	for i := 0; i < 300; i++ {
		s.BroadcastLog(&storage.LogEntry{ID: fmt.Sprint(i), Message: payload, Raw: payload})
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("publication blocked by slow network client")
	}
	for deadline := time.Now().Add(8 * time.Second); ; {
		s.mu.RLock()
		n := len(s.sseClients)
		s.mu.RUnlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d lingering stream(s) after overflow", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
