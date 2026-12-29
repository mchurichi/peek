package storage

import "time"

// Engine is the storage surface used by the CLI, HTTP server and ingestion.
// A build selects the implementation; the normal build uses Badger.
type Engine interface {
	Store(*LogEntry) error
	SourceCheckpoint(string) ([]byte, error)
	CommitSource(string, []byte, []byte, []*LogEntry) error
	ResetSource(string) error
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

var _ Engine = (*BadgerStorage)(nil)
var _ Engine = (*SegmentStorage)(nil)
