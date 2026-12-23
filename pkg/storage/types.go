package storage

import (
	"encoding/json"
	"strings"
	"time"
)

// LogEntry represents a structured log entry
type LogEntry struct {
	Source    *FileSource            `json:"source,omitempty"`
	ID        string                 `json:"id"`
	Timestamp time.Time              `json:"timestamp"`
	Level     string                 `json:"level"`
	Message   string                 `json:"message"`
	Fields    map[string]interface{} `json:"fields"`
	Raw       string                 `json:"raw"`
}

// FieldInfo describes a field name observed in stored logs and its most common values.
type FieldInfo struct {
	Name      string   `json:"name"`
	Type      string   `json:"type"`
	TopValues []string `json:"top_values"`
}

// TimeRange holds optional time bounds for storage-level key seeking.
// Zero-value fields indicate no bound.
type TimeRange struct {
	Start time.Time
	End   time.Time
}

// ToJSON serializes the LogEntry to JSON
func (l *LogEntry) ToJSON() ([]byte, error) {
	return json.Marshal(l)
}

// FromJSON deserializes JSON to LogEntry
func FromJSON(data []byte) (*LogEntry, error) {
	var entry LogEntry
	err := json.Unmarshal(data, &entry)
	return &entry, err
}

// FileSource is distinct from application fields. End includes the delimiter.
type FileSource struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	Generation string `json:"generation"`
	Offset     int64  `json:"offset"`
	End        int64  `json:"end"`
}

func (l *LogEntry) QueryField(key string) (any, bool) {
	if strings.HasPrefix(key, "@fields.") {
		v, ok := l.Fields[strings.TrimPrefix(key, "@fields.")]
		return v, ok
	}
	if l.Source != nil {
		switch key {
		case "@source.name":
			return l.Source.Name, true
		case "@source.path":
			return l.Source.Path, true
		case "@source.generation":
			return l.Source.Generation, true
		case "@source.offset":
			return l.Source.Offset, true
		case "@source.end":
			return l.Source.End, true
		}
	}
	v, ok := l.Fields[key]
	return v, ok
}

func (l *LogEntry) QueryFields() map[string]any {
	out := make(map[string]any, len(l.Fields)+5)
	for k, v := range l.Fields {
		if strings.HasPrefix(k, "@fields.") || strings.HasPrefix(k, "@source.") {
			k = "@fields." + k
		}
		out[k] = v
	}
	if l.Source != nil {
		for _, k := range []string{"@source.name", "@source.path", "@source.generation", "@source.offset", "@source.end"} {
			out[k], _ = l.QueryField(k)
		}
	}
	return out
}
