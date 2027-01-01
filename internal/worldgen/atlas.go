package worldgen

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func readAtlasConfig(packDir string) ([]byte, error) {
	return os.ReadFile(filepath.Join(packDir, "ModConfigs", "AtlasGen_WorldConfig.json"))
}

// AtlasSize uses the same defaults and bounds as AtlasGen's GeneralConfig.
func AtlasSize(packDir string) (width, height int, err error) {
	data, err := readAtlasConfig(packDir)
	if err != nil {
		return 0, 0, err
	}
	return atlasSize(data)
}

// AtlasGenerationSize checks settings for new worlds only. Existing saves
// can still be hosted. Errors here are shown directly to the operator.
func AtlasGenerationSize(packDir string) (width, height int, err error) {
	data, err := readAtlasConfig(packDir)
	if err != nil {
		return 0, 0, errors.New("Cannot read the assigned AtlasGen config. Check the Adventure package.")
	}
	width, height, err = atlasSize(data)
	if err != nil {
		return 0, 0, err
	}
	type snow struct{ MinimumSnowHeightExtension, MaximumSnowHeightExtension int }
	config := struct {
		General struct{ RemoveDungeon, UniqueDungeonChestItems bool }
		Snow    *snow
	}{Snow: &snow{160, 200}}
	if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &config) != nil || config.Snow == nil {
		return 0, 0, errors.New("Invalid AtlasGen snow or dungeon settings.")
	}
	minSnow, maxSnow := config.Snow.MinimumSnowHeightExtension, config.Snow.MaximumSnowHeightExtension
	if minSnow > maxSnow {
		return 0, 0, errors.New("AtlasGen's minimum snow height extension cannot exceed its maximum.")
	}
	if minSnow < 0 || maxSnow > 300 {
		return 0, 0, errors.New("AtlasGen snow height extensions must be between 0 and 300.")
	}
	if config.General.RemoveDungeon && config.General.UniqueDungeonChestItems {
		return 0, 0, errors.New("AtlasGen cannot guarantee unique dungeon chest items when the dungeon is removed.")
	}
	return width, height, nil
}

func atlasSize(data []byte) (width, height int, err error) {
	type general struct{ WorldWidth, WorldHeight int }
	config := struct{ General *general }{&general{6400, 1800}}
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")))
	if len(data) == 0 || data[0] != '{' || json.Unmarshal(data, &config) != nil || config.General == nil {
		return 0, 0, errors.New("invalid AtlasGen world config")
	}
	width, height = config.General.WorldWidth, config.General.WorldHeight
	if width < 3150 || width > 13200 || height < 900 || height > 3600 {
		return 0, 0, errors.New("AtlasGen dimensions exceed permitted range")
	}
	return width, height, nil
}

// A release sets defaults for new worlds. A restored save can be a different
// size. Change just the local copy, before checking if a backup is necessary.
func ForSelectedWorld(path string, data []byte) ([]byte, error) {
	w, h, err := atlasSize(data)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	var world metadata
	if err = world.read(f, info.Size()); err != nil {
		return nil, err
	}
	if int(world.Width) == w && int(world.Height) == h {
		return data, nil
	}
	var config map[string]any
	decoder := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	decoder.UseNumber()
	if err = decoder.Decode(&config); err != nil {
		return nil, err
	}
	generalKey, err := atlasKey(config, "General")
	if err != nil {
		return nil, err
	}
	general, ok := config[generalKey].(map[string]any)
	if !ok {
		general = map[string]any{}
		config[generalKey] = general
	}
	for field, value := range map[string]int{"WorldWidth": int(world.Width), "WorldHeight": int(world.Height)} {
		key, err := atlasKey(general, field)
		if err != nil {
			return nil, err
		}
		general[key] = value
	}
	out, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return nil, err
	}
	w, h, err = atlasSize(out)
	if err == nil && (w != int(world.Width) || h != int(world.Height)) {
		return nil, errors.New("AtlasGen dimensions do not match the selected world")
	}
	return out, err
}

// Match encoding/json's case-insensitive struct lookup without adding a
// second key that could shadow the override when AtlasGen loads the copy.
func atlasKey(config map[string]any, field string) (string, error) {
	var key string
	for name := range config {
		if strings.EqualFold(name, field) {
			if key != "" {
				return "", fmt.Errorf("ambiguous AtlasGen field %s", field)
			}
			key = name
		}
	}
	if key == "" {
		return field, nil
	}
	return key, nil
}

func enabledMods(dir string) ([]string, error) {
	mods := filepath.Join(dir, "Mods")
	if info, err := os.Lstat(mods); err != nil || !info.IsDir() {
		return nil, errors.New("invalid mod folder")
	}
	path := filepath.Join(mods, "enabled.json")
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil, errors.New("invalid enabled mod list")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var enabled []string
	if json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &enabled) != nil || !slices.Contains(enabled, "AtlasGen") {
		return nil, errors.New("AtlasGen must be enabled in the Adventure pack")
	}
	return enabled, nil
}

// Keep the assigned release intact for startup. Only AtlasGen and its settings
// belong in the generator's private save, even when other mods are enabled.
func preparePack(packDir, temp string) error {
	enabled, err := enabledMods(packDir)
	if err != nil {
		return err
	}
	for _, name := range enabled {
		if !filepath.IsLocal(name) || filepath.Base(name) != name {
			return errors.New("invalid enabled mod name")
		}
		if info, err := os.Lstat(filepath.Join(packDir, "Mods", name+".tmod")); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("missing enabled mod %s", name)
		}
	}
	if info, err := os.Lstat(filepath.Join(packDir, "ModConfigs")); err != nil || !info.IsDir() {
		return errors.New("invalid pack folder ModConfigs")
	}
	config := filepath.Join("ModConfigs", "AtlasGen_WorldConfig.json")
	if info, err := os.Lstat(filepath.Join(packDir, config)); err != nil || !info.Mode().IsRegular() {
		return errors.New("missing or invalid AtlasGen world config")
	}
	for _, path := range []string{filepath.Join("Mods", "AtlasGen.tmod"), config} {
		if err := copyNew(filepath.Join(packDir, path), filepath.Join(temp, path)); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(temp, "Mods", "enabled.json"), []byte(`["AtlasGen"]`), 0600)
}

// tML can rewrite enabled.json while loading mods. Check the private save
// before publishing the world, independently of the hosting release.
func verifyAtlasMods(temp string) error {
	got, err := enabledMods(temp)
	if err != nil || !slices.Equal(got, []string{"AtlasGen"}) {
		return errors.New("only AtlasGen may be enabled during Adventure generation")
	}
	return nil
}

// Linux pack generation must fail closed if bubblewrap or unprivileged user
// namespaces are unavailable. Only the disposable save and logs are writable.
func sandbox(h Host, temp string, args []string) (string, []string) {
	bwrap := []string{"--unshare-all", "--die-with-parent", "--new-session", "--cap-drop", "ALL",
		"--proc", "/proc", "--dev", "/dev", "--tmpfs", "/tmp",
		"--ro-bind", "/usr", "/usr", "--ro-bind-try", "/lib", "/lib", "--ro-bind-try", "/lib64", "/lib64",
		"--ro-bind-try", "/etc/ld.so.cache", "/etc/ld.so.cache", "--ro-bind-try", "/etc/os-release", "/etc/os-release",
		"--ro-bind", h.Dir, h.Dir, "--bind", temp, temp,
		"--bind", filepath.Join(temp, "Logs"), filepath.Join(h.Dir, "tModLoader-Logs"),
		"--chdir", h.Dir, "--", h.Executable}
	return "/usr/bin/bwrap", append(bwrap, args...)
}
