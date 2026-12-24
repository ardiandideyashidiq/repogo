package ui

import (
	"bytes"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBarDisabledForNonTTY(t *testing.T) {
	var buf bytes.Buffer
	b := NewBar(&buf, 10, true)
	if b.Enabled() {
		t.Fatalf("expected Bar to be disabled for non-TTY bytes.Buffer")
	}
	b.Start()
	_, _ = b.Write([]byte("plain log line\n"))
	b.Update(5, 2, 0, 1)
	b.Close()

	if strings.Contains(buf.String(), "\x1b[") {
		t.Fatalf("expected zero ANSI escapes for non-TTY, got %q", buf.String())
	}
	if buf.String() != "plain log line\n" {
		t.Fatalf("unexpected output: %q", buf.String())
	}
}

func TestFormatBar(t *testing.T) {
	line := FormatBar(50, 100, 4, 1, 3, 50*time.Second, 100)
	if !strings.Contains(line, "[50/100]") || !strings.Contains(line, "50%") {
		t.Fatalf("unexpected bar format: %q", line)
	}
	if !strings.Contains(line, "act:4") || !strings.Contains(line, "fail:1") || !strings.Contains(line, "ret:3") {
		t.Fatalf("missing counters in bar: %q", line)
	}
	if !strings.Contains(line, "00:50 ETA ~00:50") {
		t.Fatalf("missing elapsed/ETA in bar: %q", line)
	}

	narrow := FormatBar(1, 2, 1, 0, 0, time.Second, 30)
	if len([]rune(narrow)) > 30 {
		t.Fatalf("expected bar truncated to 30 cols, got %d: %q", len([]rune(narrow)), narrow)
	}

	withSpeed := FormatBarWithSpeed(50, 100, 4, 0, 0, 50*time.Second, 14.25*1024*1024, 120)
	if !strings.Contains(withSpeed, "14.25 MiB/s") {
		t.Fatalf("expected speed in bar, got %q", withSpeed)
	}
	if !strings.Contains(withSpeed, "00:50 ETA ~00:50") {
		t.Fatalf("missing elapsed/ETA with speed: %q", withSpeed)
	}
	if got := formatSpeed(512); got != "512 B/s" {
		t.Fatalf("formatSpeed(512) = %q", got)
	}
	if got := formatSpeed(2048); got != "2.0 KiB/s" {
		t.Fatalf("formatSpeed(2048) = %q", got)
	}
	if got := formatSpeed(2 * 1024 * 1024 * 1024); got != "2.00 GiB/s" {
		t.Fatalf("formatSpeed(2GiB) = %q", got)
	}
}

func TestBarETAExcludesSkipped(t *testing.T) {
	b := NewBar(nil, 100, false)
	b.startedAt = time.Now().Add(-10 * time.Second)
	for range 50 {
		b.RecordDone(true)
	}
	b.done = 50
	if got := b.etaLocked(time.Now()); got != -1 {
		t.Fatalf("expected unknown ETA when only fast-skipped repos finished, got %v", got)
	}

	// Simulate 4 real completions over the last 40s -> 0.1 repo/s -> 46 remaining => ~460s.
	now := time.Now()
	b.recentDone = []time.Time{
		now.Add(-40 * time.Second),
		now.Add(-30 * time.Second),
		now.Add(-20 * time.Second),
		now.Add(-10 * time.Second),
	}
	b.done = 54
	eta := b.etaLocked(now)
	if eta < 400*time.Second || eta > 500*time.Second {
		t.Fatalf("expected ETA around ~460s from recent window, got %v", eta)
	}
}

func TestBarConcurrentWritesSafe(t *testing.T) {
	var buf bytes.Buffer
	b := NewBar(&buf, 20, true)
	b.Start()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, _ = b.Write([]byte("line\n"))
			b.Update(n+1, 2, 0, 0)
		}(i)
	}
	wg.Wait()
	b.Close()
}
