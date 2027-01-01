package gamehost

import (
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
)

// These links are for operators. Game launches always resolve the index
// and verify an immutable release, never a moving symlink.
func linkDefault(dir, release string) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	for _, name := range []string{"Mods", "ModConfigs"} {
		path, target := filepath.Join(dir, name), filepath.Join(".current", name)
		if got, err := os.Readlink(path); os.IsNotExist(err) {
			if err := os.Symlink(target, path); err != nil {
				return err
			}
		} else if err != nil || got != target {
			return fmt.Errorf("unexpected %s entry in gamemode folder", name)
		}
	}
	// Switch both directories together. Never replace a regular file.
	path, target := filepath.Join(dir, ".current"), filepath.Join("releases", release)
	if got, err := os.Readlink(path); err == nil {
		if got == target {
			return nil
		}
		if filepath.Dir(got) != "releases" || !validRelease.MatchString(filepath.Base(got)) {
			return errors.New("unexpected default pack link")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp := path + "-" + rand.Text()
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	defer os.Remove(tmp)
	return os.Rename(tmp, path)
}

// Seed existing installations and repair an interrupted index replacement.
func (h *Host) LinkDefaults() {
	if h.config.PackRoot == "" {
		return
	}
	for _, mode := range []string{"adventure", "arenas", "duels"} {
		dir := filepath.Join(h.config.PackRoot, mode)
		idx, err := loadIndex(dir)
		if err == nil {
			err = linkDefault(dir, idx.Active)
		}
		if err != nil && !errors.Is(err, errUnseeded) {
			log.Printf("%s: cannot expose default pack: %v", mode, err)
		}
	}
}
