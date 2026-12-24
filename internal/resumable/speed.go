package resumable

import (
	"regexp"
	"strconv"
	"sync"
	"time"
)

var speedRe = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*(B|KiB|MiB|GiB)/s`)

type activeSpeed struct {
	bps       float64
	updatedAt time.Time
}

// SpeedStats aggregates observed git download throughput samples (bytes/sec).
type SpeedStats struct {
	mu      sync.Mutex
	MinBps  float64
	MaxBps  float64
	SumBps  float64
	Samples int
	active  map[string]activeSpeed
}

// Observe parses any "<value> (B|KiB|MiB|GiB)/s" tokens from git progress output.
func (s *SpeedStats) Observe(chunk []byte) {
	s.ObserveProject("", chunk)
}

// ObserveProject parses throughput samples and records the latest speed for
// project so callers can sum live concurrent download throughput.
func (s *SpeedStats) ObserveProject(project string, chunk []byte) {
	matches := speedRe.FindAllSubmatch(chunk, -1)
	if len(matches) == 0 {
		return
	}
	now := time.Now()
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
		if project != "" {
			if s.active == nil {
				s.active = make(map[string]activeSpeed)
			}
			s.active[project] = activeSpeed{bps: bps, updatedAt: now}
		}
	}
}

// ClearProject removes a project's live speed entry once its fetch finishes.
func (s *SpeedStats) ClearProject(project string) {
	if project == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, project)
}

// ActiveBps returns the summed latest throughput (bytes/sec) across all
// projects whose most recent sample is no older than maxAge.
func (s *SpeedStats) ActiveBps(maxAge time.Duration) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.active) == 0 {
		return 0
	}
	now := time.Now()
	var total float64
	for proj, sample := range s.active {
		if maxAge > 0 && now.Sub(sample.updatedAt) > maxAge {
			delete(s.active, proj)
			continue
		}
		total += sample.bps
	}
	return total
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
