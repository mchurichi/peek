package follow

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mchurichi/peek/internal/ingest"
)

// One owner, no queues. Process at most one bounded chunk per generation
// per round. A slow storage commit applies backpressure directly to readers.
type Manager struct {
	// CatchUpGuard optionally reserves a round without registered live clients.
	// A nil release means the ordinary cap must be used. Configure before Run.
	CatchUpGuard    func() func()
	pipe            *ingest.Pipeline
	patterns        []string
	fromStart       bool
	dbPath          string
	sources         map[string]*source
	open            map[string]*cursor
	buf, verify     [catchUpChunk]byte
	discoveryErrors []string
	snapshot        atomic.Value
	archiveCheck    map[string]time.Time
}

func randomID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func New(p *ingest.Pipeline, patterns []string, fromStart bool, dbPath string) (*Manager, error) {
	m := &Manager{archiveCheck: map[string]time.Time{}, pipe: p, fromStart: fromStart, sources: map[string]*source{}, open: map[string]*cursor{}}
	for _, pattern := range patterns {
		if pattern == "" {
			return nil, errors.New("empty follow path")
		}
		path, err := filepath.Abs(pattern)
		if err != nil {
			return nil, err
		}
		if _, err = filepath.Match(path, ""); err != nil {
			return nil, fmt.Errorf("follow %q: %w", pattern, err)
		}
		m.patterns = append(m.patterns, path)
	}
	if dbPath != "" {
		path, err := filepath.Abs(dbPath)
		if err != nil {
			return nil, err
		}
		m.dbPath = path
		if real, err := filepath.EvalSymlinks(path); err == nil {
			m.dbPath = real
		}
	}
	m.updateStatus()
	return m, nil
}

func (m *Manager) Run(ctx context.Context) {
	defer m.close()
	var next time.Time
	for ctx.Err() == nil {
		now := time.Now()
		scan := !now.Before(next)
		if scan {
			next = now.Add(pollInterval)
		}
		busy := m.step(ctx, now, scan)
		if busy {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Until(next)):
		}
	}
}

func (m *Manager) close() {
	for id := range m.open {
		m.closeCursor(id)
	}
}

func (m *Manager) discover() {
	m.discoveryErrors = nil
	var paths []string
	for _, pattern := range m.patterns {
		if !strings.ContainsAny(pattern, "*?[") {
			paths = append(paths, pattern)
			continue
		}
		matches, err := filepath.Glob(pattern)
		if err != nil || len(matches) == 0 {
			m.discoveryErrors = append(m.discoveryErrors, "waiting for matches: "+pattern)
		}
		paths = append(paths, matches...)
	}
	slices.Sort(paths)
	for _, path := range slices.Compact(paths) {
		if _, ok := m.sources[path]; ok {
			continue
		}
		if m.dbPath != "" {
			real, err := filepath.EvalSymlinks(path)
			if err != nil {
				real = path
			}
			if rel, err := filepath.Rel(m.dbPath, real); err == nil && filepath.IsLocal(rel) {
				m.discoveryErrors = append(m.discoveryErrors, "ignored database path: "+path)
				continue
			}
		}
		if len(m.sources) >= maxSources {
			m.discoveryErrors = append(m.discoveryErrors, "source limit reached")
			break
		}
		s := &source{path: path}
		if err := m.load(s); err != nil {
			m.discoveryErrors = append(m.discoveryErrors, fmt.Sprintf("%s: %v", path, err))
			continue
		}
		m.sources[path] = s
	}
}

func (m *Manager) step(ctx context.Context, now time.Time, scan bool) bool {
	if scan {
		m.discover()
	}
	paths := make([]string, 0, len(m.sources))
	for path := range m.sources {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	busy := false
	for _, path := range paths {
		if ctx.Err() != nil {
			break
		}
		s := m.sources[path]
		if now.Before(s.retry) || (!scan && s.err != "") {
			continue
		}
		if scan {
			err := m.reconcile(s)
			if err != nil {
				// The pathname might disappear before a replacement exists. Keep
				// draining the existing open object while retrying the name.
				if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, os.ErrPermission) {
					m.fail(s, now, err)
					continue
				}
				s.warn(now, err)
			} else {
				s.err = ""
			}
		}
		if scan && !now.Before(m.archiveCheck[path]) {
			m.archiveCheck[path] = now.Add(drainGrace)
			if err := m.refresh(s); err != nil {
				m.fail(s, now, err)
				continue
			}
		}
		for i := range s.Generations {
			if ctx.Err() != nil {
				break
			}
			g := &s.Generations[i]
			if g.State == "lost" || g.State == "retired" || g.State == "missing" {
				continue
			}
			if m.open[g.ID] == nil && scan {
				if err := m.reopen(s, g); err != nil {
					m.fail(s, now, err)
					break
				}
			}
			r := m.open[g.ID]
			if r == nil {
				continue
			}
			more, err := m.read(s, g, r, now)
			if err != nil {
				m.fail(s, now, err)
				break
			}
			busy = busy || more
		}
		if s.err == "" {
			s.backoff = 0
		}
	}
	if scan || !busy {
		m.updateStatus()
	}
	return busy
}

func (s *source) warn(now time.Time, err error) {
	if s.err != err.Error() {
		log.Printf("follow %s: %v", s.path, err)
	}
	s.err = err.Error()
	s.backoff = min(5*time.Second, max(pollInterval, 2*s.backoff))
	s.retry = now.Add(s.backoff)
}

// Reload from durable state after a read or transaction error. Preserve
// open handles so a transient failure cannot orphan a renamed file.
func (m *Manager) fail(s *source, now time.Time, err error) {
	s.warn(now, err)
	if err := m.load(s); err != nil {
		s.err = err.Error()
		for _, g := range s.Generations {
			m.closeCursor(g.ID)
		}
		delete(m.sources, s.path)
		m.discoveryErrors = append(m.discoveryErrors, s.path+": "+s.err)
		return
	}
	for _, g := range s.Generations {
		if r := m.open[g.ID]; r != nil {
			*r = cursor{file: r.file, pos: g.Offset, tail: g.Anchor}
		}
	}
}

// A retired or temporarily missing archive can grow after its handle was
// released. Recheck one directory per source, not once per missing file.
func (m *Manager) refresh(s *source) error {
	var v inventory
	changed := false
	for i := range s.Generations {
		g := &s.Generations[i]
		if g.State != "retired" && g.State != "missing" {
			continue
		}
		if v.byID == nil {
			v = siblings(s.path, true)
		}
		a, ok := v.byID[g.FileID]
		if !ok || a.path == s.path || g.State == "retired" && a.size <= g.Size {
			continue
		}
		if len(m.open) >= maxOpen {
			break
		}
		f, c, err := inspect(a.path)
		if err != nil {
			continue
		}
		ok, err = valid(f, *g, c.size)
		if err != nil || !ok || c.id != g.FileID {
			f.Close()
			continue
		}
		g.State = "draining"
		g.Path = c.path
		m.retain(*g, f)
		changed = true
	}
	if changed {
		return m.save(s, nil)
	}
	return nil
}

func (m *Manager) reopen(s *source, g *generation) error {
	if len(m.open) >= maxOpen {
		if g.State == "active" {
			s.err = "open file limit reached, waiting for a drain"
			return nil
		}
		g.State = "missing"
		s.report(*g, "open file limit reached, recovery deferred")
		return m.save(s, nil)
	}
	f, c, err := inspect(g.Path)
	if err != nil || c.id != g.FileID {
		if f != nil {
			f.Close()
		}
		a, ok := siblings(s.path, true).byID[g.FileID]
		if !ok {
			if g.State == "active" || g.State == "missing" {
				return nil
			}
			g.State = "missing"
			s.report(*g, "draining generation unavailable")
			return m.save(s, nil)
		}
		f, c, err = inspect(a.path)
		if err != nil {
			return err
		}
	}
	if c.id != g.FileID {
		f.Close()
		return nil
	}
	ok, err := valid(f, *g, c.size)
	if err != nil {
		f.Close()
		return err
	}
	if !ok {
		f.Close()
		if g.State == "active" {
			return nil
		}
		g.State = "lost"
		s.report(*g, "archive continuity mismatch")
		return m.save(s, nil)
	}
	m.retain(*g, f)
	if g.Path != c.path {
		g.Path = c.path
		return m.save(s, nil)
	}
	return nil
}

type status struct {
	Path  string `json:"path"`
	State string `json:"state"`
	Error string `json:"last_error,omitempty"`
	Lag   int64  `json:"lag"`
	checkpoint
}

func (m *Manager) updateStatus() {
	rows := []status{}
	for _, s := range m.sources {
		row := status{Path: s.path, State: "following", Error: s.err, checkpoint: s.checkpoint}
		if s.err != "" {
			row.State = "retrying"
			if strings.HasPrefix(s.err, "alias of ") {
				row.State = "alias"
			}
		}
		for _, g := range s.Generations {
			if g.State == "active" || g.State == "draining" {
				row.Lag += max(0, g.Size-g.Offset)
			}
		}
		row.Excluded = nil
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b status) int { return strings.Compare(a.Path, b.Path) })
	data, _ := json.Marshal(map[string]any{"sources": rows, "discovery_errors": m.discoveryErrors, "open": len(m.open),
		"limits": map[string]int{"sources": maxSources, "open": maxOpen, "readers": 1, "queue": 0, "line_bytes": maxLine, "chunk_bytes": chunkSize, "batch_records": batchRecords, "catch_up_chunk_bytes": catchUpChunk, "catch_up_batch_records": catchUpRecords}})
	m.snapshot.Store(data)
}

// Status returns immutable JSON without blocking on file or database I/O.
func (m *Manager) Status() []byte { return m.snapshot.Load().([]byte) }
