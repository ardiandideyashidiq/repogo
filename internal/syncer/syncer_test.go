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
	if canFastSkip(filepath.Join(wt, ".git"), m.Projects[0], 1, true) {
		t.Fatalf("expected canFastSkip=false when git-lfs requested on non-LFS synced project")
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

func TestSyncEndToEndGitLFS(t *testing.T) {
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("git-lfs not installed")
	}

	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	bareDir := filepath.Join(tmp, "origin.git")
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(wsDir, 0o755)

	runGit(t, srcDir, "init", "-b", "main")
	runGit(t, srcDir, "config", "user.email", "test@example.com")
	runGit(t, srcDir, "config", "user.name", "Tester")
	runGit(t, srcDir, "lfs", "install", "--local")
	runGit(t, srcDir, "lfs", "track", "*.bin")

	payload := strings.Repeat("LFS-DATA-1234567890\n", 100)
	if err := os.WriteFile(filepath.Join(srcDir, "blob.bin"), []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, srcDir, "add", ".gitattributes", "blob.bin")
	runGit(t, srcDir, "commit", "-m", "add lfs blob")

	runGit(t, tmp, "clone", "--bare", srcDir, bareDir)
	// Populate bare repo's lfs/objects store from srcDir.
	srcLFS := filepath.Join(srcDir, ".git", "lfs", "objects")
	dstLFS := filepath.Join(bareDir, "lfs", "objects")
	if err := copyDir(srcLFS, dstLFS); err != nil {
		t.Fatalf("copy lfs objects: %v", err)
	}

	m := &manifest.Manifest{
		Projects: []manifest.Project{
			{
				Name:       "demo/lfsproj",
				Path:       "demo/lfsproj",
				RemoteName: "origin",
				RemoteURL:  "file://" + bareDir,
				Revision:   "main",
			},
		},
	}

	// 1. Without --git-lfs, checkout produces a pointer file (not full payload).
	_, err := Sync(context.Background(), m, Options{
		TopDir:       wsDir,
		Jobs:         1,
		UseFilter:    false,
		GitLFS:       false,
		StallTimeout: 15 * time.Second,
	})
	if err != nil {
		t.Fatalf("Sync without LFS failed: %v", err)
	}
	wt := filepath.Join(wsDir, "demo", "lfsproj")
	gotNoLFS, err := os.ReadFile(filepath.Join(wt, "blob.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(gotNoLFS), "version https://git-lfs.github.com/spec/v1") {
		t.Fatalf("expected LFS pointer without --git-lfs, got: %q", string(gotNoLFS[:min(len(gotNoLFS), 80)]))
	}

	// 2. Re-sync with --git-lfs must NOT fast-skip and must pull the real object.
	summary, err := Sync(context.Background(), m, Options{
		TopDir:       wsDir,
		Jobs:         1,
		UseFilter:    false,
		GitLFS:       true,
		StallTimeout: 15 * time.Second,
	})
	if err != nil {
		t.Fatalf("Sync with LFS failed: %v", err)
	}
	if summary.Skipped != 0 || summary.Succeeded != 1 {
		t.Fatalf("expected 1 synced (not skipped), got: %+v", summary)
	}
	gotWithLFS, err := os.ReadFile(filepath.Join(wt, "blob.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotWithLFS) != payload {
		t.Fatalf("LFS payload mismatch: got len=%d, want len=%d", len(gotWithLFS), len(payload))
	}
	if !canFastSkip(filepath.Join(wt, ".git"), m.Projects[0], 1, true) {
		t.Fatalf("expected canFastSkip=true after LFS sync")
	}
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFilePreserveMode(p, target)
	})
}

func TestIsLFSUnsupportedError(t *testing.T) {
	aospErr := "batch response: Client error from HTTP 405\nFailed to fetch some objects from 'https://android.googlesource.com/platform/external/rust/android-crates-io.git/info/lfs'"
	if !isLFSUnsupportedError(aospErr) {
		t.Fatalf("expected HTTP 405 to be treated as LFS unsupported")
	}
	if !isLFSUnsupportedError("server returned HTTP 501 Not Implemented") {
		t.Fatalf("expected HTTP 501 to be treated as LFS unsupported")
	}
	if isLFSUnsupportedError("connection reset by peer") {
		t.Fatalf("expected connection reset NOT to be treated as LFS unsupported")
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

func TestParseLSRemoteOIDAndImmutable(t *testing.T) {
	sha1 := "1111111111111111111111111111111111111111"
	sha2 := "2222222222222222222222222222222222222222"

	if got := parseLSRemoteOID(sha1+"\trefs/heads/main\n", "refs/heads/main"); got != sha1 {
		t.Fatalf("branch OID = %q, want %q", got, sha1)
	}
	tagOut := sha1 + "\trefs/tags/v1.0\n" + sha2 + "\trefs/tags/v1.0^{}\n"
	if got := parseLSRemoteOID(tagOut, "refs/tags/v1.0"); got != sha2 {
		t.Fatalf("annotated tag peeled OID = %q, want %q", got, sha2)
	}
	if got := lsRemoteRef("main"); got != "refs/heads/main" {
		t.Fatalf("lsRemoteRef(main) = %q, want refs/heads/main", got)
	}
	if got := lsRemoteRef(sha1); got != "" {
		t.Fatalf("lsRemoteRef(sha) = %q, want empty", got)
	}
	if !isImmutableRevision(sha1) || !isImmutableRevision("refs/tags/v1.0") {
		t.Fatalf("expected SHA and tag to be immutable")
	}
	if isImmutableRevision("main") || isImmutableRevision("refs/heads/main") {
		t.Fatalf("expected branch not to be immutable")
	}
}

func TestSyncDetectsBranchUpdatesAndResumesBySession(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	bareDir := filepath.Join(tmp, "origin.git")
	wsDir := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(wsDir, 0o755)

	runGit(t, srcDir, "init", "-b", "main")
	runGit(t, srcDir, "config", "user.email", "test@example.com")
	runGit(t, srcDir, "config", "user.name", "Tester")
	if err := os.WriteFile(filepath.Join(srcDir, "file.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, srcDir, "add", "file.txt")
	runGit(t, srcDir, "commit", "-m", "v1")
	oidV1 := runGit(t, srcDir, "rev-parse", "HEAD")

	runGit(t, tmp, "clone", "--bare", srcDir, bareDir)

	m := &manifest.Manifest{
		Projects: []manifest.Project{
			{
				Name:       "demo/proj",
				Path:       "demo/proj",
				RemoteName: "origin",
				RemoteURL:  "file://" + bareDir,
				Revision:   "main",
			},
		},
	}

	// 1. Initial sync (session s1).
	summary, err := Sync(context.Background(), m, Options{
		TopDir:       wsDir,
		Jobs:         1,
		UseFilter:    false,
		CheckUpdates: true,
		SessionID:    "s1",
		StallTimeout: 15 * time.Second,
	})
	if err != nil || summary.Skipped != 0 {
		t.Fatalf("initial sync: summary=%+v err=%v", summary, err)
	}

	// 2. Push a new commit to the bare repo.
	if err := os.WriteFile(filepath.Join(srcDir, "file.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, srcDir, "add", "file.txt")
	runGit(t, srcDir, "commit", "-m", "v2")
	oidV2 := runGit(t, srcDir, "rev-parse", "HEAD")
	runGit(t, srcDir, "push", bareDir, "main")

	// 3. Resuming the SAME session (s1) must fast-skip with 0 network checks.
	wt := filepath.Join(wsDir, "demo", "proj")
	summary, err = Sync(context.Background(), m, Options{
		TopDir:       wsDir,
		Jobs:         1,
		UseFilter:    false,
		CheckUpdates: true,
		SessionID:    "s1",
		StallTimeout: 15 * time.Second,
	})
	if err != nil || summary.Skipped != 1 {
		t.Fatalf("expected resume fast-skip, got summary=%+v err=%v", summary, err)
	}
	if got := runGit(t, wt, "rev-parse", "HEAD"); got != oidV1 {
		t.Fatalf("HEAD changed during same-session resume: got %s, want %s", got, oidV1)
	}

	// 4. Starting a NEW session (s2) with CheckUpdates must detect v2 and fetch it.
	summary, err = Sync(context.Background(), m, Options{
		TopDir:       wsDir,
		Jobs:         1,
		UseFilter:    false,
		CheckUpdates: true,
		SessionID:    "s2",
		StallTimeout: 15 * time.Second,
	})
	if err != nil || summary.Skipped != 0 {
		t.Fatalf("expected update fetch on new session, got summary=%+v err=%v", summary, err)
	}
	if got := runGit(t, wt, "rev-parse", "HEAD"); got != oidV2 {
		t.Fatalf("HEAD after update = %s, want %s", got, oidV2)
	}

	// 5. Another NEW session (s3) with no upstream change must skip without overwriting local edits.
	if err := os.WriteFile(filepath.Join(wt, "file.txt"), []byte("local-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	summary, err = Sync(context.Background(), m, Options{
		TopDir:       wsDir,
		Jobs:         1,
		UseFilter:    false,
		CheckUpdates: true,
		SessionID:    "s3",
		StallTimeout: 15 * time.Second,
	})
	if err != nil || summary.Skipped != 1 {
		t.Fatalf("expected up-to-date skip on s3, got summary=%+v err=%v", summary, err)
	}
	gotContent, _ := os.ReadFile(filepath.Join(wt, "file.txt"))
	if string(gotContent) != "local-edit\n" {
		t.Fatalf("expected local edit preserved when up-to-date, got %q", string(gotContent))
	}
}

func TestSyncAdoptsExistingRepoCheckout(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	bareDir := filepath.Join(tmp, "origin.git")
	wsDir := filepath.Join(tmp, "ws")
	wt := filepath.Join(wsDir, "demo", "proj")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(filepath.Dir(wt), 0o755)

	runGit(t, srcDir, "init", "-b", "main")
	runGit(t, srcDir, "config", "user.email", "test@example.com")
	runGit(t, srcDir, "config", "user.name", "Tester")
	if err := os.WriteFile(filepath.Join(srcDir, "a.txt"), []byte("orig\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, srcDir, "add", "a.txt")
	runGit(t, srcDir, "commit", "-m", "init")
	runGit(t, tmp, "clone", "--bare", srcDir, bareDir)

	// Simulate an existing checkout created by git-repo (no repo-synced.json).
	runGit(t, filepath.Dir(wt), "clone", "file://"+bareDir, wt)
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := &manifest.Manifest{
		Projects: []manifest.Project{
			{
				Name:       "demo/proj",
				Path:       "demo/proj",
				RemoteName: "origin",
				RemoteURL:  "file://" + bareDir,
				Revision:   "main",
			},
		},
	}

	summary, err := Sync(context.Background(), m, Options{
		TopDir:       wsDir,
		Jobs:         1,
		UseFilter:    false,
		CheckUpdates: true,
		SessionID:    "adopt-1",
		StallTimeout: 15 * time.Second,
	})
	if err != nil || summary.Skipped != 1 {
		t.Fatalf("expected adoption skip, got summary=%+v err=%v", summary, err)
	}
	// Local modification must remain untouched and marker must now exist.
	gotContent, _ := os.ReadFile(filepath.Join(wt, "a.txt"))
	if string(gotContent) != "local\n" {
		t.Fatalf("expected local edit preserved on adopt, got %q", string(gotContent))
	}
	if _, err := os.Stat(filepath.Join(wt, ".git", syncedMarkerFile)); err != nil {
		t.Fatalf("expected synced marker written on adopt: %v", err)
	}
}
