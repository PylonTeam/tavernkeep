package gamehost

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"resin/tavernkeep/internal/packs"
	"resin/tavernkeep/internal/worldgen"
)

func TestAdventureNeedsAssignmentForGenerationOnly(t *testing.T) {
	cfg, managed, units, _ := deploymentFixture(t)
	adventure, duels := cfg.Servers[1], cfg.Servers[2]
	st := require(t, managed, adventure.request("read", Status{}))
	if st.CanGenerate || st.GenerationOnly || st.Problem != errUnseeded.Error() || len(st.Worlds) != 1 {
		t.Fatal(st)
	}
	if _, err := managed.Apply(adventure.request("start", st)); err != errUnseeded || units.operations() != "" {
		t.Fatalf("managed start without a pack: %v, %s", err, units.operations())
	}
	cfg.PackRoot = ""
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	stub(h)
	st = require(t, h, adventure.request("read", Status{}))
	if st.CanGenerate || len(st.Worlds) != 1 || !st.GenerationOnly || st.Problem == "" {
		t.Fatal(st)
	}
	selectWorld := adventure.request("select", st)
	selectWorld.World = st.Worlds[0].ID
	st = require(t, h, selectWorld)
	for _, size := range []string{"small", "atlas"} {
		r := adventure.request("generate", st)
		r.Options = &worldgen.Options{Name: "Adventure_205", Size: size, Difficulty: "classic", Evil: "random"}
		if _, err := h.Apply(r); err == nil {
			t.Fatalf("unassigned Adventure accepted %s generation", size)
		}
	}
	if st := require(t, h, duels.request("read", Status{})); !st.CanGenerate || st.Atlas != nil {
		t.Fatalf("unmanaged Duels lost vanilla generation: %+v", st)
	}
	if err := os.Rename(adventure.WorldDir, adventure.WorldDir+".offline"); err != nil {
		t.Fatal(err)
	}
	if st := require(t, h, adventure.request("read", Status{})); st.GenerationOnly || !strings.Contains(st.Problem, "world directory") {
		t.Fatalf("missing save directory masked by generation warning: %+v", st)
	}
}

func TestInvalidAdventureSettingsBlockGenerationOnly(t *testing.T) {
	for _, tc := range []struct{ settings, problem string }{
		{`{"Snow":{"MinimumSnowHeightExtension":250,"MaximumSnowHeightExtension":50}}`, "minimum snow"},
		{`{"General":{"RemoveDungeon":true,"UniqueDungeonChestItems":true}}`, "unique dungeon"},
	} {
		t.Run(tc.problem, func(t *testing.T) {
			cfg, h, fake, client := deploymentFixture(t)
			server := cfg.Servers[1] // Has an existing world.
			content, body := form(t, "init", "", map[string][]byte{
				"AtlasGen.tmod":             fixtureMod("AtlasGen"),
				"PvPAdventure.tmod":         fixtureMod("PvPAdventure"),
				"AtlasGen_WorldConfig.json": []byte(tc.settings),
			}, nil)
			if _, _, err := client.Deploy(t.Context(), "adventure", "", content, body); err != nil {
				t.Fatal(err)
			}
			st := require(t, h, server.request("read", Status{}))
			if st.CanGenerate || !st.GenerationOnly || !strings.Contains(st.Problem, tc.problem) || len(st.Worlds) != 1 {
				t.Fatal(st)
			}
			r := server.request("generate", st)
			r.Options = &worldgen.Options{Name: "Adventure_205", Size: "atlas", Difficulty: "classic", Evil: "random"}
			if _, err := h.Apply(r); err == nil || err.Error() != st.Problem {
				t.Fatalf("expected %q before starting generation, got %v", st.Problem, err)
			}
			selectWorld := server.request("select", st)
			selectWorld.World = st.Worlds[0].ID
			st = require(t, h, selectWorld)
			require(t, h, server.request("start", st))
			if fake.operations() != "start" {
				t.Fatal("could not start the existing world")
			}
		})
	}
}

func TestAdventureGenerationKeepsFullHostingPack(t *testing.T) {
	cfg, h, _, client := deploymentFixture(t)
	server := cfg.Servers[0]
	content, body := form(t, "init", "", map[string][]byte{
		"AtlasGen.tmod":                  fixtureMod("AtlasGen"),
		"PvPAdventure.tmod":              fixtureMod("PvPAdventure"),
		"PvPAdventure_ServerConfig.json": []byte(`{"Gameplay":true}`),
		"AtlasGen_WorldConfig.json":      []byte(`{"General":{"WorldWidth":4586,"WorldHeight":1286},"AdventureTerrain":{"RemoveKegs":true}}`),
	}, nil)
	view, _, err := client.Deploy(t.Context(), "adventure", "", content, body)
	if err != nil {
		t.Fatal(err)
	}
	release := releaseDir(filepath.Join(cfg.PackRoot, "adventure"), view.Active.ID)
	st := require(t, h, server.request("read", Status{}))
	if !st.CanGenerate || st.Atlas == nil || *st.Atlas != (Dimensions{4586, 1286}) {
		t.Fatal(st)
	}

	// Stub only the dedicated-server menu. Supply the world header read by
	// installAssigned so the selected world's dimensions are checked on launch.
	var source string
	h.generate = func(_ context.Context, dir string, o worldgen.Options, _ worldgen.Host, pack string, _ func(worldgen.Progress)) error {
		source = pack
		header := make([]byte, 512)
		binary.LittleEndian.PutUint32(header, 279)
		copy(header[4:], "relogic\x02")
		binary.LittleEndian.PutUint16(header[24:], 11)
		binary.LittleEndian.PutUint32(header[26:], 159)
		for i := range 10 {
			binary.LittleEndian.PutUint32(header[30+4*i:], uint32(400+i))
		}
		header[159] = byte(len(o.Name))
		copy(header[160:], o.Name)
		dimensions := header[160+len(o.Name)+1+44:] // empty seed, world ID and bounds
		binary.LittleEndian.PutUint32(dimensions, 1286)
		binary.LittleEndian.PutUint32(dimensions[4:], 4586)
		if err := os.WriteFile(filepath.Join(dir, o.Name+".wld"), header, 0600); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, o.Name+".twld"), []byte("sidecar"), 0600)
	}
	r := server.request("generate", st)
	r.Options = &worldgen.Options{Name: "Adventure_205", Size: "atlas", Difficulty: "classic", Evil: "corruption"}
	require(t, h, r)
	h.jobs.Wait()
	next := require(t, h, server.request("read", Status{}))
	if source != release || next.Problem != "" || len(next.Worlds) != 1 || next.Selected != next.Worlds[0].ID {
		t.Fatalf("generation used %q, status %+v", source, next)
	}
	if err := PreparePack(cfg, server.ID); err != nil {
		t.Fatal(err)
	}
	if err := packs.Verify(release, view.Active.ID); err != nil {
		t.Fatal(err)
	}
	// Linux shares the verified binaries. Saves also contain writable files.
	for _, file := range []string{"Mods/enabled.json", "Mods/AtlasGen.tmod", "Mods/PvPAdventure.tmod",
		"ModConfigs/AtlasGen_WorldConfig.json", "ModConfigs/PvPAdventure_ServerConfig.json"} {
		want, err := os.ReadFile(filepath.Join(release, file))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(filepath.Join(filepath.Dir(server.WorldDir), file)); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("gameplay file %s differs from release: %v", file, err)
		}
	}

	// Even a gameplay-only file must pass validation before generating.
	if err := os.WriteFile(filepath.Join(release, "Mods", "PvPAdventure.tmod"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	source = ""
	r.Options.Name = "Adventure_206"
	r.Revision = next.Revision
	require(t, h, r)
	h.jobs.Wait()
	failed := require(t, h, server.request("read", Status{}))
	if source != "" || failed.Problem == "" || failed.Selected != next.Selected || len(failed.Worlds) != 1 {
		t.Fatalf("corrupt package reached world generation: %+v", failed)
	}
}
