package resumable

import (
	"regexp"
	"strconv"
	"sync"
)

var speedRe = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*(B|KiB|MiB|GiB)/s`)

// SpeedStats aggregates observed git download throughput samples (bytes/sec).
type SpeedStats struct {
	mu      sync.Mutex
	MinBps  float64
	MaxBps  float64
	SumBps  float64
	Samples int
}

// Observe parses any "<value> (B|KiB|MiB|GiB)/s" tokens from git progress output.
func (s *SpeedStats) Observe(chunk []byte) {
	matches := speedRe.FindAllSubmatch(chunk, -1)
	if len(matches) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range matches {
		val, err := strconv.ParseFloat(string(m[1]), 64)
		if err != nil || val <= 0 {
			continue
		}
		var mult float64
		switch string(m[2]) {
		case "B":
			mult = 1
		case "KiB":
			mult = 1024
		case "MiB":
			mult = 1024 * 1024
		case "GiB":
			mult = 1024 * 1024 * 1024
		}
		bps := val * mult
		if s.Samples == 0 || bps < s.MinBps {
			s.MinBps = bps
		}
		if bps > s.MaxBps {
			s.MaxBps = bps
		}
		s.SumBps += bps
		s.Samples++
	}
}

// SpeedSnapshot is a lock-free copy of aggregated throughput statistics.
type SpeedSnapshot struct {
	MinBps  float64
	MaxBps  float64
	SumBps  float64
	Samples int
}

// Snapshot returns a copy without holding the mutex.
func (s *SpeedStats) Snapshot() SpeedSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return SpeedSnapshot{
		MinBps:  s.MinBps,
		MaxBps:  s.MaxBps,
		SumBps:  s.SumBps,
		Samples: s.Samples,
	}
}
