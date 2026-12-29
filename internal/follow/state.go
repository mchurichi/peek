// Package follow reconciles local paths and commits complete byte ranges.
package follow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"time"

	"github.com/mchurichi/peek/pkg/storage"
)

const (
	maxSources     = 32
	maxOpen        = 64 // retained handles, including drains
	maxHistory     = 64
	maxArchives    = 128
	maxGaps        = 32
	maxDirEntries  = 4096
	maxLine        = 256 << 10
	chunkSize      = 64 << 10
	batchRecords   = 256
	catchUpChunk   = 4 * chunkSize
	catchUpRecords = 4 * batchRecords
	pollInterval   = 250 * time.Millisecond
	drainGrace     = 5 * time.Second
)

// One source snapshot is the atomic unit of recovery. Generations[0] owns
// the primary path. Earlier files may still grow after a rename.
type checkpoint struct {
	Generations []generation `json:"generations"`
	Uncertain   bool         `json:"uncertain,omitempty"`
	Excluded    []string     `json:"excluded,omitempty"`
	Gaps        []gap        `json:"gaps,omitempty"`
	GapCount    int          `json:"gap_count"`
}

type generation struct {
	ID            string    `json:"id"`
	FileID        string    `json:"file_id"`
	Path          string    `json:"path"`
	State         string    `json:"state"`
	Inferred      bool      `json:"inferred,omitempty"`
	Offset        int64     `json:"offset"`
	Initial       int64     `json:"initial_offset"`
	Size          int64     `json:"size"`
	Anchor        string    `json:"anchor"`
	Skip          bool      `json:"skip_fragment,omitempty"`
	LastCommit    time.Time `json:"last_ingested"`
	Rejected      int       `json:"rejected"`
	LastRejection string    `json:"last_rejection,omitempty"`
}

type gap struct {
	At          time.Time `json:"at"`
	Reason      string    `json:"reason"`
	Generation  string    `json:"generation"`
	Offset      int64     `json:"offset"`
	ObservedEnd int64     `json:"observed_end"`
}

func (c *checkpoint) report(g generation, reason string) {
	c.GapCount++
	c.Gaps = append(c.Gaps, gap{time.Now().UTC(), reason, g.ID, g.Offset, g.Size})
	if len(c.Gaps) > maxGaps {
		c.Gaps = slices.Clone(c.Gaps[len(c.Gaps)-maxGaps:])
	}
}

type source struct {
	path string
	checkpoint
	lastWarning time.Time
	saved       []byte
	err         string
	retry       time.Time
	backoff     time.Duration
}

func (m *Manager) load(s *source) error {
	data, err := m.pipe.DB.SourceCheckpoint(s.path)
	if err != nil {
		return err
	}
	var c checkpoint
	if data != nil {
		if err = json.Unmarshal(data, &c); err != nil {
			return err
		}
		if len(c.Generations) == 0 {
			return errors.New("invalid empty checkpoint")
		}
	}
	if n := len(c.Gaps); n > 0 {
		s.lastWarning = c.Gaps[n-1].At
	}
	s.checkpoint = c
	s.saved = data
	return nil
}

func (m *Manager) save(s *source, entries []*storage.LogEntry) error {
	data, err := json.Marshal(s.checkpoint)
	if err != nil {
		return err
	}
	if err = m.pipe.Commit(s.path, s.saved, data, entries); err != nil {
		return fmt.Errorf("checkpoint: %w", err)
	}
	for _, gap := range s.Gaps {
		if gap.At.After(s.lastWarning) {
			log.Printf("follow gap %s generation %s at %d (last observed size %d): %s", s.path, gap.Generation, gap.Offset, gap.ObservedEnd, gap.Reason)
			s.lastWarning = gap.At
		}
	}
	s.saved = data
	return nil
}

// Sample fixed ranges of the committed prefix. Appending to a short file
// must not change its saved fingerprint. This is evidence, not a unique ID.
func anchor(f *os.File, end int64) (string, error) {
	if end == 0 {
		return "", nil
	}
	var buf [256]byte
	n := min(end, 128)
	if _, err := f.ReadAt(buf[:n], 0); err != nil {
		return "", err
	}
	if _, err := f.ReadAt(buf[128:128+n], end-n); err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf[:])
	return hex.EncodeToString(sum[:]), nil
}

type candidate struct {
	path, id string
	size     int64
}

func inspect(path string) (*os.File, candidate, error) {
	f, err := openFile(path)
	if err != nil {
		return nil, candidate{}, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	if err != nil {
		f.Close()
		return nil, candidate{}, err
	}
	id, err := fileID(f, info)
	if err != nil {
		f.Close()
		return nil, candidate{}, err
	}
	return f, candidate{path, id, info.Size()}, nil
}

func valid(f *os.File, g generation, size int64) (bool, error) {
	if size < g.Size || size < g.Offset {
		return false, nil
	}
	a, err := anchor(f, g.Offset)
	return a == g.Anchor, err
}
