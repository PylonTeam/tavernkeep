package packs

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"resin/tavernkeep/internal/worldgen"
)

func folders(root *os.Root) error {
	for _, dir := range []string{"Mods", "ModConfigs"} {
		if err := root.Mkdir(dir, 0750); err != nil && !os.IsExist(err) {
			return err
		}
		if info, err := root.Lstat(dir); err != nil || !info.IsDir() {
			return fmt.Errorf("unsafe %s folder", dir)
		}
	}
	return nil
}

func writeNew(root *os.Root, path string, data []byte) error {
	f, err := root.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0640)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		root.Remove(path)
	}
	return err
}

// Operator-provisioned parent directories control group inheritance (setgid).
// Never merge a new snapshot with an old or partially written snapshot.
func writeSnapshot(dest string, files []file) error {
	if parent, err := os.Lstat(filepath.Dir(dest)); err == nil && !parent.IsDir() {
		return errors.New("unsafe snapshot folder")
	}
	if err := os.MkdirAll(dest, 0750); err != nil {
		return err
	}
	root, err := openDir(dest)
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := os.ReadDir(dest)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errors.New("snapshot directory must be empty")
	}
	if err := folders(root); err != nil {
		return err
	}
	for _, f := range files {
		if err := writeNew(root, f.path, f.data); err != nil {
			return err
		}
	}
	return nil
}

func replace(root *os.Root, path string, data []byte) error {
	tmp := filepath.Join(filepath.Dir(path), ".install-"+rand.Text())
	if err := writeNew(root, tmp, data); err != nil {
		return err
	}
	if err := root.Rename(tmp, path); err != nil {
		root.Remove(tmp)
		return err
	}
	return nil
}

// InstallVerified runs with the game stopped and its instance lock held. Fully validate
// before replacing any file, retain changed originals, and undo partial writes
// on error. Unrelated instance files (including worlds and SSC) are untouched.
func InstallVerified(packDir, saveDir, backupDir, id, world string) error {
	files, err := verified(packDir, id)
	if err != nil {
		return err
	}
	root, err := openDir(saveDir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := folders(root); err != nil {
		return err
	}
	var old, changes []file
	previous := map[string][]byte{}
	total := 0
	for _, f := range files {
		if f.path == "ModConfigs/AtlasGen_WorldConfig.json" && world != "" {
			f.data, err = worldgen.ForSelectedWorld(world, f.data)
			if err != nil {
				return err
			}
		}
		data, err := readFile(root, f.path)
		if err == nil {
			if bytes.Equal(data, f.data) {
				continue
			}
			total += len(data)
			if total > maxPack {
				return errors.New("previous pack exceeds 256 MiB")
			}
			old = append(old, file{f.path, data})
			previous[f.path] = data
		} else if !os.IsNotExist(err) {
			return err
		}
		changes = append(changes, f)
	}
	if len(changes) == 0 {
		return nil
	}
	if err = writeSnapshot(backupDir, old); err != nil {
		return fmt.Errorf("back up previous pack: %w", err)
	}
	for i, f := range changes {
		if err := replace(root, f.path, f.data); err != nil {
			for _, done := range changes[:i] {
				if data, exists := previous[done.path]; exists {
					err = errors.Join(err, replace(root, done.path, data))
				} else {
					err = errors.Join(err, root.Remove(done.path))
				}
			}
			return fmt.Errorf("install %s: %w", f.path, err)
		}
	}
	return nil
}
