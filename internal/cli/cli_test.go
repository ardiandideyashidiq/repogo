package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureRepoCompat(t *testing.T) {
	top := t.TempDir()
	manifestsDir := filepath.Join(top, ".repo", "manifests")
	if err := os.MkdirAll(manifestsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(manifestsDir, "default.xml"), []byte("<manifest/>"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := ensureRepoCompat(top, "default.xml"); err != nil {
		t.Fatalf("ensureRepoCompat failed: %v", err)
	}

	// Verify .repo/manifest.xml symlink target.
	target, err := os.Readlink(filepath.Join(top, ".repo", "manifest.xml"))
	if err != nil {
		t.Fatalf("readlink manifest.xml: %v", err)
	}
	if target != filepath.Join("manifests", "default.xml") {
		t.Fatalf("manifest.xml target = %q, want manifests/default.xml", target)
	}

	// Verify .repo/manifests.git symlink target.
	gitTarget, err := os.Readlink(filepath.Join(top, ".repo", "manifests.git"))
	if err != nil {
		t.Fatalf("readlink manifests.git: %v", err)
	}
	if gitTarget != filepath.Join("manifests", ".git") {
		t.Fatalf("manifests.git target = %q, want manifests/.git", gitTarget)
	}

	// Verify .repo/repo/repo shim exists, is executable, and invokes repogo.
	shimPath := filepath.Join(top, ".repo", "repo", "repo")
	info, err := os.Stat(shimPath)
	if err != nil {
		t.Fatalf("stat .repo/repo/repo: %v", err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected shim to be executable, got mode %v", info.Mode())
	}
	data, err := os.ReadFile(shimPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "exec repogo") {
		t.Fatalf("unexpected shim content: %q", string(data))
	}

	// Existing custom .repo/repo/repo must NOT be overwritten.
	custom := "#!/bin/sh\necho custom-repo\n"
	if err := os.WriteFile(shimPath, []byte(custom), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensureRepoCompat(top, "default.xml"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(shimPath)
	if string(got) != custom {
		t.Fatalf("expected existing .repo/repo/repo to be preserved, got %q", string(got))
	}
}
