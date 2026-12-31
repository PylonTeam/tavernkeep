package worldgen

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// AtlasSize uses the same defaults and bounds as AtlasGen's GeneralConfig.
func AtlasSize(packDir string) (width, height int, err error) {
	data, err := os.ReadFile(filepath.Join(packDir, "ModConfigs", "AtlasGen_WorldConfig.json"))
	if err != nil {
		return 0, 0, err
	}
	return atlasSize(data)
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
	general, ok := config["General"].(map[string]any)
	if !ok {
		general = map[string]any{}
		config["General"] = general
	}
	general["WorldWidth"], general["WorldHeight"] = world.Width, world.Height
	out, err := json.MarshalIndent(config, "", "  ")
	if err == nil {
		_, _, err = atlasSize(out)
	}
	return out, err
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
	slices.Sort(enabled)
	return enabled, nil
}

func preparePack(packDir, temp string) error {
	for _, name := range []string{"Mods", "ModConfigs"} {
		source := filepath.Join(packDir, name)
		if info, err := os.Lstat(source); err != nil || !info.IsDir() {
			return fmt.Errorf("invalid pack folder %s", name)
		}
		entries, err := os.ReadDir(source)
		if err != nil {
			return err
		}
		for _, file := range entries {
			if !file.Type().IsRegular() {
				return fmt.Errorf("unexpected entry in %s", name)
			}
			if err := copyNew(filepath.Join(source, file.Name()), filepath.Join(temp, name, file.Name())); err != nil {
				return err
			}
		}
	}
	enabled, err := enabledMods(temp)
	if err != nil {
		return err
	}
	for _, name := range enabled {
		if !filepath.IsLocal(name) || filepath.Base(name) != name {
			return errors.New("invalid enabled mod name")
		}
		if _, err := os.Stat(filepath.Join(temp, "Mods", name+".tmod")); err != nil {
			return fmt.Errorf("missing enabled mod %s", name)
		}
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
