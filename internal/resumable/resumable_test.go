package resumable

import (
	"bytes"
	"context"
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
		{"fatal: could not read Username", 128, KindFatal},
		{"Permission denied (publickey).", 128, KindFatal},
		{"killed", -9, KindFatal},
		{"warning: filtering not recognized by server", 128, KindNoFilter},
		{"error: filter is not supported", 128, KindNoFilter},
		{"fatal: early EOF\nfatal: index-pack failed", 128, KindTransient},
		{"HTTP 429 Too Many Requests", 128, KindTransient},
	}
	for _, tc := range cases {
		if got := Classify(tc.out, tc.code); got != tc.want {
			t.Errorf("Classify(%q, %d) = %v, want %v", tc.out, tc.code, got, tc.want)
		}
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
	}
	if err := st.Save(path); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	loaded := LoadState(path, "origin", 0, true)
	if loaded.Phase != PhaseHistory || loaded.CurrentDepth != 64 || loaded.DropsSurvived != 2 {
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

func TestFetchRetriesAndFallsBackWithoutFilter(t *testing.T) {
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	objDir := filepath.Join(dir, "obj")
	_ = os.MkdirAll(gitDir, 0o755)
	_ = os.MkdirAll(filepath.Join(objDir, "objects"), 0o755)

	var calls [][]string
	runner := func(ctx context.Context, args []string, opts gitexec.Options) (gitexec.Result, error) {
		calls = append(calls, append([]string(nil), args...))
		// First call: remote rejects --filter=blob:none.
		if len(calls) == 1 {
			return gitexec.Result{ExitCode: 128, Output: "error: filter is not supported"}, nil
		}
		// Second call: simulate transient early EOF.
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
	if !strings.Contains(logBuf.String(), "falling back") {
		t.Fatalf("expected fallback log message, got %s", logBuf.String())
	}
}
