package storage

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ErrStaleCheckpoint is returned when a source snapshot no longer matches.
var ErrStaleCheckpoint = errors.New("source checkpoint has changed")

// CompactionResult describes a compaction run.
type CompactionResult struct {
	Passes         int
	BeforeBytes    int64
	AfterBytes     int64
	ReclaimedBytes int64
}

// Config holds storage configuration
type Config struct {
	DBPath        string
	RetentionSize int64 // in bytes (e.g., 1GB = 1073741824)
	RetentionDays int
}

// Stats represents storage statistics
type Stats struct {
	TotalLogs int            `json:"total_logs"`
	DBSizeMB  float64        `json:"db_size_mb"`
	Levels    map[string]int `json:"levels"`
}

// Filter represents a query filter
type Filter interface {
	Match(entry *LogEntry) bool
}

// expandPath expands ~ to home directory
func expandPath(path string) string {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

// AllFilter matches all entries
type AllFilter struct{}

func (f AllFilter) Match(entry *LogEntry) bool {
	return true
}

// LevelFilter matches entries by level
type LevelFilter struct {
	Level string
}

func (f LevelFilter) Match(entry *LogEntry) bool {
	return entry.Level == f.Level
}

// topN returns up to n keys from counts, ordered by descending count.
func topN(counts map[string]int, n int) []string {
	type kv struct {
		key   string
		count int
	}
	items := make([]kv, 0, len(counts))
	for k, c := range counts {
		items = append(items, kv{k, c})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].count > items[j].count })
	result := make([]string, 0, n)
	for i, item := range items {
		if i >= n {
			break
		}
		result = append(result, item.key)
	}
	return result
}

// ValidateTimestamp rejects a timestamp that would wrap the store's signed
// 64-bit nanosecond key. Ingestion calls this before committing file progress.
func ValidateTimestamp(t time.Time) error {
	if !time.Unix(0, t.UnixNano()).Equal(t) {
		return errors.New("log timestamp is outside signed 64-bit nanoseconds")
	}
	return nil
}
