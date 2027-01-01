package packs

import (
	"bytes"
	"compress/flate"
	"crypto/sha1"
	"encoding/binary"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func put(t *testing.T, dir, path string, body []byte) {
	t.Helper()
	p := filepath.Join(dir, path)
	if err := os.MkdirAll(filepath.Dir(p), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, body, 0640); err != nil {
		t.Fatal(err)
	}
}

func fields(values ...string) []byte {
	var out []byte
	for _, s := range values {
		out = binary.AppendUvarint(out, uint64(len(s)))
		out = append(out, s...)
	}
	return out
}

func fixture(name, v string, props ...string) []byte {
	body := fields(name, v)
	info := append(fields("version", v), fields(props...)...)
	info = append(info, 0)
	var compressed bytes.Buffer
	writer, _ := flate.NewWriter(&compressed, flate.DefaultCompression)
	writer.Write(info)
	writer.Close()
	stored := info
	if compressed.Len() < len(info) {
		stored = compressed.Bytes()
	}
	body = binary.LittleEndian.AppendUint32(body, 1)
	body = append(body, fields("Info")...)
	body = binary.LittleEndian.AppendUint32(body, uint32(len(info)))
	body = binary.LittleEndian.AppendUint32(body, uint32(len(stored)))
	body = append(body, stored...)
	hash := sha1.Sum(body)
	header := append([]byte("TMOD"), fields("2026.10.3.1")...)
	header = append(header, hash[:]...)
	header = append(header, make([]byte, 256)...)
	header = binary.LittleEndian.AppendUint32(header, uint32(len(body)))
	return append(header, body...)
}

func baseSave(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	put(t, base, enabled, []byte(`["Pylon"]`))
	put(t, base, "Mods/Pylon.tmod", fixture("Pylon", "1.4.9"))
	return base
}

func TestStageInstall(t *testing.T) {
	save, uploads, stage := baseSave(t), t.TempDir(), t.TempDir()
	const config = "Pylon_ServerConfig.json"
	put(t, save, "ModConfigs/"+config, []byte("{}"))
	old, err := Stage(save, "", t.TempDir(), Edit{})
	if err != nil {
		t.Fatal(err)
	}
	put(t, uploads, config, []byte(`{"settings":[{"speed":1.5,"log":true}]}`))
	put(t, uploads, "Pylon.tmod", fixture("Pylon", "1.4.9", "author", "new build"))
	put(t, uploads, "Match.tmod", fixture("Match", "2.1", "modReferences", "Pylon@1.4.8", "", "weakReferences", "Extras", "", "description", strings.Repeat("x", 1000)))
	m, err := Stage(save, uploads, stage, Edit{})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.ID) != 64 || m.ID == old.ID || len(m.Mods) != 2 || m.Mods[1].Name != "Pylon" || m.Mods[1].Hash == old.Mods[0].Hash || !reflect.DeepEqual(m.Configs, []string{config}) {
		t.Fatal(m)
	}
	for _, k := range []string{"Mods/Unused.tmod", "ModConfigs/Unused_Config.json", "ModConfigs/AtlasGen.tmod", "Worlds/foo.wld"} {
		if _, err := os.Stat(filepath.Join(stage, k)); !os.IsNotExist(err) {
			t.Fatal(k, "copied to stage")
		}
	}
	check := func(dir string, want Manifest) {
		t.Helper()
		if got, _, err := snapshot(dir, "", Edit{}); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("manifest %v, %v", got, err)
		}
	}
	check(save, old)
	check(stage, m)
	// Only the target slot has unrelated files.
	put(t, save, "Mods/Unused.tmod", []byte("excluded"))
	put(t, save, "ModConfigs/AtlasGen.tmod", []byte("misplaced"))
	put(t, save, "ModConfigs/Unused_Config.json", []byte("legacy"))
	put(t, save, "Worlds/foo.wld", []byte("world"))
	backup := filepath.Join(t.TempDir(), "prior")
	if err := InstallVerified(stage, save, backup, m.ID, ""); err != nil {
		t.Fatal(err)
	}
	check(backup, old)
	checkFile(t, save, "Mods/Unused.tmod", []byte("excluded"))
	checkFile(t, save, "ModConfigs/AtlasGen.tmod", []byte("misplaced"))
	for _, name := range []string{enabled, "Mods/Pylon.tmod", "Mods/Match.tmod", "ModConfigs/" + config} {
		want, err := os.ReadFile(filepath.Join(stage, name))
		if err != nil {
			t.Fatal(err)
		}
		checkFile(t, save, name, want)
	}
	if err := InstallVerified(stage, save, backup+"2", m.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(backup + "2"); !os.IsNotExist(err) {
		t.Fatal("created backup despite no changes")
	}
	if data, err := os.ReadFile(filepath.Join(save, "ModConfigs/Unused_Config.json")); err != nil || string(data) != "legacy" {
		t.Fatal("unrelated config changed")
	}
	if data, err := os.ReadFile(filepath.Join(save, "Worlds/foo.wld")); err != nil || string(data) != "world" {
		t.Fatal("world changed")
	}
}

func TestDependencyVersions(t *testing.T) {
	for _, test := range []struct {
		ref         string
		weak, valid bool
	}{
		{"Pylon", false, true}, {"Pylon@1.4.9", false, true}, {"Pylon@1.4.10", false, false}, {"Pylon@1.4.9.0", false, false},
		{"Pylon@0.9", false, false}, {"Pylon@v1", false, false}, {"Pylon@2.0", true, false}, {"Missing", false, false}, {"Missing@2.0", true, true},
	} {
		key := "modReferences"
		if test.weak {
			key = "weakReferences"
		}
		dir := t.TempDir()
		put(t, dir, "Game.tmod", fixture("Game", "2.0", key, test.ref, ""))
		_, err := Stage(baseSave(t), dir, t.TempDir(), Edit{})
		if (err == nil) != test.valid {
			t.Errorf("%s %s got %v", key, test.ref, err)
		}
	}
}

func TestDisabledModsSurviveStagingAndInstallation(t *testing.T) {
	const cfg = "Tool_Options.json"
	const raw = "{\n  \"id\": 9007199254740993\n}\n"
	base, uploads := baseSave(t), t.TempDir()
	put(t, uploads, "Tool.tmod", fixture("Tool", "1.0", "modReferences", "Pylon@1.4", "", "weakReferences", "Zed", ""))
	put(t, uploads, "Zed.tmod", fixture("Zed", "1.0"))
	put(t, uploads, cfg, []byte("\ufeff"+raw))
	dir := t.TempDir()
	initial, err := Stage(base, uploads, dir, Edit{})
	if err != nil || len(initial.Mods) != 3 || !reflect.DeepEqual(initial.Mods[0].RequiredBy, []string{"Tool"}) || len(initial.Mods[2].RequiredBy) != 0 {
		t.Fatal(initial, err)
	}
	for _, selection := range []Toggle{{"Pylon", false}, {"Missing", true}, {"Tool", true}} {
		if _, err := Stage(dir, "", t.TempDir(), Edit{Toggle: &selection}); err == nil {
			t.Fatal("accepted invalid toggle", selection)
		}
	}
	stage := func(upload string, selection *Toggle) Manifest {
		t.Helper()
		dest := t.TempDir()
		m, err := Stage(dir, upload, dest, Edit{Toggle: selection})
		if err != nil {
			t.Fatal(err)
		}
		if err = Verify(dest, m.ID); err != nil {
			t.Fatal(err)
		}
		dir = dest
		return m
	}
	off := stage("", &Toggle{"Tool", false})
	if off.ID == initial.ID || len(off.Mods) != 2 || len(off.Disabled) != 1 || off.Disabled[0].Name != "Tool" ||
		len(off.Mods[0].RequiredBy) != 0 || !reflect.DeepEqual(off.Configs, []string{cfg}) {
		t.Fatal(off)
	}
	if text, err := Config(dir, off.ID, cfg); err != nil || text != raw {
		t.Fatal("config did not preserve original text", text, err)
	}
	for _, name := range []string{"../" + cfg, "Tool.tmod", "enabled.json", "Tool_Missing.json"} {
		if _, err := Config(dir, off.ID, name); err == nil {
			t.Fatal("read non-config", name)
		}
	}
	if on := stage("", &Toggle{"Tool", true}); !reflect.DeepEqual(on, initial) {
		t.Fatal("toggle round trip changed the release", on)
	}
	stage("", &Toggle{"Tool", false})
	stage("", &Toggle{"Pylon", false})
	uploads = t.TempDir()
	put(t, uploads, "Tool.tmod", fixture("Tool", "2.0", "modReferences", "Pylon@1.4", ""))
	put(t, uploads, cfg, []byte(`{"changed":true}`))
	put(t, uploads, "New.tmod", fixture("New", "1.0"))
	changed := stage(uploads, nil)
	if len(changed.Disabled) != 2 || changed.Disabled[1].Version != "2.0" || len(changed.Mods) != 2 || changed.Mods[0].Name != "New" {
		t.Fatal(changed)
	}
	if _, err := Stage(dir, "", t.TempDir(), Edit{Toggle: &Toggle{"Tool", true}}); err == nil || !strings.Contains(err.Error(), "requires Pylon") {
		t.Fatal("missing dependency was accepted", err)
	}
	save := t.TempDir()
	if err := InstallVerified(dir, save, t.TempDir(), changed.ID, ""); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		enabled: `["Zed","New"]`, "ModConfigs/" + cfg: `{"changed":true}`,
		"Mods/Tool.tmod": string(fixture("Tool", "2.0", "modReferences", "Pylon@1.4", "")),
	} {
		if data, err := os.ReadFile(filepath.Join(save, name)); err != nil || string(data) != want {
			t.Fatal("incorrect installed file", name, err)
		}
	}
	disabledDir := dir
	stage("", &Toggle{"Pylon", true})
	restored := stage("", &Toggle{"Tool", true})
	if len(restored.Disabled) != 0 || len(restored.Mods) != 4 || restored.Mods[2].Version != "2.0" {
		t.Fatal(restored)
	}
	put(t, disabledDir, "Mods/Tool.tmod", fixture("Tool", "2.1"))
	if Verify(disabledDir, changed.ID) == nil {
		t.Fatal("modified disabled mod passed integrity check")
	}
	if _, err := Config(disabledDir, changed.ID, cfg); err == nil {
		t.Fatal("read config from a modified release")
	}
}

func TestRestoreLegacyEnabledList(t *testing.T) {
	save, active := baseSave(t), t.TempDir()
	put(t, save, enabled, []byte("\ufeff[ \"Tool\",\n  \"Pylon\" ]\r\n"))
	put(t, save, "Mods/Tool.tmod", fixture("Tool", "1.0"))
	original, err := Stage(save, "", active, Edit{})
	if err != nil {
		t.Fatal(err)
	}
	draft := t.TempDir()
	if _, err := Stage(active, "", draft, Edit{Toggle: &Toggle{"Tool", false}}); err != nil {
		t.Fatal(err)
	}
	restore := Edit{ActiveDir: active, Toggle: &Toggle{"Tool", true}}
	reverted, err := Stage(draft, "", t.TempDir(), restore)
	if err != nil || reverted.ID != original.ID {
		t.Fatal("legacy formatting changed", err)
	}
	uploads, changed := t.TempDir(), t.TempDir()
	put(t, uploads, "Tool_Options.json", []byte(`{"changed":true}`))
	if _, err := Stage(draft, uploads, changed, Edit{ActiveDir: active}); err != nil {
		t.Fatal(err)
	}
	edited, err := Stage(changed, "", t.TempDir(), restore)
	if err != nil || edited.ID == original.ID || len(edited.Configs) != 1 {
		t.Fatal("lost unrelated config edits", err)
	}
}

func TestStageOverlay(t *testing.T) {
	base := baseSave(t)
	list := []byte("[ \"Pylon\" ]\n")
	put(t, base, enabled, list)
	const name = "Pylon_Server.json"
	put(t, base, "ModConfigs/"+name, []byte("{}"))
	for key, data := range map[string][]byte{
		"pylon.tmod":          fixture("pylon", "1.0"),
		"Pylon_server.json":   []byte("{}"),
		"Unknown_Server.json": []byte("{}"),
	} {
		upload := t.TempDir()
		put(t, upload, key, data)
		if _, err := Stage(base, upload, t.TempDir(), Edit{}); err == nil {
			t.Errorf("accepted %s", key)
		}
	}

	upload, dest := t.TempDir(), t.TempDir()
	raw := []byte("\xef\xbb\xbf{ \"value\": 9007199254740993 }\n")
	put(t, upload, name, raw)
	m, err := Stage(base, upload, dest, Edit{})
	if err != nil {
		t.Fatal(err)
	}
	// Existing release IDs include the exact list, config bytes and sorted paths.
	if m.ID != "af1b0b3edb934d50869e6d5750540f795ecff0dbb6a857b38127f1e05c93a8a2" {
		t.Fatalf("release ID changed: %s", m.ID)
	}

	checkFile(t, dest, enabled, list)
	checkFile(t, dest, "ModConfigs/"+name, raw)
	if again, err := Stage(dest, "", t.TempDir(), Edit{}); err != nil || !reflect.DeepEqual(again, m) {
		t.Fatalf("rebuilding the same files changed the manifest: %v, %v", again, err)
	}
}

func TestRejectInvalidUploads(t *testing.T) {
	for _, key := range []string{"", "enabled.json", "Pylon.dll", "Pylon.json", ".x.tmod", "../x.tmod", "a/b.tmod", "A\\b.tmod", "x.tmod.json", "x+.tmod", "foo.tmod\x00"} {
		if ValidUpload(key) {
			t.Errorf("accepted %q", key)
		}
	}
	for _, s := range []string{"", "[]", "null", "{", `{"x":1,"x":2}`, `{"x":[{"k":true,"k":false}]}`, `{}{}`, `{"data":"` + strings.Repeat("x", 1<<20) + `"}`} {
		dir := t.TempDir()
		put(t, dir, "Pylon_ServerConfig.json", []byte(s))
		if _, err := Stage(baseSave(t), dir, t.TempDir(), Edit{}); err == nil {
			t.Fatal("accepted invalid JSON")
		}
	}
	bad := fixture("Pylon", "1.4.9")
	bad[len(bad)-1] ^= 1
	for _, b := range [][]byte{bad, bad[:10], bad[:300], fixture("Different", "1.0"), fixture("Pylon", "1.0", "badKey"), fixture("Pylon", "not-a-version")} {
		dir := t.TempDir()
		put(t, dir, "Pylon.tmod", b)
		if _, err := Stage(baseSave(t), dir, t.TempDir(), Edit{}); err == nil {
			t.Fatal("accepted invalid mod")
		}
	}
	for _, s := range []string{`["Pylon","Pylon"]`, `["../Pylon"]`, `["Missing"]`, `[]`} {
		dir := baseSave(t)
		put(t, dir, enabled, []byte(s))
		if _, _, err := snapshot(dir, "", Edit{}); err == nil {
			t.Fatal("accepted", s)
		}
	}
}

func TestInstallRequiresBackup(t *testing.T) {
	base, uploads, stage := baseSave(t), t.TempDir(), t.TempDir()
	before, _, _ := snapshot(base, "", Edit{})
	put(t, uploads, "Pylon.tmod", fixture("Pylon", "2.0"))
	m, err := Stage(base, uploads, stage, Edit{})
	if err != nil {
		t.Fatal(err)
	}
	existing := t.TempDir()
	put(t, existing, "keep", nil)
	if err := InstallVerified(stage, base, existing, m.ID, ""); err == nil {
		t.Fatal("overwriting existing backup")
	}
	if m, _, err := snapshot(base, "", Edit{}); err != nil || m.ID != before.ID {
		t.Fatal("changed files despite backup failure")
	}
}

func TestOnlyVerifiedContentsReachGame(t *testing.T) {
	for _, file := range []string{"Mods/Other.tmod", "ModConfigs/Other_Config.json", "ModConfigs/Pylon_Config.json", "Mods/Pylon.tmod"} {
		stage, save := t.TempDir(), baseSave(t)
		m, err := Stage(save, "", stage, Edit{})
		if err != nil {
			t.Fatal(err)
		}
		if err = Verify(stage, m.ID); err != nil {
			t.Fatal(err)
		}
		data := []byte("{}")
		if file == "Mods/Pylon.tmod" {
			data = fixture("Pylon", "1.4.9", "author", "another build")
		}
		put(t, stage, file, data)
		if Verify(stage, m.ID) == nil || InstallVerified(stage, save, t.TempDir(), m.ID, "") == nil {
			t.Fatal("unapproved file", file)
		}
		got, _, err := snapshot(save, "", Edit{})
		if err != nil || got.ID != m.ID {
			t.Fatal("install changed the save before verification")
		}
	}
}

func TestBrokenMetadata(t *testing.T) {
	for _, meta := range [][]byte{
		{0x80}, fields("version", "1.0"), fields("version", "1.0", "modReferences", "Pylon", ""),
		fields("version", "1.0", "version", "1.0", ""), fields("version", "2.0", ""),
		fields("version", "1.0", "side"), fields("version", "1.0", "modReferences", "Test", "", ""),
	} {
		if _, err := references(meta, Mod{Name: "Test", Version: "1.0"}, "2026.10.3.1"); err == nil {
			t.Errorf("accepted malformed Info bytes %x", meta)
		}
	}
	for _, name := range []string{"../Info", "a\\b", "notInfo", "Info"} {
		table := binary.LittleEndian.AppendUint32(nil, 1)
		table = append(table, fields(name)...)
		table = binary.LittleEndian.AppendUint32(table, 2)
		table = binary.LittleEndian.AppendUint32(table, 1)
		table = append(table, 0xff)
		if _, err := modInfo(bytes.NewBuffer(table)); err == nil {
			t.Fatal("accepted malformed entry", name)
		}
	}
}

func TestNoLinks(t *testing.T) {
	base, uploads, stage := baseSave(t), t.TempDir(), t.TempDir()
	if err := os.Symlink(filepath.Join(base, "Mods/Pylon.tmod"), filepath.Join(uploads, "Pylon.tmod")); err != nil {
		t.Skip(err)
	}
	if _, err := Stage(base, uploads, stage, Edit{}); err == nil {
		t.Fatal("accepted symlink in uploads")
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(base, "ModConfigs")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := snapshot(base, "", Edit{}); err == nil {
		t.Fatal("accepted symlinked config folder")
	}
}
