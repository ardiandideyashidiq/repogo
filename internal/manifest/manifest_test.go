package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveRemoteURL(t *testing.T) {
	got := ResolveRemoteURL(
		"https://github.com/ardiandideyashidiq/lineage-recovery-manifest.git",
		"..",
		"LineageOS/android_bootable_recovery",
	)
	want := "https://github.com/LineageOS/android_bootable_recovery"
	if got != want {
		t.Fatalf("ResolveRemoteURL(..) = %q, want %q", got, want)
	}

	abs := ResolveRemoteURL(
		"https://github.com/ardiandideyashidiq/lineage-recovery-manifest.git",
		"https://android.googlesource.com",
		"platform/bionic",
	)
	if abs != "https://android.googlesource.com/platform/bionic" {
		t.Fatalf("ResolveRemoteURL(abs) = %q", abs)
	}
}

func TestParseFileWithIncludeRemoveAndOverride(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "snippets")
	_ = os.MkdirAll(sub, 0o755)

	base := `<?xml version="1.0" encoding="UTF-8"?>
<manifest>
  <remote name="aosp" fetch="https://example.com/aosp" revision="main" />
  <remote name="github" fetch=".." revision="lineage-23.2" />
  <default remote="aosp" revision="main" />

  <project path="build/make" name="platform/build" />
  <project path="packages/apps/Unused" name="platform/packages/apps/Unused" />
  <project path="prebuilts/darwin" name="platform/prebuilts/darwin" groups="notdefault,darwin" />
  <project path="bootable/recovery" name="LineageOS/android_bootable_recovery" remote="github" />

  <include name="snippets/overlay.xml" />
</manifest>`

	// Sibling include inside snippets/ tests relative-to-current-file resolution.
	overlay := `<?xml version="1.0" encoding="UTF-8"?>
<manifest>
  <remove-project name="platform/build" />
  <project path="build/make" name="android_build" remote="github" revision="lineage-23.2">
    <copyfile src="core/root.mk" dest="Makefile" />
    <linkfile src="envsetup.sh" dest="build/envsetup.sh" />
  </project>
  <include name="remove.xml" />
</manifest>`

	remove := `<?xml version="1.0" encoding="UTF-8"?>
<manifest>
  <remove-project name="platform/packages/apps/Unused" />
</manifest>`

	if err := os.WriteFile(filepath.Join(dir, "default.xml"), []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "overlay.xml"), []byte(overlay), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "remove.xml"), []byte(remove), 0o644); err != nil {
		t.Fatal(err)
	}

	m, err := ParseFileWithOptions(filepath.Join(dir, "default.xml"), ParseOptions{
		ManifestURL: "https://github.com/ardiandideyashidiq/lineage-recovery-manifest.git",
	})
	if err != nil {
		t.Fatalf("ParseFile failed: %v", err)
	}

	// Expected: bootable/recovery and build/make (Unused removed, darwin filtered as notdefault).
	if len(m.Projects) != 2 {
		t.Fatalf("expected 2 projects, got %d: %+v", len(m.Projects), m.Projects)
	}
	byPath := make(map[string]Project)
	for _, p := range m.Projects {
		byPath[p.Path] = p
	}
	bm, ok := byPath["build/make"]
	if !ok {
		t.Fatalf("missing overridden build/make project")
	}
	if bm.RemoteURL != "https://github.com/android_build" {
		t.Fatalf("unexpected remote URL: %s", bm.RemoteURL)
	}
	if len(bm.CopyFiles) != 1 || len(bm.LinkFiles) != 1 {
		t.Fatalf("expected copyfile and linkfile on build/make, got %+v", bm)
	}
	if _, ok := byPath["prebuilts/darwin"]; ok {
		t.Fatalf("expected notdefault project to be filtered out")
	}
}

func TestParseRealLineageRecoveryManifest(t *testing.T) {
	realManifest := "/home/rd/Projects/fork/lineage-recovery/manifest/default.xml"
	if _, err := os.Stat(realManifest); err != nil {
		t.Skip("real lineage-recovery-manifest not present")
	}
	m, err := ParseFileWithOptions(realManifest, ParseOptions{
		ManifestURL: "https://github.com/ardiandideyashidiq/lineage-recovery-manifest.git",
	})
	if err != nil {
		t.Fatalf("failed parsing real manifest: %v", err)
	}
	if len(m.Projects) == 0 {
		t.Fatalf("expected non-empty project list")
	}
	for _, p := range m.Projects {
		if strings.HasPrefix(p.RemoteURL, "..") {
			t.Fatalf("unresolved relative remote URL for %s: %s", p.Path, p.RemoteURL)
		}
		if hasGroup(p.Groups, "notdefault") {
			t.Fatalf("notdefault project leaked through: %s (%s)", p.Path, p.Groups)
		}
	}
	t.Logf("Parsed %d effective default-group projects cleanly from lineage-recovery-manifest", len(m.Projects))
}

func TestParseFileDetectsIncludeCycle(t *testing.T) {
	dir := t.TempDir()
	a := `<manifest><include name="b.xml"/></manifest>`
	b := `<manifest><include name="a.xml"/></manifest>`
	_ = os.WriteFile(filepath.Join(dir, "a.xml"), []byte(a), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "b.xml"), []byte(b), 0o644)

	if _, err := ParseFile(filepath.Join(dir, "a.xml")); err == nil {
		t.Fatalf("expected cycle error, got nil")
	}
}

func TestParseFileLoadsLocalManifestsInSortedOrder(t *testing.T) {
	dir := t.TempDir()
	localDir := filepath.Join(dir, "local_manifests")
	_ = os.MkdirAll(localDir, 0o755)

	base := `<?xml version="1.0" encoding="UTF-8"?>
<manifest>
  <remote name="github" fetch=".." revision="lineage-23.2" />
  <default remote="github" revision="lineage-23.2" />
  <project path="bootable/recovery" name="LineageOS/android_bootable_recovery" />
  <project path="device/old/foo" name="LineageOS/android_device_old_foo" />
</manifest>`

	local1 := `<?xml version="1.0" encoding="UTF-8"?>
<manifest>
  <remove-project name="LineageOS/android_device_old_foo" />
  <project path="device/xiaomi/demo" name="myorg/android_device_xiaomi_demo" revision="main" />
</manifest>`

	local2 := `<?xml version="1.0" encoding="UTF-8"?>
<manifest>
  <remote name="custom" fetch="https://example.com/git" />
  <project path="kernel/xiaomi/demo" name="myorg/kernel_xiaomi_demo" remote="custom" revision="main" />
</manifest>`

	_ = os.WriteFile(filepath.Join(dir, "default.xml"), []byte(base), 0o644)
	_ = os.WriteFile(filepath.Join(localDir, "01-device.xml"), []byte(local1), 0o644)
	_ = os.WriteFile(filepath.Join(localDir, "02-kernel.xml"), []byte(local2), 0o644)
	// Non-.xml file must be ignored.
	_ = os.WriteFile(filepath.Join(localDir, "README.txt"), []byte("ignored"), 0o644)

	m, err := ParseFileWithOptions(filepath.Join(dir, "default.xml"), ParseOptions{
		ManifestURL:       "https://github.com/ardiandideyashidiq/lineage-recovery-manifest.git",
		LocalManifestsDir: localDir,
	})
	if err != nil {
		t.Fatalf("ParseFileWithOptions failed: %v", err)
	}
	if len(m.Projects) != 3 {
		t.Fatalf("expected 3 projects, got %d: %+v", len(m.Projects), m.Projects)
	}
	byPath := make(map[string]Project)
	for _, p := range m.Projects {
		byPath[p.Path] = p
	}
	if _, ok := byPath["device/old/foo"]; ok {
		t.Fatalf("expected device/old/foo removed by 01-device.xml")
	}
	dev, ok := byPath["device/xiaomi/demo"]
	if !ok || !hasGroup(dev.Groups, "local:01-device") {
		t.Fatalf("expected device/xiaomi/demo with group local:01-device, got %+v", dev)
	}
	kern, ok := byPath["kernel/xiaomi/demo"]
	if !ok || kern.RemoteURL != "https://example.com/git/myorg/kernel_xiaomi_demo" || !hasGroup(kern.Groups, "local:02-kernel") {
		t.Fatalf("unexpected kernel project: %+v", kern)
	}
}

func TestDefaultGroupsFiltersMipsDarwinAndNotDefault(t *testing.T) {
	dir := t.TempDir()
	xml := `<?xml version="1.0" encoding="UTF-8"?>
<manifest>
  <remote name="origin" fetch="https://example.com" revision="main" />
  <default remote="origin" revision="main" />
  <project path="core/app" name="core/app" />
  <project path="prebuilts/linux" name="prebuilts/linux" groups="pdk,linux" />
  <project path="prebuilts/mips" name="prebuilts/mips" groups="pdk,mips" />
  <project path="prebuilts/darwin" name="prebuilts/darwin" groups="pdk,darwin" />
  <project path="extras/opt" name="extras/opt" groups="notdefault,pdk" />
</manifest>`
	manifestPath := filepath.Join(dir, "default.xml")
	if err := os.WriteFile(manifestPath, []byte(xml), 0o644); err != nil {
		t.Fatal(err)
	}

	// Default filter: skips mips, darwin, and notdefault.
	m, err := ParseFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Projects) != 2 {
		t.Fatalf("expected 2 projects with DefaultGroups, got %d: %+v", len(m.Projects), m.Projects)
	}

	// Explicit custom group filter.
	mDarwin, err := ParseFileWithOptions(manifestPath, ParseOptions{Groups: "darwin"})
	if err != nil {
		t.Fatal(err)
	}
	if len(mDarwin.Projects) != 1 || mDarwin.Projects[0].Path != "prebuilts/darwin" {
		t.Fatalf("expected only prebuilts/darwin for Groups=darwin, got %+v", mDarwin.Projects)
	}

	// IncludeNotDefault behaves like all.
	mAll, err := ParseFileWithOptions(manifestPath, ParseOptions{IncludeNotDefault: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(mAll.Projects) != 5 {
		t.Fatalf("expected all 5 projects with IncludeNotDefault=true, got %d", len(mAll.Projects))
	}
}
