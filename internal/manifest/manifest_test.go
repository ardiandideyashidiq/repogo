package manifest

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseFileWithIncludeRemoveAndOverride(t *testing.T) {
	dir := t.TempDir()

	base := `<?xml version="1.0" encoding="UTF-8"?>
<manifest>
  <remote name="aosp" fetch="https://example.com/aosp" revision="main" />
  <remote name="fork" fetch="https://example.com/fork" revision="lineage-23.2" />
  <default remote="aosp" revision="main" />

  <project path="build/make" name="platform/build" />
  <project path="packages/apps/Unused" name="platform/packages/apps/Unused" />
  <project path="bootable/recovery" name="platform/bootable/recovery" />

  <include name="overlay.xml" />
</manifest>`

	overlay := `<?xml version="1.0" encoding="UTF-8"?>
<manifest>
  <remove-project name="platform/build" />
  <project path="build/make" name="android_build" remote="fork" revision="lineage-23.2">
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
	if err := os.WriteFile(filepath.Join(dir, "overlay.xml"), []byte(overlay), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "remove.xml"), []byte(remove), 0o644); err != nil {
		t.Fatal(err)
	}

	m, err := ParseFile(filepath.Join(dir, "default.xml"))
	if err != nil {
		t.Fatalf("ParseFile failed: %v", err)
	}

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
	if bm.RemoteURL != "https://example.com/fork/android_build" {
		t.Fatalf("unexpected remote URL: %s", bm.RemoteURL)
	}
	if len(bm.CopyFiles) != 1 || len(bm.LinkFiles) != 1 {
		t.Fatalf("expected copyfile and linkfile on build/make, got %+v", bm)
	}
	if _, ok := byPath["packages/apps/Unused"]; ok {
		t.Fatalf("expected Unused project to be removed")
	}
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
