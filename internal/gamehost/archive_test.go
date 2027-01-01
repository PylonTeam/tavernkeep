package gamehost

import (
	"archive/zip"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"resin/tavernkeep/internal/worldgen"
)

func archiveFixture(t *testing.T) (*Host, Server, string) {
	t.Helper()
	cfg, _, _, client := deploymentFixture(t)
	content, body := form(t, "init", "", map[string][]byte{
		"AtlasGen.tmod":             fixtureMod("AtlasGen"),
		"PvPAdventure.tmod":         fixtureMod("PvPAdventure"),
		"AtlasGen_WorldConfig.json": []byte("{}"),
	}, nil)
	if _, _, err := client.Deploy(t.Context(), "adventure", "", content, body); err != nil {
		t.Fatal(err)
	}
	cfg.WorldArchive = t.TempDir()
	for _, s := range cfg.Servers[:2] {
		if err := os.Mkdir(filepath.Join(cfg.WorldArchive, s.ID), 0700); err != nil {
			t.Fatal(err)
		}
	}
	server := cfg.Servers[1]
	cfg.Servers[1].InitialWorld = "Adventure_204.wld"
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	stub(h)
	h.generate = func(_ context.Context, dir string, o worldgen.Options, _ worldgen.Host, _ string, _ func(worldgen.Progress)) error {
		for _, ext := range []string{".wld", ".twld"} {
			if err := os.WriteFile(filepath.Join(dir, o.Name+ext), []byte("new"+ext), 0600); err != nil {
				return err
			}
		}
		return nil
	}
	return h, server, filepath.Join(cfg.WorldArchive, server.ID)
}

func adventureRequest(s Server, st Status, name string) Request {
	r := s.request("generate", st)
	r.Options = &worldgen.Options{Name: name, Size: "atlas", Difficulty: "classic", Evil: "random"}
	return r
}

func TestAdventureNumberUniqueAcrossSlots(t *testing.T) {
	h, s, _ := archiveFixture(t)
	other := h.config.Servers[0]
	before := require(t, h, other.request("read", Status{}))
	duplicate := adventureRequest(other, before, "Adventure_204")
	if _, err := h.Apply(duplicate); err == nil || !strings.Contains(err.Error(), s.ID+" already has") {
		t.Fatalf("missed live match on %s: %v", s.ID, err)
	}
	// Retire that save and retry the exact same request on the empty slot.
	current := require(t, h, s.request("read", Status{}))
	require(t, h, adventureRequest(s, current, "Adventure_205"))
	h.jobs.Wait()
	if _, err := h.Apply(duplicate); err == nil || !strings.Contains(err.Error(), "archived") || !strings.Contains(err.Error(), s.ID) {
		t.Fatalf("missed archived match on %s: %v", s.ID, err)
	}
	// A rejected duplicate must release both locks. An unused number below
	// the automatic reservation floor is still valid for manual generation.
	require(t, h, adventureRequest(other, before, "Adventure_203"))
	h.jobs.Wait()
	after := require(t, h, other.request("read", Status{}))
	if after.Problem != "" || len(after.Worlds) != 1 || after.Worlds[0].Name != "Adventure_203" || after.AdventureFloor != 206 {
		t.Fatal(after)
	}
}

func TestArchiveAdventureAfterGeneration(t *testing.T) {
	h, s, dir := archiveFixture(t)
	const dated = "Backups/2026-12-19-Adventure_204.zip"
	if err := os.Mkdir(filepath.Join(s.WorldDir, "Backups"), 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{dated: "dated zip"}
	for _, ext := range worldExtensions {
		files["Adventure_204"+ext] = ext
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(s.WorldDir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	unrelated := []string{"Backups/2026-12-19-Not-Adventure_204.zip", "Backups/2026-12-19-Adventure_2041.zip", "Adventure_204.txt"}
	for _, name := range append(unrelated, "Custom save.wld") {
		if err := os.WriteFile(filepath.Join(s.WorldDir, name), []byte("other"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	st := require(t, h, s.request("read", Status{}))
	if st.AdventureFloor != 205 || st.Selected == "" {
		t.Fatal(st)
	}
	sel := s.request("select", st)
	for _, w := range st.Worlds {
		if w.Name == "Custom save" {
			sel.World = w.ID
		}
	}
	st = require(t, h, sel)
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 || len(st.Worlds) != 2 {
		t.Fatal("manual selection retired worlds", entries, err, st)
	}
	require(t, h, adventureRequest(s, st, "Adventure_231"))
	h.jobs.Wait()
	st = require(t, h, s.request("read", Status{}))
	if st.Problem != "" || len(st.Worlds) != 1 || st.Worlds[0].Name != "Adventure_231" || st.Selected != st.Worlds[0].ID {
		t.Fatal(st)
	}
	if _, err := h.Apply(adventureRequest(s, st, "Adventure_204")); err == nil || !strings.Contains(err.Error(), "archived") {
		t.Fatalf("reused an old world name: %v", err)
	}
	other := h.config.Servers[0]
	if got := require(t, h, other.request("read", Status{})).AdventureFloor; got != 232 {
		t.Fatal(got)
	}
	for _, name := range unrelated {
		if _, err := os.Stat(filepath.Join(s.WorldDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "Custom save.zip")); err != nil {
		t.Fatal(err)
	}
	r, err := zip.OpenReader(filepath.Join(dir, "Adventure_204.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, f := range r.File {
		src, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(src)
		src.Close()
		if err != nil || string(b) != files[f.Name] {
			t.Fatalf("incorrect archived %s: %q, %v", f.Name, b, err)
		}
		if _, err := os.Lstat(filepath.Join(s.WorldDir, f.Name)); !os.IsNotExist(err) {
			t.Fatalf("did not retire %s", f.Name)
		}
		delete(files, f.Name)
	}
	if len(files) > 0 {
		t.Fatal("missing", files)
	}
	require(t, h, adventureRequest(s, st, "Named game"))
	h.jobs.Wait()
	restarted, err := New(h.config)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	stub(restarted)
	st = require(t, restarted, s.request("read", Status{}))
	if st.Problem != "" || len(st.Worlds) != 1 || st.Worlds[0].Name != "Named game" || st.Selected != st.Worlds[0].ID {
		t.Fatal(st)
	}
	if got := require(t, restarted, other.request("read", Status{})).AdventureFloor; got != 232 {
		t.Fatalf("lost archived number after restart: %d", got)
	}
}

func TestArchiveCollisionLeavesCurrentWorldAlone(t *testing.T) {
	h, s, dir := archiveFixture(t)
	path := filepath.Join(dir, "Adventure_204.zip")
	if err := os.WriteFile(path, []byte("different"), 0600); err != nil {
		t.Fatal(err)
	}
	before := require(t, h, s.request("read", Status{}))
	require(t, h, adventureRequest(s, before, "Adventure_205"))
	h.jobs.Wait()
	after := require(t, h, s.request("read", Status{}))
	if !strings.Contains(after.Problem, "archive") || len(after.Worlds) != 1 || after.Selected != before.Selected {
		t.Fatal(after)
	}
	if contents, err := os.ReadFile(path); err != nil || string(contents) != "different" {
		t.Fatal("overwrote prior archive", contents, err)
	}
	if err := os.Rename(dir, dir+".offline"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Apply(adventureRequest(s, after, "Adventure_205")); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("archive offline: %v", err)
	}
}

func TestArchiveWaitsForGenerationAndSelection(t *testing.T) {
	h, s, dir := archiveFixture(t)
	before := require(t, h, s.request("read", Status{}))
	generate := h.generate
	h.generate = func(context.Context, string, worldgen.Options, worldgen.Host, string, func(worldgen.Progress)) error {
		return errors.New("generation stopped")
	}
	require(t, h, adventureRequest(s, before, "Adventure_205"))
	h.jobs.Wait()
	failed := require(t, h, s.request("read", Status{}))
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 || failed.Problem == "" || failed.Selected != before.Selected {
		t.Fatal(failed, entries, err)
	}
	// Force the atomic replacement of the marker to fail. Both the original
	// and the generated save must remain on disk until a successful commit.
	h.generate = generate
	marker := filepath.Join(s.WorldDir, selection)
	if err := os.Mkdir(marker, 0700); err != nil {
		t.Fatal(err)
	}
	require(t, h, adventureRequest(s, failed, "Adventure_205"))
	h.jobs.Wait()
	failed = require(t, h, s.request("read", Status{}))
	if failed.Problem == "" || failed.Selected != before.Selected || len(failed.Worlds) != 2 {
		t.Fatal(failed)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("failed selection left a stale archive", entries, err)
	}
	// The operator may have played another match on the old save.
	if err := os.WriteFile(filepath.Join(s.WorldDir, "Adventure_204.wld"), []byte("played again"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	require(t, h, adventureRequest(s, failed, "Adventure_206"))
	h.jobs.Wait()
	ok := require(t, h, s.request("read", Status{}))
	if ok.Problem != "" || len(ok.Worlds) != 1 || ok.Worlds[0].Name != "Adventure_206" {
		t.Fatal(ok)
	}
}

func TestArchiveReusesVerifiedZipAndProtectsChangedSources(t *testing.T) {
	h, s, dir := archiveFixture(t)
	archive := filepath.Join(dir, "Adventure_204.zip")
	// Python zipfile with ZIP_DEFLATED, as used for existing saves.
	data, err := base64.StdEncoding.DecodeString(
		"UEsDBBQAAAAIAAAAIQDBXtQ4CgAAAAgAAAARAAAAQWR2ZW50dXJlXzIwNC53bGRLrcgsLsnMSwcAUEsDBBQA" +
			"AAAIAAAAIQCs0fA/CAAAAAYAAAAkAAAAQmFja3Vwcy8yMDI2LTEyLTE5LUFkdmVudHVyZV8yMDQuemlwS0pM" +
			"zi4tAABQSwECFAMUAAAACAAAACEAwV7UOAoAAAAIAAAAEQAAAAAAAAAAAAAAgIEAAAAAQWR2ZW50dXJlXzIw" +
			"NC53bGRQSwECFAMUAAAACAAAACEArNHwPwgAAAAGAAAAJAAAAAAAAAAAAAAAgIE5AAAAQmFja3Vwcy8yMDI2" +
			"LTEyLTE5LUFkdmVudHVyZV8yMDQuemlwUEsFBgAAAAACAAIAkQAAAIMAAAAAAA==")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.WorldDir, "Backups"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.WorldDir, "Backups", "2026-12-19-Adventure_204.zip"), []byte("backup"), 0600); err != nil {
		t.Fatal(err)
	}
	instance := h.servers[s.ID]
	files, err := instance.archiveWorlds(t.Context(), "New")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.WorldDir, "Adventure_204.wld")
	if err := os.WriteFile(path+".tmp", []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		t.Fatal(err)
	}
	if err := files.cleanup(t.Context()); err == nil {
		t.Fatal("removed a changed source")
	}
	if _, err := instance.archiveWorlds(t.Context(), "New"); err == nil {
		t.Fatal("accepted a different save of the same size")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "modified" {
		t.Fatal(data, err)
	}
}

func TestArchiveRejectsSymlinks(t *testing.T) {
	h, s, dir := archiveFixture(t)
	instance := h.servers[s.ID]
	for _, path := range []string{filepath.Join(s.WorldDir, "Adventure_204.twld"), filepath.Join(s.WorldDir, "Backups"), filepath.Join(dir, "Adventure_204.zip")} {
		if err := os.Symlink(filepath.Join(s.WorldDir, "Adventure_204.wld"), path); err != nil {
			t.Skip(err)
		}
		if _, err := instance.archiveWorlds(t.Context(), "New"); err == nil {
			t.Fatalf("accepted symlink %q", path)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestArchiveIsOptInForAdventureOnly(t *testing.T) {
	h, s, _ := archiveFixture(t)
	if h.servers["duels-1"].archiveDir() != "" {
		t.Fatal("Duels opted into Adventure archiving")
	}
	h.config.WorldArchive = ""
	before := require(t, h, s.request("read", Status{}))
	require(t, h, adventureRequest(s, before, "Adventure_205"))
	h.jobs.Wait()
	after := require(t, h, s.request("read", Status{}))
	if after.Problem != "" || len(after.Worlds) != 2 || after.Selected == before.Selected {
		t.Fatal(after)
	}
}

type cancelArchiveWriter struct {
	cancel context.CancelFunc
}

func (w cancelArchiveWriter) Write(b []byte) (int, error) {
	w.cancel()
	return len(b), nil
}

func TestArchiveCancellationAndLateCollision(t *testing.T) {
	h, s, dir := archiveFixture(t)
	path := filepath.Join(s.WorldDir, "Adventure_204.wld")
	if err := os.WriteFile(path, make([]byte, 256<<10), 0600); err != nil {
		t.Fatal(err)
	}
	files, err := worldFiles(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := files[0].copyTo(ctx, cancelArchiveWriter{cancel}); !errors.Is(err, context.Canceled) {
		t.Fatalf("copy ignored cancellation: %v", err)
	}
	instance := h.servers[s.ID]
	if _, err := instance.archiveWorlds(ctx, "New"); !errors.Is(err, context.Canceled) {
		t.Fatalf("prepared archive after cancellation: %v", err)
	}
	archives, err := instance.archiveWorlds(t.Context(), "New")
	if err != nil {
		t.Fatal(err)
	}
	defer archives.discard()
	if err := archives.cleanup(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cleanup ignored cancellation: %v", err)
	}
	archive := filepath.Join(dir, "Adventure_204.zip")
	if _, err := os.Stat(archive); !os.IsNotExist(err) {
		t.Fatal("published despite cancellation")
	}
	if err := os.WriteFile(archive, []byte("other backup"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := archives.cleanup(t.Context()); err == nil {
		t.Fatal("ignored concurrent archive publication")
	}
	if b, err := os.ReadFile(archive); err != nil || string(b) != "other backup" || !files[0].unchanged() {
		t.Fatal("lost save or backup", string(b), err)
	}
}

func TestArchiveRejectsUnmigratedSavesBeforeGeneration(t *testing.T) {
	h, s, dir := archiveFixture(t)
	legacy := filepath.Join(s.WorldDir, "PylonWorlds", "world-old")
	if err := os.MkdirAll(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(legacy, "Adventure_203.wld")
	if err := os.WriteFile(path, []byte("legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	before := require(t, h, s.request("read", Status{}))
	if _, err := h.Apply(adventureRequest(s, before, "Adventure_205")); err == nil || !strings.Contains(err.Error(), "PylonWorlds") {
		t.Fatalf("silently skipped legacy saves: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "legacy" {
		t.Fatal(string(b), err)
	}
}

func TestManagedGenerationChecksFormerSaveRoot(t *testing.T) {
	h, s, _ := archiveFixture(t)
	old := filepath.Join(filepath.Dir(s.WorldDir), "save", "Worlds")
	if err := os.MkdirAll(old, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "Old.wld"), []byte("legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	before := require(t, h, s.request("read", Status{}))
	if _, err := h.Apply(adventureRequest(s, before, "Adventure_205")); err == nil || !strings.Contains(err.Error(), "save/Worlds") {
		t.Fatalf("missed old managed save root: %v", err)
	}
	if err := os.Rename(old, old+".safe"); err != nil {
		t.Fatal(err)
	}
	require(t, h, adventureRequest(s, before, "Adventure_205"))
	h.jobs.Wait()
	if after := require(t, h, s.request("read", Status{})); after.Problem != "" || after.Selected == before.Selected {
		t.Fatal(after)
	}
}

func TestArchiveFailureDiscardsEarlierTemporaryFiles(t *testing.T) {
	h, s, dir := archiveFixture(t)
	if err := os.WriteFile(filepath.Join(s.WorldDir, "Z.wld"), []byte("another save"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Z.zip"), []byte("different backup"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.servers[s.ID].archiveWorlds(t.Context(), "New"); err == nil {
		t.Fatal("ignored second archive failure")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != "Z.zip" {
		t.Fatal("left temporary or published archives", entries, err)
	}
	if list, err := worlds(s.WorldDir); err != nil || len(list) != 2 {
		t.Fatal("lost live worlds", list, err)
	}
}

func TestArchiveReturnsAfterStartup(t *testing.T) {
	h, _, dir := archiveFixture(t)
	if err := os.Rename(dir, dir+".offline"); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(h.config)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	stub(restarted)
	other := h.config.Servers[0]
	require(t, restarted, other.request("read", Status{}))
	if err := os.WriteFile(filepath.Join(dir+".offline", "Adventure_999.zip"), []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir+".offline", dir); err != nil {
		t.Fatal(err)
	}
	if status := require(t, restarted, other.request("read", Status{})); status.AdventureFloor != 1000 {
		t.Fatalf("floor after archive came back = %d", status.AdventureFloor)
	}
}
