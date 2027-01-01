package worldgen

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
