package gamehost

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"resin/tavernkeep/internal/packs"
)

const releaseAdmin = "76561198000000001"

func TestReleaseInventoryChanges(t *testing.T) {
	dir := t.TempDir()
	from, to := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, m := range []packs.Manifest{
		{ID: from},
		{ID: to, Disabled: []packs.Mod{{Name: "Tool", Version: "1.2"}}, Configs: []string{"Tool_Config.json"}},
	} {
		path := releaseDir(dir, m.ID)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".json", data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := changes(dir, from, to); err != nil || !slices.Equal(got, []string{"Tool 1.2 (disabled)", "Tool_Config.json"}) {
		t.Fatal(got, err)
	}
	if got, err := changes(dir, to, from); err != nil || !slices.Equal(got, []string{"Tool removed", "Tool_Config.json"}) {
		t.Fatal(got, err)
	}
}

func releaseRequest(t *testing.T, client Client, want int, action, revision string, number int, files map[string][]byte) Deployment {
	t.Helper()
	fields := map[string]string{}
	if number != 0 {
		fields["number"] = strconv.Itoa(number)
	}
	actor := releaseAdmin
	if action == "init" {
		actor = ""
	}
	content, body := form(t, action, revision, files, fields)
	view, code, err := client.Deploy(t.Context(), "", actor, content, body)
	if code != want || (err == nil) != (want == 200) {
		t.Fatalf("%s #%d: expected %d, got %d: %v", action, number, want, code, err)
	}
	return view
}

func releaseOverview(t *testing.T, client Client) Deployment {
	t.Helper()
	view, _, err := client.Deploy(t.Context(), "adventure", releaseAdmin, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func twoReleases(t *testing.T, client Client) (Deployment, Deployment) {
	t.Helper()
	base := releaseRequest(t, client, 200, "init", "", 0, map[string][]byte{
		"PvPAdventure.tmod": fixtureMod("PvPAdventure"), "AtlasGen.tmod": fixtureMod("AtlasGen"),
		"AtlasGen_WorldConfig.json": []byte("{}"),
	})
	staged := releaseRequest(t, client, 200, "stage", base.Revision, 0, map[string][]byte{
		"Tool.tmod": fixtureMod("Tool"), "Tool_Options.json": []byte("{}"),
	})
	if base.ReleaseNumber != 1 || staged.ReleaseNumber != 1 || len(staged.Releases) != 1 || staged.Releases[0].Pack.ID != base.Active.ID {
		t.Fatal("draft created or changed a numbered release")
	}
	next := releaseRequest(t, client, 200, "apply", staged.Revision, 0, nil)
	if next.ReleaseNumber != 2 || len(next.Releases) != 2 || next.Releases[0].Pack.ID != next.Active.ID ||
		next.Releases[0].Actor != releaseAdmin || next.Releases[1].Actor != "CLI" || next.Releases[1].Number != 1 {
		t.Fatal(next)
	}
	return base, next
}

func TestRestoreNumberedRelease(t *testing.T) {
	cfg, h, units, client := deploymentFixture(t)
	base, next := twoReleases(t, client)
	s := cfg.Servers[0]
	if err := PreparePack(cfg, s.ID); err != nil {
		t.Fatal(err)
	}
	releaseRequest(t, client, 409, "restore", next.Revision, 2, nil)
	releaseRequest(t, client, 409, "restore", next.Revision, 3, nil)
	releaseRequest(t, client, 409, "restore", base.Revision, 1, nil)
	h.servers[s.ID].pending = true
	releaseRequest(t, client, 409, "restore", next.Revision, 1, nil)
	h.servers[s.ID].pending = false
	draft := releaseRequest(t, client, 200, "stage", next.Revision, 0, map[string][]byte{"Extra.tmod": fixtureMod("Extra")})
	releaseRequest(t, client, 409, "restore", draft.Revision, 1, nil)
	if view := releaseOverview(t, client); view.Revision != draft.Revision || view.Staged == nil || view.ReleaseNumber != 2 {
		t.Fatal("rejected restore changed the draft", view)
	}
	clean := releaseRequest(t, client, 200, "discard", draft.Revision, 0, nil)
	restored := releaseRequest(t, client, 200, "restore", clean.Revision, 1, nil)
	r := restored.Releases[0]
	if restored.ReleaseNumber != 3 || restored.Active.ID != base.Active.ID || restored.Staged != nil ||
		r.Number != 3 || r.At == 0 || r.Actor != releaseAdmin || r.RestoredFrom != 1 || r.Pack.ID != base.Active.ID ||
		!slices.Equal(r.Files, []string{"Tool off", "Tool_Options.json"}) || restored.History[0].Action != "restore" || restored.History[0].Number != 3 {
		t.Fatal(restored)
	}
	if installed := restored.Servers[0].Installed; installed == nil || installed.ID != next.Active.ID || units.operations() != "" {
		t.Fatal("restore changed an installed pack or controlled a server")
	}
	// A past assignment with the same content is still a distinct release.
	again := releaseRequest(t, client, 200, "restore", restored.Revision, 1, nil)
	if again.ReleaseNumber != 4 || again.Releases[0].Files == nil || len(again.Releases[0].Files) != 0 ||
		again.Releases[0].RestoredFrom != 1 || again.Active.ID != restored.Active.ID || again.Revision == restored.Revision {
		t.Fatal(again)
	}
	if id, _, err := assignedPack(cfg.PackRoot, s.ID); err != nil || id != base.Active.ID {
		t.Fatal("wrong next launch pack", id, err)
	}
	if current := releaseOverview(t, client); current.ReleaseNumber != 4 || len(current.Releases) != 4 {
		t.Fatal("numbering was not persisted", current)
	}
}

func TestRestoreInstallsExactPackOnNextLaunch(t *testing.T) {
	cfg, _, units, client := deploymentFixture(t)
	base, next := twoReleases(t, client)
	one, two := cfg.Servers[0], cfg.Servers[1]
	save := filepath.Dir(one.WorldDir)
	if err := os.Mkdir(filepath.Join(save, "Players"), 0700); err != nil {
		t.Fatal(err)
	}
	files := []string{"Players/test.plr", "Worlds/Adventure_203.wld", "Worlds/Adventure_203.twld"}
	for _, file := range files {
		if err := os.WriteFile(filepath.Join(save, file), []byte(file), 0600); err != nil {
			t.Fatal(err)
		}
	}
	prepare := func(s Server) {
		t.Helper()
		if err := PreparePack(cfg, s.ID); err != nil {
			t.Fatal(err)
		}
	}
	check := func(s Server, id string) {
		t.Helper()
		// Linux slots link immutable mods, but copy enabled.json and configs.
		dir := releaseDir(filepath.Join(cfg.PackRoot, "adventure"), id)
		for _, sub := range []string{"Mods", "ModConfigs"} {
			entries, err := os.ReadDir(filepath.Join(dir, sub))
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				path := filepath.Join(sub, entry.Name())
				want, err := os.ReadFile(filepath.Join(dir, path))
				if err != nil {
					t.Fatal(err)
				}
				if got, err := os.ReadFile(filepath.Join(filepath.Dir(s.WorldDir), path)); err != nil || !bytes.Equal(got, want) {
					t.Fatalf("%s: unexpected %s: %v", s.ID, path, err)
				}
			}
		}
	}
	prepare(one)
	prepare(two)
	local := filepath.Join(save, "ModConfigs", "Tool_Local.json")
	if err := os.WriteFile(local, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	rollback := releaseRequest(t, client, 200, "restore", next.Revision, 1, nil)
	check(one, next.Active.ID)
	const settings = `{"local":true}`
	if err := os.WriteFile(filepath.Join(save, "ModConfigs", "Tool_Options.json"), []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	prepare(one)
	check(one, base.Active.ID)
	check(two, next.Active.ID)
	for _, path := range []string{"Mods/Tool.tmod", "ModConfigs/Tool_Options.json"} {
		if _, err := os.Lstat(filepath.Join(save, path)); !os.IsNotExist(err) {
			t.Fatalf("left a file from release #2: %s (%v)", path, err)
		}
	}
	backups, err := filepath.Glob(filepath.Join(save, ".pylon-backups", "*", "ModConfigs", "Tool_Options.json"))
	if err != nil || len(backups) != 1 {
		t.Fatal(backups, err)
	}
	if data, err := os.ReadFile(backups[0]); err != nil || string(data) != settings {
		t.Fatal("local settings were not backed up", err)
	}
	forward := releaseRequest(t, client, 200, "restore", rollback.Revision, 2, nil)
	if forward.ReleaseNumber != 4 || forward.Releases[0].RestoredFrom != 2 || units.operations() != "" {
		t.Fatal("restoring forward changed numbering or controlled a server")
	}
	check(one, base.Active.ID)
	prepare(one)
	check(one, next.Active.ID)
	if data, err := os.ReadFile(local); err != nil || string(data) != "{}" {
		t.Fatal("unmanaged config changed", err)
	}
	for _, file := range files {
		if data, err := os.ReadFile(filepath.Join(save, file)); err != nil || string(data) != file {
			t.Fatalf("restore changed %s: %v", file, err)
		}
	}
}

func TestUnavailableReleaseCannotReplaceActive(t *testing.T) {
	cfg, _, _, client := deploymentFixture(t)
	base, next := twoReleases(t, client)
	dir := filepath.Join(cfg.PackRoot, "adventure")
	old := releaseDir(dir, base.Active.ID)
	reject := func() {
		t.Helper()
		releaseRequest(t, client, 409, "restore", next.Revision, 1, nil)
		view := releaseOverview(t, client)
		if view.Revision != next.Revision || view.ReleaseNumber != 2 || view.Active.ID != next.Active.ID {
			t.Fatal("failed restore mutated the index", view)
		}
	}
	if err := os.WriteFile(filepath.Join(old, "ModConfigs", "AtlasGen_WorldConfig.json"), []byte("{ }"), 0600); err != nil {
		t.Fatal(err)
	}
	reject()
	if err := os.Rename(old, old+".offline"); err != nil {
		t.Fatal(err)
	}
	reject()
	if view := releaseOverview(t, client); len(view.Releases) != 1 || view.Releases[0].Number != 2 {
		t.Fatal("missing release renumbered or still offered", view)
	}
	if err := os.Rename(old+".offline", old); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old+".json", []byte("bad manifest"), 0600); err != nil {
		t.Fatal(err)
	}
	reject()
	idx, err := loadIndex(dir)
	if err != nil {
		t.Fatal(err)
	}
	idx.Releases[1].Number = 2
	writeIndex(t, dir, idx)
	if _, code, err := client.Deploy(t.Context(), "adventure", "", "", nil); err == nil || code != 503 {
		t.Fatal("accepted inconsistent numbered index", code, err)
	}
	if id, _, err := assignedPack(cfg.PackRoot, cfg.Servers[0].ID); err != nil || id != next.Active.ID {
		t.Fatal("a damaged history interrupted the active assignment", id, err)
	}
}

func writeIndex(t *testing.T, dir string, index any) {
	t.Helper()
	data, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyReleaseAssignments(t *testing.T) {
	cfg, h, _, client := deploymentFixture(t)
	base, next := twoReleases(t, client)
	dir := filepath.Join(cfg.PackRoot, "adventure")
	for _, audit := range []bool{false, true} {
		history := []Audit{
			{Result: "staged", Release: base.Active.ID},
			{Result: "assigned", Release: next.Active.ID, At: 123, Actor: "CLI"},
			{Result: "assigned", Release: strings.Repeat("a", 64)},
			{Result: "assigned", Release: "invalid"},
		}
		legacy := map[string]any{"active": next.Active.ID, "revision": "legacy"}
		if audit {
			history = append(history, Audit{Result: "assigned", Release: base.Active.ID, At: 100, Actor: releaseAdmin})
		} else {
			legacy["recentAssignments"] = []string{next.Active.ID, base.Active.ID, strings.Repeat("b", 64)}
		}
		legacy["history"] = history
		writeIndex(t, dir, legacy)
		h.LinkDefaults()
		view := releaseOverview(t, client)
		if view.ReleaseNumber != 2 || len(view.Releases) != 2 || view.Releases[0].Pack.ID != next.Active.ID ||
			view.Releases[0].At != 123 || view.Releases[1].Pack.ID != base.Active.ID || view.Releases[1].Files == nil ||
			(view.Releases[1].Actor == releaseAdmin) != audit || view.Revision != "legacy" {
			t.Fatal(view)
		}
		idx, err := loadIndex(dir)
		if err != nil || idx.RecentAssignments != nil || len(idx.Releases) != 2 || len(idx.History) != len(history) {
			t.Fatal("migration lost audit events or left numbering transient", idx, err)
		}
	}
	view := releaseRequest(t, client, 200, "restore", "legacy", 1, nil)
	if view.ReleaseNumber != 3 || view.Active.ID != base.Active.ID {
		t.Fatal("could not restore migrated release", view)
	}
}
