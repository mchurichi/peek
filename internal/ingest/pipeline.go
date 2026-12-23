// Package ingest shares parsing and post-commit publication across inputs.
package ingest

import (
	"github.com/mchurichi/peek/pkg/parser"
	"github.com/mchurichi/peek/pkg/storage"
)

type Backend interface {
	Store(*storage.LogEntry) error
	SourceCheckpoint(string) ([]byte, error)
	CommitSource(string, []byte, []byte, []*storage.LogEntry) error
}

type Pipeline struct {
	DB       Backend
	format   string
	detector *parser.Detector
	publish  func(*storage.LogEntry)
}

func New(db Backend, format string, publish func(*storage.LogEntry)) *Pipeline {
	return &Pipeline{db, format, parser.NewDetector(), publish}
}

func (p *Pipeline) Parse(line string) (*storage.LogEntry, error) {
	return p.detector.ParseWithFormat(line, p.format)
}

// Commit only publishes entries once their storage transaction succeeds.
// Stdin has no durable cursor and submits one record at a time.
func (p *Pipeline) Commit(path string, previous, next []byte, entries []*storage.LogEntry) error {
	var err error
	if path == "" {
		err = p.DB.Store(entries[0])
	} else {
		err = p.DB.CommitSource(path, previous, next, entries)
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		p.publish(e)
	}
	return nil
}
