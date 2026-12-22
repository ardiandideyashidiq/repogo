package resumable

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ardiandideyashidiq/repogo/internal/gitexec"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		out  string
		code int
		want ErrorKind
	}{
		{"fatal: repository not found", 128, KindFatal},
		{"fatal: repository 'https://github.com/a/b' not found", 128, KindFatal},
		{"fatal: could not read Username", 128, KindFatal},
		{"Permission denied (publickey).", 128, KindFatal},
		{"killed", -9, KindFatal},
		{"warning: filtering not recognized by server", 128, KindNoFilter},
		{"error: filter is not supported", 128, KindNoFilter},
		{"fatal: early EOF\nfatal: index-pack failed", 128, KindTransient},
		{"HTTP 429 Too Many Requests", 128, KindTransient},
		// Previously misclassified as fatal:
		{"fatal: unable to access 'https://github.com/a/b/': Could not resolve host: github.com", 128, KindTransient},
		{"fatal: repository 'https://github.com/a/not-found-demo/' unable to access: Recv failure", 128, KindTransient},
		{"error: RPC failed; HTTP 502 curl 22 The requested URL returned error: 502", 128, KindTransient},
	}
	for _, tc := range cases {
		if got := Classify(tc.out, tc.code); got != tc.want {
			t.Errorf("Classify(%q, %d) = %v, want %v", tc.out, tc.code, got, tc.want)
		}
	}

	if !IsConnectError("TLS connect error: error:0A000126:SSL routines::unexpected eof while reading") {
		t.Errorf("expected TLS connect error to be detected as connect error")
	}
	if IsConnectError("fatal: early EOF\nfatal: index-pack failed") {
		t.Errorf("expected mid-transfer early EOF NOT to be treated as connect error")
	}
}

func TestStateSaveLoadClear(t *testing.T) {
	path := filepath.Join(t.TempDir(), StateFilename)
	st := &State{
		Remote:        "origin",
		Phase:         PhaseHistory,
		UseFilter:     true,
		CurrentDepth:  64,
		HistoryStep:   32,
		BlobBatch:     64,
		DropsSurvived: 2,
		TargetOID:     strings.Repeat("a", 40),
	}
	if err := st.Save(path); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	loaded := LoadState(path, "origin", 0, true)
	if loaded.Phase != PhaseHistory || loaded.CurrentDepth != 64 || loaded.DropsSurvived != 2 || loaded.TargetOID != st.TargetOID {
		t.Fatalf("unexpected loaded state: %+v", loaded)
	}
	other := LoadState(path, "upstream", 1, true)
	if other.Phase != PhaseInit || other.CurrentDepth != 0 {
		t.Fatalf("expected fresh state for different remote, got %+v", other)
	}
	ClearState(path)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected state file removed")
	}
}

func TestListMissingBlobsStreamsPast64KBAndFailsOnError(t *testing.T) {
	const total = 2500 // 2500 * 42 bytes = ~105 KB (> 64 KB tailBuffer)
	streamOK := func(ctx context.Context, args []string, opts gitexec.Options, onLine func(string)) (gitexec.Result, error) {
		for i := range total {
			onLine(fmt.Sprintf("?%040x", i))
		}
		return gitexec.Result{ExitCode: 0}, nil
	}

	got, err := listMissingBlobs(context.Background(), streamOK, nil, []string{"HEAD"}, 5*time.Second)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != total {
		t.Fatalf("expected %d streamed OIDs, got %d (truncated!)", total, len(got))
	}

	streamFail := func(ctx context.Context, args []string, opts gitexec.Options, onLine func(string)) (gitexec.Result, error) {
		return gitexec.Result{ExitCode: 128, Output: "fatal: bad object"}, nil
	}
	if _, err := listMissingBlobs(context.Background(), streamFail, nil, []string{"HEAD"}, 5*time.Second); err == nil {
		t.Fatalf("expected error on non-zero rev-list exit, got nil")
	}
}

func TestFetchRetriesFallsBackAndPreservesTargetOID(t *testing.T) {
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	objDir := filepath.Join(dir, "obj")
	_ = os.MkdirAll(gitDir, 0o755)
	_ = os.MkdirAll(filepath.Join(objDir, "objects"), 0o755)

	wantOID := strings.Repeat("b", 40)
	var calls [][]string
	runner := func(ctx context.Context, args []string, opts gitexec.Options) (gitexec.Result, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) >= 2 && args[0] == "rev-parse" {
			return gitexec.Result{ExitCode: 0, Output: wantOID}, nil
		}
		if len(calls) == 1 {
			return gitexec.Result{ExitCode: 128, Output: "error: filter is not supported"}, nil
		}
		if len(calls) == 2 {
			return gitexec.Result{ExitCode: 128, Output: "fatal: early EOF"}, nil
		}
		return gitexec.Result{ExitCode: 0}, nil
	}

	var logBuf bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st, err := Fetch(ctx, Config{
		ProjectName:  "test/repo",
		GitDir:       gitDir,
		ObjDir:       objDir,
		RemoteName:   "origin",
		RefSpecs:     []string{"+refs/heads/main:refs/remotes/origin/main"},
		Depth:        1,
		UseFilter:    true,
		StallTimeout: 5 * time.Second,
		LogWriter:    &logBuf,
		Runner:       runner,
	})
	if err != nil {
		t.Fatalf("Fetch failed: %v\nlog:\n%s", err, logBuf.String())
	}
	if st.DropsSurvived != 1 {
		t.Fatalf("expected 1 drop survived, got %d", st.DropsSurvived)
	}
	if st.UseFilter {
		t.Fatalf("expected UseFilter fallback to false")
	}
	if st.TargetOID != wantOID {
		t.Fatalf("TargetOID = %q, want %q", st.TargetOID, wantOID)
	}
	if !strings.Contains(logBuf.String(), "falling back") {
		t.Fatalf("expected fallback log message, got %s", logBuf.String())
	}
	// State file must live in gitDir, never in shared objDir.
	if _, err := os.Stat(filepath.Join(objDir, StateFilename)); !os.IsNotExist(err) {
		t.Fatalf("state file must not be written to shared objDir")
	}
}

func TestSpeedStatsObserve(t *testing.T) {
	var ss SpeedStats
	ss.Observe([]byte("Receiving objects: 50% (100/200), 1.50 MiB | 512.00 KiB/s\n"))
	ss.Observe([]byte("Receiving objects: 100% (200/200), 3.00 MiB | 2.00 MiB/s, done.\n"))

	snap := ss.Snapshot()
	if snap.Samples != 2 {
		t.Fatalf("expected 2 speed samples, got %d", snap.Samples)
	}
	if snap.MinBps != 512*1024 {
		t.Fatalf("unexpected MinBps: %v", snap.MinBps)
	}
	if snap.MaxBps != 2*1024*1024 {
		t.Fatalf("unexpected MaxBps: %v", snap.MaxBps)
	}
}
