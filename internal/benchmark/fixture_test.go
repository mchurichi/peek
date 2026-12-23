// Package benchmark holds bounded component fixtures for Go tests only.
package benchmark

import (
	"crypto/sha256"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
)

const (
	records    = 100
	exactQuery = `request_id:"req-1"`
	errorQuery = "level:ERROR"
)

type profile struct {
	Name        string
	Seed        uint64
	Services    int
	HighEntropy bool
}

var standard = profile{"standard", 42, 10, false}
var mixed = profile{"mixed", 42, 10, false}

type manifest struct {
	Version                   int
	Profile                   profile
	Origin                    time.Time
	Records, Bytes            int
	SHA256                    string
	LineBytes                 map[int]int
	Formats, Levels, Services map[string]int
	// Sequence lists also give exact counts, including empty result sets.
	Results map[string][]string
}

type fixture struct {
	input    string
	manifest manifest
}

// generate derives expectations from the event model before parsing any bytes.
// All variable text is generated from a restricted ASCII alphabet.
func generate(p profile) fixture {
	m := manifest{
		Version: 1, Profile: p, Origin: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC),
		LineBytes: map[int]int{}, Formats: map[string]int{}, Levels: map[string]int{}, Services: map[string]int{},
		Results: map[string][]string{exactQuery: {}, errorQuery: {}, "service:missing": {}},
	}
	rng := rand.New(rand.NewPCG(p.Seed, 1))
	var out strings.Builder
	services := rng.Perm(p.Services)
	structured := 0
	for i := range records {
		seq := fmt.Sprintf("p0-%d", i)
		service := fmt.Sprintf("svc%d", services[structured%p.Services])
		level := "INFO"
		switch {
		case i < 2:
			level = "ERROR"
		case i < 10:
			level = "WARN"
		case i < 30:
			level = "DEBUG"
		}
		stamp := m.Origin.Add(time.Duration(i/2) * time.Second).Format(time.RFC3339)
		format, size := "json", 512
		if p.Name == "mixed" {
			switch i % 10 {
			case 6, 7, 8:
				format, size = "logfmt", 256
			case 9:
				format, size = "text", 128
			}
		}
		if format != "text" {
			m.Levels[level]++
			m.Services[service]++
			structured++
			if level == "ERROR" {
				m.Results[errorQuery] = append(m.Results[errorQuery], seq)
			}
			if i == 1 {
				m.Results[exactQuery] = append(m.Results[exactQuery], seq)
			}
		}
		var prefix, suffix string
		switch format {
		case "json":
			prefix = fmt.Sprintf(`{"time":"%s","level":"%s","service":"%s","request_id":"req-%d","msg":"%s `, stamp, level, service, i, seq)
			suffix = `"}`
		case "logfmt":
			prefix = fmt.Sprintf(`time=%s level=%s service=%s request_id=req-%d msg="%s `, stamp, level, service, i, seq)
			suffix = `"`
		case "text":
			prefix = seq + " "
		}
		start := out.Len()
		out.WriteString(prefix)
		for range size - len(prefix) - len(suffix) - 1 {
			if p.HighEntropy {
				out.WriteByte('a' + byte(rng.IntN(26)))
			} else {
				out.WriteByte('x')
			}
		}
		out.WriteString(suffix)
		out.WriteByte('\n')
		m.Records++
		m.Formats[format]++
		m.LineBytes[out.Len()-start]++
	}
	m.Bytes = out.Len()
	m.SHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(out.String())))
	return fixture{out.String(), m}
}
