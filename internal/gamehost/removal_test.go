package gamehost

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDeletePreflightsAllSidecars(t *testing.T) {
	h, s := fixture(t)
	base := filepath.Join(s.WorldDir, "Second world")
	if err := os.Mkdir(base+".twld.bak2", 0700); err != nil {
		t.Fatal(err)
	}
	for _, ext := range worldExtensions[1:5] {
		if err := os.WriteFile(base+ext, []byte("sidecar"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	st := waitFor(t, h, s, "stopped")
	del := s.request("delete", st)
	for _, w := range st.Worlds {
		if w.Name == "Second world" {
			del.World = w.ID
		}
	}
	if _, err := h.Apply(del); err == nil {
		t.Fatal("deleted a non-file sidecar")
	}
	after := waitFor(t, h, s, "stopped")
	if after.Revision != st.Revision || after.Selected != st.Selected || len(after.Worlds) != 2 {
		t.Fatal(after)
	}
	for _, ext := range worldExtensions {
		if _, err := os.Lstat(base + ext); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRemovalRollsBackOnLateChange(t *testing.T) {
	_, s := fixture(t)
	main := filepath.Join(s.WorldDir, "First.wld")
	files, err := worldFiles(main)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(main+".bak", []byte("updated while staging"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := removeWorldFiles(t.Context(), s.WorldDir, files); err == nil {
		t.Fatal("ignored changed backup")
	}
	for _, file := range files[:2] {
		if !file.unchanged() {
			t.Fatalf("did not restore %s", file.path)
		}
	}
	if b, err := os.ReadFile(main + ".bak"); err != nil || string(b) != "updated while staging" {
		t.Fatal(string(b), err)
	}
	if _, err := os.Stat(filepath.Join(s.WorldDir, removing)); !os.IsNotExist(err) {
		t.Fatal("left staging directory after rollback")
	}
}

func TestInterruptedRemovalRestoredOnStartup(t *testing.T) {
	h, s := fixture(t)
	st := waitFor(t, h, s, "stopped")
	stage := filepath.Join(s.WorldDir, removing)
	if err := os.MkdirAll(filepath.Join(stage, "Backups"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.WorldDir, "Backups"), 0700); err != nil {
		t.Fatal(err)
	}
	const backup = "Backups/2026-12-19-First.zip"
	if err := os.WriteFile(filepath.Join(stage, backup), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(s.WorldDir, "First.wld"), filepath.Join(stage, "First.wld")); err != nil {
		t.Fatal(err)
	}
	// A previous recovery died between linking and unlinking.
	if err := os.Link(filepath.Join(s.WorldDir, "First.twld"), filepath.Join(stage, "First.twld")); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(h.config)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	stub(restarted)
	got := waitFor(t, restarted, s, "stopped")
	if got.Problem != "" || got.Selected != st.Selected || len(got.Worlds) != len(st.Worlds) {
		t.Fatal(got)
	}
	for _, name := range []string{"First.wld", "First.twld", backup} {
		if b, err := os.ReadFile(filepath.Join(s.WorldDir, name)); err != nil || string(b) != "original" {
			t.Fatal(name, string(b), err)
		}
	}
}

func TestRecoveryNeverOverwritesReplacement(t *testing.T) {
	_, s := fixture(t)
	stage := filepath.Join(s.WorldDir, removing)
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "First.wld"), []byte("conflict"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := recoverWorldFiles(s.WorldDir); err == nil {
		t.Fatal("accepted conflicting recovery")
	}
	for dir, want := range map[string]string{s.WorldDir: "original", stage: "conflict"} {
		if b, err := os.ReadFile(filepath.Join(dir, "First.wld")); err != nil || string(b) != want {
			t.Fatal(dir, string(b), err)
		}
	}
	if _, err := worlds(s.WorldDir); err == nil {
		t.Fatal("permitted partial saves to be selected before recovery")
	}
}
