package storage

import "time"

// Engine is the storage surface used by the CLI, HTTP server and ingestion.
// The production implementation is the durable segment store.
type Engine interface {
	Store(*LogEntry) error
	SourceCheckpoint(string) ([]byte, error)
	CommitSource(string, []byte, []byte, []*LogEntry) error
	ResetSource(string) error
	Query(Filter, int, int) ([]*LogEntry, int, error)
	Scan(func(*LogEntry) error) error
	QueryWithTimeRange(Filter, *TimeRange, int, int) ([]*LogEntry, int, error)
	GetStats() (Stats, error)
	GetOldestNewest() (time.Time, time.Time, error)
	GetFields(time.Time, time.Time) ([]FieldInfo, error)
	DeleteAll() (int, error)
	DeleteByLevel(string) (int, error)
	DeleteOlderThan(time.Time) (int, error)
	CompactDatabaseFully() (CompactionResult, error)
	GetDBPath() string
	Close() error
	Sync() error
}

var _ Engine = (*SegmentStorage)(nil)
