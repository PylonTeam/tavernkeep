package gamehost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestServersUseTheirGamemodePack(t *testing.T) {
	cfg, h, units, client := deploymentFixture(t)
	var view Deployment
	send := func(code int, action string, files map[string][]byte, fields map[string]string) {
		t.Helper()
		content, body := form(t, action, view.Revision, files, fields)
		next, got, err := client.Deploy(t.Context(), "adventure", "", content, body)
		if got != code || (err == nil) != (code == 200) {
			t.Fatalf("%s expected %d, got %d: %v", action, code, got, err)
		}
		if code == 200 {
			view = next
		}
	}
	dir := filepath.Join(cfg.PackRoot, "adventure")
	check := func(active string) {
		t.Helper()
		if view.Active.ID != active || view.Staged != nil || len(view.Servers) != 2 {
			t.Fatalf("unexpected pack or draft: %+v", view)
		}
		// Includes a server that was added after the import.
		for _, server := range []string{"adventure-1", "adventure-2", "adventure-3"} {
			if id, _, err := assignedPack(cfg.PackRoot, server); err != nil || id != active {
				t.Fatal("wrong pack", server, id, err)
			}
		}
		if runtime.GOOS == "linux" {
			for _, name := range []string{"Mods", "ModConfigs"} {
				if got, err := filepath.EvalSymlinks(filepath.Join(dir, name)); err != nil || got != filepath.Join(releaseDir(dir, active), name) {
					t.Fatal("bad pack link", got, err)
				}
			}
		}
	}
	send(200, "init", map[string][]byte{
		"PvPAdventure.tmod": fixtureMod("PvPAdventure"), "AtlasGen.tmod": fixtureMod("AtlasGen"),
		"AtlasGen_WorldConfig.json": []byte(`{"General":{"WorldWidth":4586,"WorldHeight":1286}}`),
	}, nil)
	base := view.Active.ID
	check(base)
	// A stopped slot can be provisioned before a world is selected.
	if err := PreparePack(cfg, "adventure-1"); err != nil {
		t.Fatal(err)
	}
	if id, err := installedID(filepath.Dir(cfg.Servers[0].WorldDir)); err != nil || id != base {
		t.Fatal("offline preparation did not install the pack")
	}
	send(409, "apply", nil, nil)
	send(200, "stage", map[string][]byte{"Tool.tmod": fixtureMod("Tool")}, nil)
	next := view.Staged.ID
	send(400, "apply", nil, map[string]string{"targets": "adventure-2"})
	for _, removed := range []string{"override", "inherit", "deploy"} {
		send(409, removed, nil, nil)
	}
	h.servers["adventure-2"].pending = true
	send(409, "apply", nil, nil)
	h.servers["adventure-2"].pending = false
	unchanged, err := loadIndex(dir)
	if err != nil || unchanged.Active != base || unchanged.Staged != next ||
		unchanged.Revision != view.Revision || len(unchanged.History) != len(view.History) {
		t.Fatalf("failed apply changed the index: %+v, %v", unchanged, err)
	}
	if runtime.GOOS == "linux" {
		if got, err := filepath.EvalSymlinks(filepath.Join(dir, ".current")); err != nil || got != releaseDir(dir, base) {
			t.Fatalf("failed apply moved the default link: %s, %v", got, err)
		}
	}
	send(200, "apply", nil, nil)
	check(next)
	if !slices.Equal(view.History[0].Targets, []string{"adventure-1", "adventure-2"}) {
		t.Fatal("wrong targets in history", view.History[0])
	}
	if units.operations() != "" {
		t.Fatal("pack changes controlled games", units.operations())
	}

	// Indexes written by older hosts can still list a pack for each server.
	path := filepath.Join(dir, "index.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	index := map[string]any{}
	if err := json.Unmarshal(data, &index); err != nil {
		t.Fatal(err)
	}
	index["assigned"] = map[string]string{"adventure-2": base}
	if data, err = json.Marshal(index); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	check(next)

	if runtime.GOOS == "linux" {
		// On controller restart, restore a stale or interrupted projection.
		if err := os.Remove(filepath.Join(dir, ".current")); err != nil {
			t.Fatal(err)
		}
		h.LinkDefaults()
		check(next)
	}
}
