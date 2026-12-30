package follow

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
	"unicode/utf8"

	"github.com/mchurichi/peek/pkg/storage"
)

// A cursor is entirely disposable. Reopening always starts at Offset,
// including when a very long unterminated line was being discarded.
type cursor struct {
	file      *os.File
	pos       int64
	tail      string
	partial   []byte
	oversized bool
	idle      time.Time
}

func (m *Manager) closeCursor(id string) {
	if r := m.open[id]; r != nil {
		r.file.Close()
		delete(m.open, id)
	}
}

func (m *Manager) retain(g generation, f *os.File) {
	if m.open[g.ID] != nil || len(m.open) >= maxOpen {
		f.Close()
		return
	}
	m.open[g.ID] = &cursor{file: f, pos: g.Offset, tail: g.Anchor}
}

func (m *Manager) read(s *source, g *generation, r *cursor, now time.Time) (bool, error) {
	info, err := r.file.Stat()
	if err != nil {
		return false, err
	}
	size := info.Size()
	ok, err := valid(r.file, *g, size)
	if err != nil {
		return false, err
	}
	if !ok {
		// Reconcile the active path before consuming any bytes from a rewrite.
		if g.State == "active" {
			return false, fmt.Errorf("file changed during read, reconciling")
		}
		g.State = "lost"
		s.report(*g, "draining file truncated or rewritten")
		m.closeCursor(g.ID)
		return false, m.save(s, nil)
	}
	if r.pos != g.Offset {
		a, err := anchor(r.file, r.pos)
		if err != nil {
			return false, err
		}
		if a != r.tail {
			s.report(*g, "uncommitted fragment changed, retrying at checkpoint")
			*r = cursor{file: r.file, pos: g.Offset, tail: g.Anchor}
			if err := m.save(s, nil); err != nil {
				return false, err
			}
		}
	}
	if size == r.pos {
		if g.State == "draining" {
			if r.idle.IsZero() {
				r.idle = now
			}
			if now.Sub(r.idle) >= drainGrace {
				if g.Offset < size {
					s.report(*g, "retired with incomplete line")
				}
				g.State = "retired"
				m.closeCursor(g.ID)
				return false, m.save(s, nil)
			}
		}
		return false, nil
	}
	r.idle = time.Time{}
	// Allow one large bounded round only when there is no other source or
	// open generation to starve. Do not wait to accumulate records.
	readLimit, lineLimit := m.batchLimits(size - r.pos)
	if readLimit > chunkSize && m.CatchUpGuard != nil {
		if release := m.CatchUpGuard(); release != nil {
			defer release()
		} else {
			readLimit, lineLimit = chunkSize, batchRecords
		}
	}
	data := m.buf[:min(size-r.pos, int64(readLimit))]
	n, err := r.file.ReadAt(data, r.pos)
	if err != nil && err != io.EOF {
		return false, err
	}
	if n == 0 {
		return false, io.ErrUnexpectedEOF
	}
	data = data[:n]
	start := g.Offset
	oldSize := g.Size
	g.Size = size

	var entries []*storage.LogEntry
	used := 0
	for lines := 0; used < n && lines < lineLimit; lines++ {
		rest := data[used:]
		i := bytes.IndexByte(rest, '\n')
		piece := rest
		if i >= 0 {
			piece = rest[:i]
		}
		if !g.Skip && !r.oversized {
			if len(r.partial)+len(piece) > maxLine {
				r.oversized = true
				r.partial = nil
			} else {
				r.partial = append(r.partial, piece...)
			}
		}
		used += len(piece)
		if i < 0 {
			break
		}
		used++
		end := r.pos + int64(used)
		line := bytes.TrimSuffix(r.partial, []byte{'\r'})
		var rejection string
		switch {
		case g.Skip:
			g.Skip = false
		case r.oversized:
			rejection = "oversized"
		case len(line) == 0:
			rejection = "empty"
		case !utf8.Valid(line):
			rejection = "invalid UTF-8"
		default:
			entry, err := m.pipe.Parse(string(line))
			if err != nil {
				rejection = err.Error()
			} else {
				entry.Source = &storage.FileSource{Name: filepath.Base(s.path), Path: s.path, Generation: g.ID, Offset: g.Offset, End: end}
				entries = append(entries, entry)
			}
		}
		if rejection != "" {
			g.Rejected++
			g.LastRejection = fmt.Sprintf("%s [%d,%d)", rejection, g.Offset, end)
		}
		g.Offset = end
		r.partial = nil
		r.oversized = false
	}
	// Detect a truncation racing with the read before persisting an anchor
	// from a different byte stream.
	verify := m.verify[:used]
	if _, err := r.file.ReadAt(verify, r.pos); err != nil {
		return false, err
	}
	if !bytes.Equal(data[:used], verify) {
		return false, fmt.Errorf("file changed during read")
	}
	r.pos += int64(used)
	r.tail, err = anchor(r.file, r.pos)
	if err != nil {
		return false, err
	}
	if start != g.Offset {
		g.Anchor, err = anchor(r.file, g.Offset)
		if err != nil {
			return false, err
		}
		if len(entries) > 0 {
			g.LastCommit = now.UTC()
		}
	}
	if start != g.Offset || oldSize != size {
		if err := m.save(s, entries); err != nil {
			return false, err
		}
	}
	return r.pos < size, nil
}

// batchLimits trades a larger transaction for fewer synced checkpoints on
// a backlogged single source. Multiple sources/drains retain the old cap.
func (m *Manager) batchLimits(backlog int64) (int, int) {
	if len(m.sources) == 1 && len(m.open) == 1 && backlog >= catchUpChunk {
		return catchUpChunk, catchUpRecords
	}
	return chunkSize, batchRecords
}
