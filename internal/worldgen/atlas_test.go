package worldgen

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func testPackDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, folder := range []string{"Mods", "ModConfigs"} {
		if err := os.Mkdir(filepath.Join(dir, folder), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestAtlasSize(t *testing.T) {
	pack := testPackDir(t)
	cfg := filepath.Join(pack, "ModConfigs", "AtlasGen_WorldConfig.json")
	if _, _, err := AtlasSize(pack); err == nil {
		t.Fatal("missing config accepted")
	}
	for _, tc := range []struct {
		config        string
		width, height int
	}{
		{"{}", 6400, 1800},
		{"\xef\xbb\xbf" + `{"General":{"WorldWidth":4586,"WorldHeight":1286,"HillCaveCount":3}}`, 4586, 1286},
		{`{"General":{"WorldWidth":3150,"WorldHeight":900}}`, 3150, 900},
		{`{"General":{"WorldWidth":13200,"WorldHeight":3600}}`, 13200, 3600},
		{`{"General":{"WorldWidth":3149}}`, 0, 0},
		{`{"General":{"WorldHeight":3601}}`, 0, 0},
		{`{"General":{"WorldWidth":"4586"}}`, 0, 0},
		{`{"General":null}`, 0, 0},
		{"null", 0, 0},
		{"{", 0, 0},
	} {
		put(t, cfg, tc.config)
		w, h, err := AtlasSize(pack)
		if (err != nil) != (tc.width == 0) || w != tc.width || h != tc.height {
			t.Errorf("%s: got %d × %d, %v", tc.config, w, h, err)
		}
	}
}

func TestSelectedWorldOverridesOnlyLocalDimensions(t *testing.T) {
	p := filepath.Join(t.TempDir(), "existing.wld")
	put(t, p, string(sampleWorld()))
	const input = `{"General":{"WorldWidth":4586,"WorldHeight":1286,"Count":9},"Unrelated":1234567890123456789}`
	b := []byte(input)
	out, err := ForSelectedWorld(p, b)
	if err != nil || string(b) != input || !bytes.Contains(out, []byte("1234567890123456789")) || !bytes.Contains(out, []byte(`"Count": 9`)) {
		t.Fatal(string(out), err)
	}
	if w, h, err := atlasSize(out); err != nil || w != 6400 || h != 1800 {
		t.Fatal(w, h, err)
	}
	if again, err := ForSelectedWorld(p, out); err != nil || !bytes.Equal(again, out) {
		t.Fatal("unnecessary config rewrite")
	}
	put(t, p, "partial")
	if _, err := ForSelectedWorld(p, b); err == nil {
		t.Fatal("invalid header accepted")
	}
}

func TestAdventureCopyAndVerification(t *testing.T) {
	pack, temp := testPackDir(t), testPackDir(t)
	enabled := filepath.Join(pack, "Mods", "enabled.json")
	cfg := filepath.Join(pack, "ModConfigs", "AtlasGen_WorldConfig.json")
	put(t, cfg, `{"General":{"WorldWidth":4586,"WorldHeight":1286}}`)
	put(t, filepath.Join(pack, "Mods", "AtlasGen.tmod"), "atlas")
	put(t, enabled, "[]")
	if preparePack(pack, testPackDir(t)) == nil {
		t.Fatal("disabled AtlasGen accepted")
	}
	put(t, enabled, `["PvPAdventure","AtlasGen"]`)
	if preparePack(pack, testPackDir(t)) == nil {
		t.Fatal("missing enabled mod accepted")
	}
	put(t, filepath.Join(pack, "Mods", "PvPAdventure.tmod"), "adventure")
	if err := preparePack(pack, temp); err != nil {
		t.Fatal(err)
	}
	put(t, cfg, "{}")
	size := sizes["atlas"]
	var err error
	size.width, size.height, err = AtlasSize(temp)
	if err != nil || size.width != 4586 || size.height != 1286 {
		t.Fatal("shared config was not isolated from generation")
	}
	o := sample
	o.Size = "atlas"
	if Validate(o) != nil || !bytes.Equal(menu(o), menu(sample)) {
		t.Fatal("expected AtlasGen to override the medium menu choice")
	}
	if Generate(t.Context(), t.TempDir(), o, Host{}) == nil || GeneratePack(t.Context(), t.TempDir(), sample, Host{}, pack, nil) == nil {
		t.Fatal("silent fallback to vanilla generation")
	}
	path := filepath.Join(temp, "generated.wld")
	world := sampleWorld()
	put(t, path, string(world))
	if verifyWorld(path, o, size) == nil {
		t.Fatal("unexpected vanilla dimensions passed verification")
	}
	height := 159 + len(sample.Name) + len(sample.Seed) + 2 + 44
	binary.LittleEndian.PutUint32(world[height:], 1286)
	binary.LittleEndian.PutUint32(world[height+4:], 4586)
	put(t, path, string(world))
	if err := verifyWorld(path, o, size); err != nil {
		t.Fatal(err)
	}
}

func TestLinuxGeneratorSandbox(t *testing.T) {
	h := Host{Executable: "/usr/bin/env", Dir: "/srv/generator"}
	exe, args := sandbox(h, "/tmp/test-save", []string{"dotnet", "tModLoader.dll"})
	for _, arg := range []string{"--unshare-all", "--die-with-parent", "--new-session", "--ro-bind", "--cap-drop"} {
		if !slices.Contains(args, arg) {
			t.Fatalf("missing sandbox flag %s", arg)
		}
	}
	if exe != "/usr/bin/bwrap" || !strings.HasSuffix(strings.Join(args, " "), "-- /usr/bin/env dotnet tModLoader.dll") {
		t.Fatal("generator arguments were not preserved")
	}
}

func TestAtlasRuntime(t *testing.T) {
	runtime, pack := os.Getenv("PYLON_ATLAS_RUNTIME"), os.Getenv("PYLON_ATLAS_TEST_PACK")
	if runtime == "" || pack == "" {
		t.Skip("set PYLON_ATLAS_RUNTIME and PYLON_ATLAS_TEST_PACK to an isolated tML install and Adventure pack")
	}
	exe, err := exec.LookPath("dotnet")
	if err != nil {
		t.Fatal(err)
	}
	host := Host{Executable: exe, Dir: runtime, Args: []string{"tModLoader.dll"}}
	o := Options{Name: "Adventure_205", Size: "atlas", Difficulty: "classic", Evil: "random"}
	out := t.TempDir()
	if err := GeneratePack(context.Background(), out, o, host, pack, nil); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(out); err != nil || len(files) != 2 || files[0].Name() != o.Name+".twld" || files[1].Name() != o.Name+".wld" {
		t.Fatalf("expected a single verified world pair, got %v, %v", files, err)
	}
}
