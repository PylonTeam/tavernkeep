package packs

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func testRelease(t *testing.T, mode, base, uploads string) (string, string) {
	t.Helper()
	stage := filepath.Join(mode, "pending")
	m, err := Stage(base, uploads, stage, Edit{})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(mode, "releases", m.ID)
	if err := os.MkdirAll(filepath.Dir(dir), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(stage, dir); err != nil {
		t.Fatal(err)
	}
	return dir, m.ID
}

func checkFile(t *testing.T, dir, path string, want []byte) {
	t.Helper()
	name := filepath.Join(dir, path)
	if st, err := os.Lstat(name); err != nil || !st.Mode().IsRegular() {
		t.Fatalf("%s is not a regular file: %v", name, err)
	}
	if b, err := os.ReadFile(name); err != nil || !bytes.Equal(b, want) {
		t.Fatalf("unexpected contents of %s: %v", name, err)
	}
}

func checkLink(t *testing.T, save, path, release string) {
	t.Helper()
	name, target := filepath.Join(save, path), filepath.Join(release, path)
	if link, err := os.Readlink(name); err != nil || link != target {
		t.Fatalf("%s links to %q, want %q: %v", name, link, target, err)
	}
	a, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.Lstat(target); err != nil || !b.Mode().IsRegular() || !os.SameFile(a, b) {
		t.Fatalf("mod does not share the release file: %v", err)
	}
}

func TestManagedReleaseInstall(t *testing.T) {
	const mod = "Mods/Pylon.tmod"
	const config = "ModConfigs/Pylon_Options.json"
	mode, base := t.TempDir(), baseSave(t)
	put(t, base, config, []byte("{}"))
	release, id := testRelease(t, mode, base, "")
	one, two := baseSave(t), baseSave(t)
	legacy := fixture("Pylon", "1.0")
	put(t, two, mod, legacy)
	for _, save := range []string{one, two} {
		backup := filepath.Join(save, "previous")
		if err := InstallVerified(release, save, backup, id, ""); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "linux" {
			checkLink(t, save, mod, release)
		} else {
			checkFile(t, save, mod, fixture("Pylon", "1.4.9"))
		}
		checkFile(t, save, enabled, []byte(`["Pylon"]`))
		checkFile(t, save, config, []byte("{}"))
		if err := InstallVerified(release, save, backup+"-again", id, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(backup + "-again"); !os.IsNotExist(err) {
			t.Fatal("created backup despite no changes")
		}
	}
	checkFile(t, filepath.Join(two, "previous"), mod, legacy)
	if _, err := os.Lstat(filepath.Join(one, "previous")); !os.IsNotExist(err) {
		t.Fatal("created an empty backup for identical or new files")
	}
	put(t, one, config, []byte(`{"local":true}`))
	put(t, one, enabled, []byte("[]"))
	checkFile(t, two, config, []byte("{}"))
	checkFile(t, two, enabled, []byte(`["Pylon"]`))
	if err := Verify(release, id); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseSwitchAndRollback(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux release links")
	}
	const mod = "Mods/Pylon.tmod"
	const extra = "Mods/Extra.tmod"
	mode, save, upload := t.TempDir(), baseSave(t), t.TempDir()
	a, first := testRelease(t, mode, save, "")
	put(t, upload, "Extra.tmod", fixture("Extra", "1.0"))
	b, second := testRelease(t, mode, a, upload)
	if err := InstallVerified(a, save, t.TempDir(), first, ""); err != nil {
		t.Fatal(err)
	}
	backup := t.TempDir()
	if err := InstallVerified(b, save, backup, second, ""); err != nil {
		t.Fatal(err)
	}
	checkLink(t, backup, mod, a)
	checkLink(t, save, mod, b)
	checkLink(t, save, extra, b)
	// Force the third operation to fail after replacing and removing links.
	root, err := openDir(save)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	err = applyChanges(root, []change{
		{mod, slotFile{link: filepath.Join(b, mod)}, slotFile{link: filepath.Join(a, mod)}},
		{extra, slotFile{link: filepath.Join(b, extra)}, slotFile{}},
		{"missing/directory", slotFile{}, slotFile{data: []byte("fail")}},
	})
	if err == nil {
		t.Fatal("expected install error")
	}
	checkLink(t, save, mod, b)
	checkLink(t, save, extra, b)
	backup = t.TempDir()
	if err := InstallVerified(a, save, backup, first, ""); err != nil {
		t.Fatal(err)
	}
	checkLink(t, save, mod, a)
	checkLink(t, backup, extra, b)
	if _, err := os.Lstat(filepath.Join(save, extra)); !os.IsNotExist(err) {
		t.Fatal("left stale release link")
	}
	if Verify(save, first) == nil {
		t.Fatal("accepted slot links in a release")
	}
}

func TestUnsafeSlotLinks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux release links")
	}
	const mod = "Mods/Pylon.tmod"
	mode, base := t.TempDir(), baseSave(t)
	release, id := testRelease(t, mode, base, "")
	foreign, _ := testRelease(t, t.TempDir(), base, "")
	nested := filepath.Join(mode, "releases", strings.Repeat("a", 64))
	if err := os.Symlink(release, nested); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{
		filepath.Join(foreign, mod), filepath.Join(release, enabled), filepath.Join(nested, mod),
		filepath.Join(mode, "releases", strings.Repeat("b", 64), mod), "../foreign", filepath.Join(base, mod),
	} {
		save := t.TempDir()
		put(t, save, enabled, []byte("[]"))
		path := filepath.Join(save, mod)
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		if InstallVerified(release, save, t.TempDir(), id, "") == nil {
			t.Fatalf("accepted %q", target)
		}
		if got, err := os.Readlink(path); err != nil || got != target {
			t.Fatal("modified unsafe link")
		}
		checkFile(t, save, enabled, []byte("[]"))
	}
	// Even a link to byte-identical data must never be accepted in a release.
	if err := os.Remove(filepath.Join(release, mod)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, mod), filepath.Join(release, mod)); err != nil {
		t.Fatal(err)
	}
	if InstallVerified(release, t.TempDir(), t.TempDir(), id, "") == nil {
		t.Fatal("installed linked release")
	}
}
