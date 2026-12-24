package gitexec

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestRunWithWatchdogSuccess(t *testing.T) {
	res, err := RunWithWatchdog(context.Background(), []string{"--version"}, Options{
		StallTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Stalled {
		t.Fatalf("expected Stalled=false")
	}
	if !strings.Contains(res.Output, "git version") {
		t.Fatalf("unexpected output: %q", res.Output)
	}
}

func TestRunWithWatchdogTerminatesStall(t *testing.T) {
	// Use a git shell alias that sleeps silently to trigger the stall watchdog.
	res, _ := RunWithWatchdog(
		context.Background(),
		[]string{"-c", "alias.hang=!sleep 10", "hang"},
		Options{StallTimeout: 350 * time.Millisecond},
	)
	if !res.Stalled {
		t.Fatalf("expected Stalled=true, got %+v", res)
	}
	if res.ExitCode == 0 {
		t.Fatalf("expected non-zero exit code on stall")
	}
}

func TestRunWithWatchdogDisabledWhenZero(t *testing.T) {
	res, err := RunWithWatchdog(
		context.Background(),
		[]string{"-c", "alias.wait=!sleep 0.2", "wait"},
		Options{StallTimeout: 0},
	)
	if err != nil {
		t.Fatalf("unexpected error with StallTimeout=0: %v", err)
	}
	if res.Stalled || res.ExitCode != 0 {
		t.Fatalf("expected clean exit with watchdog disabled, got %+v", res)
	}
}

func TestRunWithWatchdogHonorsParentCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	res, _ := RunWithWatchdog(
		ctx,
		[]string{"-c", "alias.hang=!sleep 10", "hang"},
		Options{StallTimeout: 10 * time.Second},
	)
	elapsed := time.Since(start)
	if elapsed > 4*time.Second {
		t.Fatalf("expected prompt cancellation, took %s", elapsed)
	}
	if res.ExitCode == 0 {
		t.Fatalf("expected non-zero exit code on cancel")
	}
}
