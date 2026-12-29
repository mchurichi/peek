package parser

import (
	"fmt"
	"strings"
	"time"

	"github.com/mchurichi/peek/pkg/storage"
)

// Detector auto-detects and parses log formats
type Detector struct {
	parsers []Parser
}

// NewDetector creates a new format detector
func NewDetector() *Detector {
	return &Detector{
		parsers: []Parser{
			NewLogfmtParser(), // Try logfmt first (key=value)
			NewJSONParser(),   // Then generic JSON
		},
	}
}

// Parse attempts to parse a line with auto-detection
func (d *Detector) Parse(line string) (*storage.LogEntry, error) {
	// Try each parser
	for _, parser := range d.parsers {
		// JSON Parse already validates the same object (or null) that CanParse
		// probes. Reuse its result instead of decoding every JSON line twice.
		if jsonParser, ok := parser.(*JSONParser); ok {
			// A Go map accepts a JSON object or null, never a scalar or
			// array. Reject impossible starts without allocating decoder
			// errors; keep exact JSON whitespace and logfmt precedence.
			trimmed := strings.TrimLeft(line, " \t\r\n")
			if !strings.HasPrefix(trimmed, "{") && (!strings.HasPrefix(trimmed, "null") || strings.TrimRight(trimmed, " \t\r\n") != "null") {
				continue
			}
			if entry, err := jsonParser.Parse(line); err == nil {
				return entry, nil
			}
			continue
		}
		if parser.CanParse(line) {
			return parser.Parse(line)
		}
	}

	// If no parser worked, create a raw entry
	return &storage.LogEntry{
		ID:        generateID(),
		Timestamp: timeNow(),
		Message:   line,
		Fields:    make(map[string]interface{}),
		Raw:       line,
	}, nil
}

// ParseWithFormat parses a line with a specific format
func (d *Detector) ParseWithFormat(line, format string) (*storage.LogEntry, error) {
	var parser Parser

	switch format {
	case "json":
		entry, err := NewJSONParser().Parse(line)
		if err != nil {
			return nil, fmt.Errorf("line does not match format %s", format)
		}
		return entry, nil
	case "logfmt":
		parser = NewLogfmtParser()
	case "auto":
		return d.Parse(line)
	default:
		return nil, fmt.Errorf("unknown format: %s", format)
	}

	if !parser.CanParse(line) {
		return nil, fmt.Errorf("line does not match format %s", format)
	}

	return parser.Parse(line)
}

// timeNow is a helper for testing
var timeNow = func() time.Time {
	return time.Now()
}
