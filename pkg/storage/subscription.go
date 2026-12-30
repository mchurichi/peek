package storage

import (
	"sync"
	"time"
)

// Subscribe polls newly timestamped records. Delivery is best effort and
// stops when either the caller cancels or the storage closes. HTTP/WebSocket
// clients instead receive direct post-commit live updates.
func (s *SegmentStorage) Subscribe(filter Filter) (<-chan *LogEntry, func()) {
	out := make(chan *LogEntry, 100)
	done := make(chan struct{})
	var once sync.Once
	lastCheck := time.Now()
	go func() {
		defer close(out)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-s.stop:
				return
			case <-ticker.C:
				now := time.Now()
				rows, _, err := s.QueryWithTimeRange(filter, &TimeRange{Start: lastCheck.Add(time.Nanosecond), End: now}, cap(out), 0)
				if err != nil {
					if now.After(lastCheck) {
						lastCheck = now
					}
					continue
				}
				lastCheck = now
				for _, row := range rows {
					select {
					case <-done:
						return
					case <-s.stop:
						return
					case out <- row:
					default: // A slow subscriber does not block storage.
					}
				}
			}
		}
	}()
	return out, func() { once.Do(func() { close(done) }) }
}
