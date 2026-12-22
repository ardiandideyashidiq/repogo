package syncer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ardiandideyashidiq/repogo/internal/manifest"
)

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestSyncEndToEndLocalRepoAndAlternates(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	bareDir := filepath.Join(tmp, "origin.git")
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(wsDir, 0o755)

	runGit(t, srcDir, "init", "-b", "main")
	runGit(t, srcDir, "config", "user.email", "test@example.com")
	runGit(t, srcDir, "config", "user.name", "Tester")

	for i := 1; i <= 3; i++ {
		content := strings.Repeat("line\n", i)
		if err := os.WriteFile(filepath.Join(srcDir, "hello.txt"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcDir, "run.sh"), []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		runGit(t, srcDir, "add", "hello.txt", "run.sh")
		runGit(t, srcDir, "commit", "-m", "commit "+string(rune('0'+i)))
	}
	expectedHEAD := runGit(t, srcDir, "rev-parse", "HEAD")

	runGit(t, tmp, "clone", "--bare", srcDir, bareDir)

	m := &manifest.Manifest{
		Projects: []manifest.Project{
			{
				Name:       "demo/proj",
				Path:       "demo/proj",
				RemoteName: "origin",
				RemoteURL:  "file://" + bareDir,
				Revision:   "main",
				CopyFiles: []manifest.CopyFile{
					{Src: "hello.txt", Dest: "COPIED.txt"},
					{Src: "run.sh", Dest: "COPIED.sh"},
				},
				LinkFiles: []manifest.LinkFile{{Src: "hello.txt", Dest: "LINKED.txt"}},
			},
		},
	}

	summary, err := Sync(context.Background(), m, Options{
		TopDir:       wsDir,
		Jobs:         2,
		UseFilter:    true,
		StallTimeout: 15 * time.Second,
	})
	if err != nil {
		t.Fatalf("Sync failed: %v", err)
	}
	if summary.Succeeded != 1 || summary.Failed != 0 {
		t.Fatalf("unexpected summary: %+v", summary)
	}

	// Plain git commands must work inside the synced worktree via alternates!
	wt := filepath.Join(wsDir, "demo", "proj")
	gotHEAD := runGit(t, wt, "rev-parse", "HEAD")
	if gotHEAD != expectedHEAD {
		t.Fatalf("HEAD mismatch: got %s, want %s", gotHEAD, expectedHEAD)
	}
	statusOut := runGit(t, wt, "status", "--short")
	if statusOut != "" {
		t.Fatalf("expected clean git status via alternates, got %q", statusOut)
	}

	// Default depth is 1 (shallow).
	commitCount := runGit(t, wt, "rev-list", "--count", "HEAD")
	if commitCount != "1" {
		t.Fatalf("expected default shallow commit count 1, got %s", commitCount)
	}

	// Marker written -> second sync must fast-skip cleanly.
	markerPath := filepath.Join(wt, ".git", syncedMarkerFile)
	if _, err := os.Stat(markerPath); err != nil {
		t.Fatalf("expected synced marker at %s: %v", markerPath, err)
	}
	if !canFastSkip(filepath.Join(wt, ".git"), m.Projects[0], 1, false) {
		t.Fatalf("expected canFastSkip=true for completed project")
	}
	if canFastSkip(filepath.Join(wt, ".git"), m.Projects[0], 0, false) {
		t.Fatalf("expected canFastSkip=false when unshallow (depth=0) requested")
	}

	// Unshallow fetches full history (all 3 commits).

	// Unshallow fetches full history (all 3 commits).
	_, err = Sync(context.Background(), m, Options{
		TopDir:       wsDir,
		Jobs:         2,
		Unshallow:    true,
		UseFilter:    true,
		StallTimeout: 15 * time.Second,
	})
	if err != nil {
		t.Fatalf("Unshallow Sync failed: %v", err)
	}
	unshallowedCount := runGit(t, wt, "rev-list", "--count", "HEAD")
	if unshallowedCount != "3" {
		t.Fatalf("expected unshallowed commit count 3, got %s", unshallowedCount)
	}

	copied, err := os.ReadFile(filepath.Join(wsDir, "COPIED.txt"))
	if err != nil || string(copied) != strings.Repeat("line\n", 3) {
		t.Fatalf("unexpected copied file content: %q (err=%v)", string(copied), err)
	}
	shInfo, err := os.Stat(filepath.Join(wsDir, "COPIED.sh"))
	if err != nil || shInfo.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected executable bit preserved on COPIED.sh, got mode=%v (err=%v)", shInfo.Mode(), err)
	}
	linkTarget, err := os.Readlink(filepath.Join(wsDir, "LINKED.txt"))
	if err != nil || !strings.HasSuffix(linkTarget, "hello.txt") {
		t.Fatalf("unexpected link target: %q (err=%v)", linkTarget, err)
	}
}

func TestSafeJoinRejectsTraversal(t *testing.T) {
	root := t.TempDir()
	if _, err := safeJoin(root, "../escape"); err == nil {
		t.Fatalf("expected path traversal error")
	}
	if _, err := safeJoin(root, "/etc/passwd"); err == nil {
		t.Fatalf("expected absolute path error")
	}
}
