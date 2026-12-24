package resumable

import (
	"regexp"
	"strconv"
	"sync"
	"time"
)

var (
	speedRe = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*(B|KiB|MiB|GiB)/s`)
	bytesRe = regexp.MustCompile(`Receiving objects:[^|\r\n]*?(\d+(?:\.\d+)?)\s*(bytes|B|KiB|MiB|GiB)\s*\|`)
)

type byteEvent struct {
	at    time.Time
	bytes float64
}

// SpeedStats aggregates observed git download throughput samples (bytes/sec)
// for summary stats and tracks cumulative byte deltas over a sliding window
// for accurate live throughput reporting across concurrent workers.
type SpeedStats struct {
	mu           sync.Mutex
	MinBps       float64
	MaxBps       float64
	SumBps       float64
	Samples      int
	projectBytes map[string]float64
	events       []byteEvent
}

// Observe parses any "<value> (B|KiB|MiB|GiB)/s" tokens from git progress output.
func (s *SpeedStats) Observe(chunk []byte) {
	s.ObserveProject("", chunk)
}

func unitMultiplier(unit string) float64 {
	switch unit {
	case "bytes", "B":
		return 1
	case "KiB":
		return 1024
	case "MiB":
		return 1024 * 1024
	case "GiB":
		return 1024 * 1024 * 1024
	default:
		return 0
	}
}

// ObserveProject parses throughput samples for summary telemetry and tracks
// cumulative "Receiving objects: ... <N> <unit> |" byte deltas per project.
func (s *SpeedStats) ObserveProject(project string, chunk []byte) {
	speedMatches := speedRe.FindAllSubmatch(chunk, -1)
	byteMatches := bytesRe.FindAllSubmatch(chunk, -1)
	if len(speedMatches) == 0 && len(byteMatches) == 0 {
		return
	}
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, m := range speedMatches {
		val, err := strconv.ParseFloat(string(m[1]), 64)
		if err != nil || val <= 0 {
			continue
		}
		mult := unitMultiplier(string(m[2]))
		if mult == 0 {
			continue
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

	if project != "" && len(byteMatches) > 0 {
		if s.projectBytes == nil {
			s.projectBytes = make(map[string]float64)
		}
		for _, m := range byteMatches {
			val, err := strconv.ParseFloat(string(m[1]), 64)
			if err != nil || val < 0 {
				continue
			}
			mult := unitMultiplier(string(m[2]))
			if mult == 0 {
				continue
			}
			cur := val * mult
			prev, seen := s.projectBytes[project]
			var delta float64
			if !seen || cur < prev {
				// First sample or counter reset for a new fetch phase/retry.
				delta = cur
			} else {
				delta = cur - prev
			}
			s.projectBytes[project] = cur
			if delta > 0 {
				s.events = append(s.events, byteEvent{at: now, bytes: delta})
			}
		}
	}
}

// ClearProject drops the cumulative byte baseline for a finished project.
// Existing byte events remain in the sliding window until they expire so the
// live rate decays smoothly instead of snapping to zero.
func (s *SpeedStats) ClearProject(project string) {
	if project == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.projectBytes, project)
}

// ActiveBps returns the aggregate download rate (bytes/sec) computed from
// cumulative byte deltas observed within the trailing window.
func (s *SpeedStats) ActiveBps(window time.Duration) float64 {
	if window <= 0 {
		window = 3 * time.Second
	}
	now := time.Now()
	cutoff := now.Add(-window)

	s.mu.Lock()
	defer s.mu.Unlock()

	keep := 0
	for keep < len(s.events) && s.events[keep].at.Before(cutoff) {
		keep++
	}
	if keep > 0 {
		copy(s.events, s.events[keep:])
		s.events = s.events[:len(s.events)-keep]
	}
	if len(s.events) == 0 {
		return 0
	}
	var total float64
	for _, ev := range s.events {
		total += ev.bytes
	}
	// Smooth over the sliding window, clamped at >= 1s to avoid initial spikes.
	span := now.Sub(s.events[0].at).Seconds()
	if span < 1.0 {
		span = 1.0
	}
	if span > window.Seconds() {
		span = window.Seconds()
	}
	return total / span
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
