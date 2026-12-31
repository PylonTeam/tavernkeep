package worldgen

import (
	"bytes"
	"os"
	"path/filepath"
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
