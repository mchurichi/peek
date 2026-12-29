package server

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/mchurichi/peek/pkg/query"
	"github.com/mchurichi/peek/pkg/storage"
)

//go:embed index.html
var indexHTML string

//go:embed van.min.js
var vanJS []byte

// Server represents the HTTP server
type Server struct {
	registrationGate     sync.Mutex // order: registrationGate, then mu; broadcasts only use mu
	waitingRegistrations atomic.Int32
	activeQueries        atomic.Int32
	storage              *storage.BadgerStorage
	upgrader             websocket.Upgrader
	clients              map[*websocket.Conn]*client
	mu                   sync.RWMutex
	defaultFilter        query.Filter // Default filter applied to all queries (e.g., for fresh mode)
	httpServer           *http.Server
	Sources              func() []byte
	stopping             bool
	pumps                sync.WaitGroup
}

type client struct {
	conn         *websocket.Conn
	query        string
	filter       query.Filter
	timeRange    *storage.TimeRange
	initializing bool
	pending      []*storage.LogEntry
	// send carries either *storage.LogEntry (live stream) or map[string]interface{} (results/control).
	// All writes to conn are serialised through writePump which drains this channel.
	send chan interface{}
	done chan struct{}
}

// NewServer creates a new HTTP server
func NewServer(storage *storage.BadgerStorage, startTime *time.Time) *Server {
	s := &Server{
		storage: storage,
		clients: make(map[*websocket.Conn]*client),
	}

	// If startTime is provided, create a default filter for fresh mode
	if startTime != nil {
		s.defaultFilter = &query.TimestampRangeFilter{
			Start: *startTime,
			End:   time.Time{}, // No end time
		}
	}

	return s
}

// Start starts the HTTP server
func (s *Server) Start(port int) error {
	ln, err := s.Listen(port)
	if err != nil {
		return err
	}
	return s.Serve(ln)
}

// Listen binds before collection starts, so a port conflict cannot advance checkpoints.
func (s *Server) Listen(port int) (net.Listener, error) {
	host := ""
	if s.Sources != nil {
		host = "127.0.0.1"
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", host, port))
	if err != nil {
		return nil, err
	}
	log.Printf("Starting server on http://localhost:%d", ln.Addr().(*net.TCPAddr).Port)
	mux := http.NewServeMux()

	// Serve static web UI
	mux.HandleFunc("/", s.handleIndex)

	// Serve bundled VanJS (avoids CDN dependency)
	mux.HandleFunc("/van.min.js", s.handleVanJS)

	// API endpoints
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/stats", s.handleStats)
	mux.HandleFunc("/query", s.handleQuery)
	mux.HandleFunc("/fields", s.handleFields)
	mux.HandleFunc("/logs", s.handleWebSocket)

	mux.HandleFunc("GET /sources", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if s.Sources == nil {
			_, _ = w.Write([]byte(`{"sources":[]}`))
			return
		}
		_, _ = w.Write(s.Sources())
	})
	s.httpServer = &http.Server{Handler: mux}
	return ln, nil
}

func (s *Server) Serve(ln net.Listener) error {
	if err := s.httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

// Shutdown joins WebSocket readers (including their initial queries) before storage closes.
func (s *Server) Shutdown(ctx context.Context) {
	s.mu.Lock()
	s.stopping = true
	for conn := range s.clients {
		conn.Close()
	}
	s.mu.Unlock()
	if s.httpServer != nil {
		if err := s.httpServer.Shutdown(ctx); err != nil {
			_ = s.httpServer.Close()
		}
	}
	s.pumps.Wait()
}

// handleVanJS serves the bundled VanJS library
func (s *Server) handleVanJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript")
	w.Header().Set("Cache-Control", "max-age=86400")
	if _, err := w.Write(vanJS); err != nil {
		log.Printf("error writing van.js response: %v", err)
	}
}

// handleIndex serves the web UI
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	w.Write([]byte(indexHTML))
}

// handleHealth handles GET /health
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	stats, err := s.storage.GetStats()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	response := map[string]interface{}{
		"status":        "ok",
		"logs_stored":   stats.TotalLogs,
		"db_size_bytes": int64(stats.DBSizeMB * 1024 * 1024),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// handleStats handles GET /stats
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	stats, err := s.storage.GetStats()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	response := map[string]interface{}{
		"total_logs": stats.TotalLogs,
		"db_size_mb": stats.DBSizeMB,
		"levels":     stats.Levels,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// handleQuery handles POST /query
func (s *Server) handleQuery(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Query  string `json:"query"`
		Limit  int    `json:"limit"`
		Offset int    `json:"offset"`
		Start  string `json:"start"`
		End    string `json:"end"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	// Default values
	if req.Limit == 0 {
		req.Limit = 100
	}

	// Parse query
	queryStr := req.Query
	if queryStr == "" {
		queryStr = "*"
	}

	q, err := query.Parse(queryStr)
	if err != nil {
		http.Error(w, fmt.Sprintf("Invalid query: %v", err), http.StatusBadRequest)
		return
	}

	// Apply default filter (e.g., for fresh mode)
	var filter query.Filter = q
	if s.defaultFilter != nil {
		filter = &query.AndFilter{
			Left:  s.defaultFilter,
			Right: q,
		}
	}

	// Parse optional time range parameters.
	var tr *storage.TimeRange
	var rangeStart, rangeEnd time.Time
	if req.Start != "" {
		if t, err := time.Parse(time.RFC3339, req.Start); err == nil {
			rangeStart = t
		}
	}
	if req.End != "" {
		if t, err := time.Parse(time.RFC3339, req.End); err == nil {
			rangeEnd = t
		}
	}
	if !rangeStart.IsZero() || !rangeEnd.IsZero() {
		tr = &storage.TimeRange{Start: rangeStart, End: rangeEnd}
		// Also apply the time range as a filter so boundary conditions are correct.
		filter = &query.AndFilter{
			Left:  filter,
			Right: &query.TimestampRangeFilter{Start: rangeStart, End: rangeEnd},
		}
	}

	// Execute query
	executionStart := time.Now()
	s.activeQueries.Add(1)
	defer s.activeQueries.Add(-1)
	entries, total, err := s.storage.QueryWithTimeRange(filter, tr, req.Limit, req.Offset)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	took := time.Since(executionStart)

	// Ensure entries is never nil for JSON encoding
	if entries == nil {
		entries = []*storage.LogEntry{}
	}

	response := map[string]interface{}{
		"logs":    entries,
		"total":   total,
		"took_ms": took.Milliseconds(),
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

// handleFields handles GET /fields
func (s *Server) handleFields(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	q := r.URL.Query()
	var start, end time.Time

	if v := q.Get("start"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			start = t
		}
	}
	if v := q.Get("end"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			end = t
		}
	}

	fields, err := s.storage.GetFields(start, end)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"fields": fields})
}

// TryBeginCatchUp reserves one enlarged file batch without live clients.
// New WebSocket registration cannot cross the reservation; it gets an initial
// storage snapshot afterward. Existing clients always retain ordinary batching.
// The returned release must be called after commit and publication; nil means
// use the ordinary cap immediately. No waiting for the follower.
func (s *Server) TryBeginCatchUp() func() {
	// Existing HTTP readers should not repeatedly contend with enlarged rounds.
	// A query can start during an already selected round; queries never wait on this gate.
	if s.activeQueries.Load() != 0 || s.waitingRegistrations.Load() != 0 || !s.registrationGate.TryLock() {
		return nil
	}
	s.mu.RLock()
	allowed := len(s.clients) == 0 && !s.stopping && s.activeQueries.Load() == 0
	s.mu.RUnlock()
	if !allowed {
		s.registrationGate.Unlock()
		return nil
	}
	return s.registrationGate.Unlock
}

// handleWebSocket handles WS /logs
func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	// Give pending handshakes priority over another catch-up round. This gate
	// is independent of mu (BroadcastLog may acquire mu during the reservation).
	s.waitingRegistrations.Add(1)
	s.registrationGate.Lock()
	defer func() {
		s.waitingRegistrations.Add(-1)
		s.registrationGate.Unlock()
	}()

	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("WebSocket upgrade error: %v", err)
		return
	}

	c := &client{
		conn: conn,
		send: make(chan interface{}, 100),
		done: make(chan struct{}),
	}

	s.mu.Lock()
	if s.stopping {
		conn.Close()
		s.mu.Unlock()
		return
	}
	s.clients[conn] = c
	s.pumps.Go(func() { s.writePump(c) })
	s.pumps.Go(func() { s.readPump(c) })
	s.mu.Unlock()
}

// readPump reads messages from the WebSocket
func (s *Server) readPump(c *client) {
	defer func() {
		s.mu.Lock()
		delete(s.clients, c.conn)
		s.mu.Unlock()
		close(c.done)
		c.conn.Close()
	}()

	for {
		var msg struct {
			Action string `json:"action"`
			Query  string `json:"query"`
			Start  string `json:"start"`
			End    string `json:"end"`
		}

		if err := c.conn.ReadJSON(&msg); err != nil {
			break
		}

		if msg.Action == "subscribe" {
			queryStr := msg.Query
			if queryStr == "" {
				queryStr = "*"
			}

			c.query = queryStr

			// Parse query
			q, err := query.Parse(queryStr)
			if err != nil {
				log.Printf("Invalid query: %v", err)
				continue
			}

			// Apply default filter (e.g., for fresh mode)
			var filter query.Filter = q
			if s.defaultFilter != nil {
				filter = &query.AndFilter{
					Left:  s.defaultFilter,
					Right: q,
				}
			}

			// Parse optional time range.
			var tr *storage.TimeRange
			var rangeStart, rangeEnd time.Time
			if msg.Start != "" {
				if t, err := time.Parse(time.RFC3339, msg.Start); err == nil {
					rangeStart = t
				}
			}
			if msg.End != "" {
				if t, err := time.Parse(time.RFC3339, msg.End); err == nil {
					rangeEnd = t
				}
			}
			if !rangeStart.IsZero() || !rangeEnd.IsZero() {
				tr = &storage.TimeRange{Start: rangeStart, End: rangeEnd}
				filter = &query.AndFilter{
					Left:  filter,
					Right: &query.TimestampRangeFilter{Start: rangeStart, End: rangeEnd},
				}
			}

			s.mu.Lock()
			c.initializing = true
			c.filter = filter
			c.timeRange = tr

			s.mu.Unlock()
			s.sendInitialResults(c, filter)

		} else if msg.Action == "unsubscribe" {
			s.mu.Lock()
			c.filter = nil
			c.timeRange = nil
			s.mu.Unlock()
		}
	}
}

// writePump sends messages to the WebSocket — only goroutine allowed to write.
func (s *Server) writePump(c *client) {
	if c.conn != nil {
		defer c.conn.Close()
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case msg, ok := <-c.send:
			if !ok {
				c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}

			// Wrap raw log entries; pre-built maps pass through unchanged.
			var payload interface{}
			if entry, ok := msg.(*storage.LogEntry); ok {
				payload = map[string]interface{}{
					"type":  "log",
					"entry": entry,
				}
			} else {
				payload = msg
			}

			if err := c.conn.WriteJSON(payload); err != nil {
				return
			}

		case <-ticker.C:
			// Send ping to keep connection alive
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}

		case <-c.done:
			return
		}
	}
}

// sendInitialResults sends initial query results through the write channel.
func (s *Server) sendInitialResults(c *client, q query.Filter) {
	entries, total, err := s.storage.QueryWithTimeRange(q, c.timeRange, 100, 0)
	if err != nil {
		log.Printf("Query error: %v", err)
		return
	}

	msg := map[string]interface{}{
		"type":    "results",
		"logs":    entries,
		"total":   total,
		"took_ms": 0,
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	c.initializing = false
	c.enqueue(msg)
	for _, e := range c.pending {
		c.enqueue(e)
	}
	c.pending = nil
}

// A slow subscriber reconnects and gets a fresh query rather than holding
// up the transaction path or silently dropping individual records.
func (c *client) enqueue(msg any) {
	select {
	case <-c.done:
	case c.send <- msg:
	default:
		if c.conn != nil {
			c.conn.Close()
		}
	}
}

// BroadcastLog only receives committed entries. Event timestamps can be
// historical, so they cannot be used as a publication cursor.
func (s *Server) BroadcastLog(entry *storage.LogEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.clients {
		if c.filter == nil || !c.filter.Match(entry) {
			continue
		}
		if c.initializing {
			if len(c.pending) >= cap(c.send) {
				c.conn.Close()
				continue
			}
			c.pending = append(c.pending, entry)
		} else {
			c.enqueue(entry)
		}
	}
}
