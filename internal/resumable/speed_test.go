package resumable

import (
	"testing"
	"time"
)

func TestSpeedStatsActiveBps(t *testing.T) {
	var s SpeedStats
	// Project "a" reports 2.00 MiB cumulative, then 3.50 MiB (+1.50 MiB delta).
	s.ObserveProject("a", []byte("Receiving objects: 10% (1/10), 2.00 MiB | 10.00 MiB/s\r"))
	s.ObserveProject("a", []byte("Receiving objects: 30% (3/10), 3.50 MiB | 10.00 MiB/s\n"))
	// Project "b" reports 512 KiB cumulative.
	s.ObserveProject("b", []byte("Receiving objects: 20% (2/10), 512.0 KiB | 1.00 MiB/s\n"))

	// Total delta across both projects = 3.50 MiB + 0.50 MiB = 4.00 MiB.
	// Over the clamped >=1s window span, rate == 4.00 MiB/s (NOT 11.00 MiB/s from git's burst rate).
	want := 4.0 * 1024 * 1024
	if got := s.ActiveBps(3 * time.Second); got != want {
		t.Fatalf("ActiveBps = %v, want %v", got, want)
	}

	// Counter reset on a new fetch phase adds the new value cleanly.
	s.ClearProject("a")
	s.ObserveProject("a", []byte("Receiving objects: 100% (1/1), 1.00 MiB | 5.00 MiB/s, done.\n"))
	want = 5.0 * 1024 * 1024
	if got := s.ActiveBps(3 * time.Second); got != want {
		t.Fatalf("ActiveBps after reset = %v, want %v", got, want)
	}
}
