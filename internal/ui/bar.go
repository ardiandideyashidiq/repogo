package ui

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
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

	total  int
	done   int
	active int
	failed int
	drops  int

	winchCh chan os.Signal
}

// NewBar constructs a sticky bottom progress bar attached to w.
func NewBar(w io.Writer, total int, enable bool) *Bar {
	b := &Bar{
		w:     w,
		total: total,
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
	b.applyScrollRegionLocked()
	b.drawLocked()

	b.winchCh = make(chan os.Signal, 1)
	signal.Notify(b.winchCh, syscall.SIGWINCH)
	go b.watchResize()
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
func (b *Bar) Update(done, active, failed, drops int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.done = done
	b.active = active
	b.failed = failed
	b.drops = drops
	if b.enabled && !b.closed {
		b.drawLocked()
	}
}

func (b *Bar) drawLocked() {
	line := FormatBar(b.done, b.total, b.active, b.failed, b.drops, b.cols)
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

// FormatBar renders a single-line ASCII/Unicode progress bar fitting within maxCols.
func FormatBar(done, total, active, failed, drops, maxCols int) string {
	pct := 0
	if total > 0 {
		pct = min(100, done*100/total)
	}
	suffix := fmt.Sprintf(" %d%% | active: %d | fail: %d | drops: %d", pct, active, failed, drops)
	prefix := fmt.Sprintf("[%d/%d] ", done, total)

	barWidth := 24
	if maxCols > 0 {
		avail := maxCols - len(prefix) - len(suffix) - 2
		if avail < 6 {
			return truncate(fmt.Sprintf("%s%s", prefix, strings.TrimSpace(suffix)), maxCols)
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
