package gamehost

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestModeDefaultsAndOverrides(t *testing.T) {
	cfg, h, units, client := deploymentFixture(t)
	var view Deployment
	send := func(code int, action string, files map[string][]byte, targets ...string) {
		t.Helper()
		content, body := form(t, action, view.Revision, files, nil, targets...)
		next, got, err := client.Deploy(t.Context(), "adventure", "", content, body)
		if got != code || (err == nil) != (code == 200) {
			t.Fatalf("%s expected %d, got %d: %v", action, code, got, err)
		}
		if code == 200 {
			view = next
		}
	}
	dir := filepath.Join(cfg.PackRoot, "adventure")
	check := func(active, one, two string) {
		t.Helper()
		if view.Active.ID != active || view.Staged != nil || len(view.Servers) != 2 {
			t.Fatalf("unexpected default or draft: %+v", view)
		}
		for i, want := range []string{one, two} {
			s := view.Servers[i]
			id, _, err := assignedPack(cfg.PackRoot, s.ID)
			if err != nil || id != want || s.Assigned.ID != want || s.Override != (want != active) {
				t.Fatalf("incorrect assignment: %+v, %s %v", s, id, err)
			}
		}
		if id, _, err := assignedPack(cfg.PackRoot, "adventure-3"); err != nil || id != active {
			t.Fatal("new slot did not inherit", id, err)
		}
		if runtime.GOOS == "linux" {
			for _, name := range []string{"Mods", "ModConfigs"} {
				if got, err := filepath.EvalSymlinks(filepath.Join(dir, name)); err != nil || got != filepath.Join(releaseDir(dir, active), name) {
					t.Fatal("bad default link", got, err)
				}
			}
		}
	}
	send(200, "init", map[string][]byte{
		"PvPAdventure.tmod": fixtureMod("PvPAdventure"), "AtlasGen.tmod": fixtureMod("AtlasGen"),
		"AtlasGen_WorldConfig.json": []byte(`{"General":{"WorldWidth":4586,"WorldHeight":1286}}`),
	})
	base := view.Active.ID
	check(base, base, base)
	// A stopped slot can be provisioned before a world is selected.
	if err := PreparePack(cfg, "adventure-1"); err != nil {
		t.Fatal(err)
	}
	if installedID(filepath.Dir(cfg.Servers[0].WorldDir)) != base {
		t.Fatal("offline preparation did not install the assigned pack")
	}
	send(409, "apply", nil)
	send(400, "apply", nil, "adventure-1")
	send(409, "override", nil, "adventure-2")
	send(400, "inherit", nil)
	testMod := map[string][]byte{"Tool.tmod": fixtureMod("Tool")}
	send(200, "stage", testMod)
	testID := view.Staged.ID
	send(409, "inherit", nil, "adventure-2")
	send(409, "override", nil, "duels-1")
	send(200, "override", nil, "adventure-2")
	check(base, base, testID)
	send(200, "stage", map[string][]byte{"Another.tmod": fixtureMod("Another")})
	newID := view.Staged.ID
	h.servers["adventure-1"].pending = true
	send(409, "apply", nil)
	h.servers["adventure-1"].pending = false
	send(200, "apply", nil)
	check(newID, newID, testID)
	if len(view.History[0].Targets) != 1 || view.History[0].Targets[0] != "adventure-1" {
		t.Fatal("wrong targets in history", view.History[0])
	}
	send(200, "inherit", nil, "adventure-2")
	check(newID, newID, newID)
	send(200, "stage", testMod)
	send(200, "override", nil, "adventure-1")
	send(200, "stage", testMod)
	send(200, "apply", nil)
	check(view.Active.ID, view.Active.ID, view.Active.ID)
	if units.operations() != "" {
		t.Fatal("pack changes controlled games", units.operations())
	}
	if runtime.GOOS == "linux" {
		// On controller restart, restore a stale or interrupted projection.
		if err := os.Remove(filepath.Join(dir, ".current")); err != nil {
			t.Fatal(err)
		}
		h.LinkDefaults()
		check(view.Active.ID, view.Active.ID, view.Active.ID)
	}
}
