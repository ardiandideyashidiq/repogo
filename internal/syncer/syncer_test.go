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

func TestSyncEndToEndLocalRepo(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	bareDir := filepath.Join(tmp, "origin.git")
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(wsDir, 0o755)

	// Build a local repo with 3 commits.
	runGit(t, srcDir, "init", "-b", "main")
	runGit(t, srcDir, "config", "user.email", "test@example.com")
	runGit(t, srcDir, "config", "user.name", "Tester")

	for i := 1; i <= 3; i++ {
		content := strings.Repeat("line\n", i)
		if err := os.WriteFile(filepath.Join(srcDir, "hello.txt"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		runGit(t, srcDir, "add", "hello.txt")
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
				CopyFiles:  []manifest.CopyFile{{Src: "hello.txt", Dest: "COPIED.txt"}},
				LinkFiles:  []manifest.LinkFile{{Src: "hello.txt", Dest: "LINKED.txt"}},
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

	gotHEAD := runGit(t, filepath.Join(wsDir, "demo", "proj"), "rev-parse", "HEAD")
	if gotHEAD != expectedHEAD {
		t.Fatalf("HEAD mismatch: got %s, want %s", gotHEAD, expectedHEAD)
	}

	copied, err := os.ReadFile(filepath.Join(wsDir, "COPIED.txt"))
	if err != nil || string(copied) != strings.Repeat("line\n", 3) {
		t.Fatalf("unexpected copied file content: %q (err=%v)", string(copied), err)
	}
	linkTarget, err := os.Readlink(filepath.Join(wsDir, "LINKED.txt"))
	if err != nil || !strings.HasSuffix(linkTarget, "hello.txt") {
		t.Fatalf("unexpected link target: %q (err=%v)", linkTarget, err)
	}
}
