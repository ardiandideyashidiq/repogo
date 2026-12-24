package ui

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

type winsize struct {
	Row    uint16
	Col    uint16
	Xpixel uint16
	Ypixel uint16
}

// Bar renders a sticky bottom progress bar using an ANSI DECSTBM scroll region
// so normal log output scrolls cleanly above it without flickering or garbling.
// When the output is not a TTY (e.g. redirected to a file), Bar becomes a
// transparent pass-through writer with zero ANSI escape codes.
type Bar struct {
	mu      sync.Mutex
	w       io.Writer
	file    *os.File
	enabled bool
	closed  bool

	rows int
	cols int

	total     int
	done      int
	active    int
	failed    int
	retries   int
	startedAt time.Time
	speedFn   func() float64

	winchCh chan os.Signal
	stopCh  chan struct{}
}

// NewBar constructs a sticky bottom progress bar attached to w.
func NewBar(w io.Writer, total int, enable bool) *Bar {
	b := &Bar{
		w:         w,
		total:     total,
		startedAt: time.Now(),
	}
	if !enable || w == nil {
		return b
	}
	f, ok := w.(*os.File)
	if !ok || !isTerminal(f) {
		return b
	}
	if strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return b
	}
	rows, cols := termSize(f)
	if rows < 5 || cols < 20 {
		return b
	}
	b.file = f
	b.rows = rows
	b.cols = cols
	b.enabled = true
	return b
}

// Enabled reports whether the ANSI bottom bar is active.
func (b *Bar) Enabled() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.enabled
}

// Start activates the ANSI scroll region and draws the initial bar.
func (b *Bar) Start() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.enabled {
		return
	}
	b.startedAt = time.Now()
	b.applyScrollRegionLocked()
	b.drawLocked()

	b.winchCh = make(chan os.Signal, 1)
	b.stopCh = make(chan struct{})
	signal.Notify(b.winchCh, syscall.SIGWINCH)
	go b.watchResize()
	go b.tickClock()
}

func (b *Bar) watchResize() {
	for range b.winchCh {
		b.mu.Lock()
		if b.closed || !b.enabled {
			b.mu.Unlock()
			return
		}
		rows, cols := termSize(b.file)
		if rows >= 5 && cols >= 20 {
			b.rows = rows
			b.cols = cols
			b.applyScrollRegionLocked()
			b.drawLocked()
		}
		b.mu.Unlock()
	}
}

func (b *Bar) tickClock() {
	t := time.NewTicker(1 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			b.mu.Lock()
			if b.closed || !b.enabled {
				b.mu.Unlock()
				return
			}
			b.drawLocked()
			b.mu.Unlock()
		case <-b.stopCh:
			return
		}
	}
}

func (b *Bar) applyScrollRegionLocked() {
	// Set scrolling region to rows 1..(rows-1), keeping row `rows` pinned.
	_, _ = fmt.Fprintf(b.w, "\x1b[1;%dr\x1b[%d;1H", b.rows-1, b.rows-1)
}

// Write safely writes log bytes inside the scroll region without disturbing
// the bottom progress bar.
func (b *Bar) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.w.Write(p)
}

// Update refreshes the progress counters and redraws the pinned bottom bar.
func (b *Bar) Update(done, active, failed, retries int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.done = done
	b.active = active
	b.failed = failed
	b.retries = retries
	if b.enabled && !b.closed {
		b.drawLocked()
	}
}

// SetSpeedProvider registers a callback returning live aggregate download
// speed in bytes/sec to display in the bottom progress bar.
func (b *Bar) SetSpeedProvider(fn func() float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.speedFn = fn
}

func (b *Bar) drawLocked() {
	var speedBps float64
	if b.speedFn != nil {
		speedBps = b.speedFn()
	}
	line := FormatBarWithSpeed(b.done, b.total, b.active, b.failed, b.retries, time.Since(b.startedAt), speedBps, b.cols)
	// Save cursor (\x1b7), jump to bottom row, clear line, print bar, restore cursor (\x1b8).
	_, _ = fmt.Fprintf(b.w, "\x1b7\x1b[%d;1H\x1b[2K%s\x1b8", b.rows, line)
}

// Close restores the full terminal scroll region and clears the bottom bar.
func (b *Bar) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	if b.stopCh != nil {
		close(b.stopCh)
		b.stopCh = nil
	}
	if b.winchCh != nil {
		signal.Stop(b.winchCh)
		close(b.winchCh)
		b.winchCh = nil
	}
	if !b.enabled {
		return
	}
	// Clear bottom row, reset scroll region, and move cursor to bottom.
	_, _ = fmt.Fprintf(b.w, "\x1b[%d;1H\x1b[2K\x1b[r\x1b[%d;1H", b.rows, b.rows)
}

// FormatBar renders a single-line progress bar with elapsed time, ETA, and
// retries fitting within maxCols.
func FormatBar(done, total, active, failed, retries int, elapsed time.Duration, maxCols int) string {
	return FormatBarWithSpeed(done, total, active, failed, retries, elapsed, 0, maxCols)
}

// FormatBarWithSpeed renders a single-line progress bar with optional live
// throughput (bytes/sec), elapsed time, ETA, and retries fitting within maxCols.
func FormatBarWithSpeed(done, total, active, failed, retries int, elapsed time.Duration, speedBps float64, maxCols int) string {
	pct := 0
	if total > 0 {
		pct = min(100, done*100/total)
	}
	etaStr := "--:--"
	if done > 0 && done < total && elapsed > 0 {
		rate := float64(done) / elapsed.Seconds()
		if rate > 0 {
			rem := time.Duration(float64(total-done)/rate) * time.Second
			etaStr = formatClock(rem)
		}
	} else if total > 0 && done >= total {
		etaStr = "00:00"
	}

	prefix := fmt.Sprintf("[%d/%d] ", done, total)
	speedPart := ""
	if speedBps > 0 {
		speedPart = " | " + formatSpeed(speedBps)
	}
	suffix := fmt.Sprintf(" %d%% | act:%d fail:%d ret:%d%s | %s ETA %s",
		pct, active, failed, retries, speedPart, formatClock(elapsed), etaStr)

	barWidth := 20
	if maxCols > 0 {
		avail := maxCols - len(prefix) - len(suffix) - 2
		if avail < 6 {
			return truncate(prefix+strings.TrimSpace(suffix), maxCols)
		}
		if avail < barWidth {
			barWidth = avail
		}
	}

	filled := 0
	if total > 0 {
		filled = min(barWidth, (done*barWidth)/total)
	}
	bar := strings.Repeat("█", filled) + strings.Repeat("░", barWidth-filled)
	return truncate(prefix+bar+suffix, maxCols)
}

func formatSpeed(bps float64) string {
	switch {
	case bps >= 1024*1024*1024:
		return fmt.Sprintf("%.2f GiB/s", bps/(1024*1024*1024))
	case bps >= 1024*1024:
		return fmt.Sprintf("%.2f MiB/s", bps/(1024*1024))
	case bps >= 1024:
		return fmt.Sprintf("%.1f KiB/s", bps/1024)
	default:
		return fmt.Sprintf("%.0f B/s", bps)
	}
}

func formatClock(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	sec := int64(d.Round(time.Second).Seconds())
	h := sec / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%02d:%02d", m, s)
}

func truncate(s string, maxCols int) string {
	if maxCols <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxCols {
		return s
	}
	return string(runes[:maxCols])
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

func termSize(f *os.File) (rows, cols int) {
	var ws winsize
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		f.Fd(),
		uintptr(syscall.TIOCGWINSZ),
		uintptr(unsafe.Pointer(&ws)),
	)
	if errno == 0 && ws.Row > 0 && ws.Col > 0 {
		return int(ws.Row), int(ws.Col)
	}
	return 24, 80
}
