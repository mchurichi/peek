package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// handleSSE implements a bounded experiment: use POST with the same
// subscription JSON as WS, returning text/event-stream. POST avoids leaking
// query details into URLs and arbitrary URL-length limits; changing a
// subscription closes the old stream and starts a fresh snapshot.
func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Match the default WebSocket upgrader's same-host Origin check.
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
	}
	var msg struct {
		Action string `json:"action"`
		Query  string `json:"query"`
		Start  string `json:"start"`
		End    string `json:"end"`
	}
	if err := json.NewDecoder(r.Body).Decode(&msg); err != nil || msg.Action != "subscribe" {
		http.Error(w, "invalid subscription", http.StatusBadRequest)
		return
	}
	filter, tr, err := s.compileSubscription(msg.Query, msg.Start, msg.End)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid query: %v", err), http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	c := &client{
		cancel:       cancel,
		send:         make(chan interface{}, 100),
		done:         make(chan struct{}),
		filter:       filter,
		timeRange:    tr,
		initializing: true,
	}
	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		http.Error(w, "server stopping", http.StatusServiceUnavailable)
		return
	}
	s.sseClients[c] = struct{}{}
	s.pumps.Add(1)
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.sseClients, c)
		s.mu.Unlock()
		close(c.done)
		s.pumps.Done()
	}()

	// While the initial query runs, the handler owns all HTTP writes,
	// allowing the same concurrent queue drain as the WS write pump.
	initResult := make(chan bool, 1)
	initFinished := make(chan struct{})
	go func() {
		defer close(initFinished)
		initResult <- s.sendInitialResults(c, filter)
	}()
	defer func() { <-initFinished }()
	rc := http.NewResponseController(w)
	streamStarted := false

	// Deadlines bound an unresponsive network writer; never let it block
	// ingestion or shutdown. The queue overflow cancellation follows the
	// same reconnect-with-fresh-snapshot contract as WS, not durable replay.
	write := func(frame []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := rc.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return err
		}
		if !streamStarted {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Accel-Buffering", "no")
			streamStarted = true
		}
		if _, err := w.Write(frame); err != nil {
			return err
		}
		if err := rc.Flush(); err != nil {
			return err
		}
		return rc.SetWriteDeadline(time.Time{})
	}

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case ok := <-initResult:
			initResult = nil
			if !ok {
				http.Error(w, "initial query failed", http.StatusInternalServerError)
				return
			}
		case m := <-c.send:
			payload, err := json.Marshal(logPayload(m))
			if err != nil {
				return
			}
			frame := append(append([]byte("data: "), payload...), '\n', '\n')
			if err := write(frame); err != nil {
				return
			}
		case <-ticker.C:
			if !streamStarted {
				continue
			}
			if err := write([]byte(": keepalive\n\n")); err != nil {
				return
			}
		}
	}
}
