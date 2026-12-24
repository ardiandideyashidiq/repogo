package resumable

import (
	"testing"
	"time"
)

func TestSpeedStatsActiveBps(t *testing.T) {
	var s SpeedStats
	s.ObserveProject("a", []byte("Receiving objects: 10% (1/10), 1.50 MiB | 2.00 MiB/s\n"))
	s.ObserveProject("b", []byte("Receiving objects: 20% (2/10), 512 KiB | 512.0 KiB/s\n"))

	want := 2*1024*1024 + 512*1024.0
	if got := s.ActiveBps(5 * time.Second); got != want {
		t.Fatalf("ActiveBps = %v, want %v", got, want)
	}

	// Updating project "a" replaces its previous sample rather than adding.
	s.ObserveProject("a", []byte("Receiving objects: 30% (3/10), 3.00 MiB | 3.00 MiB/s\n"))
	want = 3*1024*1024 + 512*1024.0
	if got := s.ActiveBps(5 * time.Second); got != want {
		t.Fatalf("ActiveBps after update = %v, want %v", got, want)
	}

	// Clearing "a" leaves only "b".
	s.ClearProject("a")
	if got := s.ActiveBps(5 * time.Second); got != 512*1024.0 {
		t.Fatalf("ActiveBps after clear = %v, want %v", got, 512*1024.0)
	}
}
