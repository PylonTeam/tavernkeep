package gamehost

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const generated = "PylonWorlds" // Worlds made before they were saved under their own name.
const selection = ".pylon-world"

type World struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Updated int64  `json:"updated"`
	Bytes   int64  `json:"bytes"`
	file    string // Only the host sees a path.
}

// Include existing top-level worlds and complete version directories made by
// this host. Never descend into symlinks or an in-progress generation.
func worlds(dir string) ([]World, error) {
	list := []World{}
	scan := func(folder string) error {
		entries, err := os.ReadDir(folder)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name, ok := strings.CutSuffix(e.Name(), ".wld")
			if !ok || name == "" || !e.Type().IsRegular() {
				continue
			}
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
				continue
			}
			file := filepath.Join(folder, e.Name())
			other, err := os.Lstat(filepath.Join(folder, name+".twld"))
			if err != nil && !os.IsNotExist(err) || err == nil && !other.Mode().IsRegular() {
				continue
			}
			rel, _ := filepath.Rel(dir, file)
			id := fmt.Sprintf("%x", sha256.Sum256([]byte(rel)))
			list = append(list, World{ID: id, Name: name, Updated: info.ModTime().UnixMilli(), Bytes: info.Size(), file: file})
		}
		return nil
	}
	if err := scan(dir); err != nil {
		return nil, err
	}
	versions := filepath.Join(dir, generated)
	info, err := os.Lstat(versions)
	if err == nil {
		if !info.IsDir() {
			return nil, fmt.Errorf("unsafe world versions directory")
		}
		entries, err := os.ReadDir(versions)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.IsDir() && strings.HasPrefix(entry.Name(), "world-") {
				if err := scan(filepath.Join(versions, entry.Name())); err != nil {
					return nil, err
				}
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Updated > list[j].Updated })
	return list, nil
}

// A selection is committed only after the new world is fully written.
// The old .wld and .twld always stay together at their original location.
func (s *instance) selectWorld(w World) error {
	if err := s.store(selection, w.ID); err != nil {
		return err
	}
	s.selected = w.ID
	return nil
}

// Remove a world for good, including the .bak copies tModLoader keeps beside it.
func deleteWorld(w World) error {
	base := strings.TrimSuffix(w.file, ".wld")
	for _, ext := range []string{".wld", ".twld", ".wld.bak", ".twld.bak", ".wld.bak2", ".twld.bak2"} {
		if err := os.Remove(base + ext); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if dir := filepath.Dir(w.file); filepath.Base(filepath.Dir(dir)) == generated {
		os.Remove(dir) // Only succeeds once it is empty.
	}
	return nil
}

func (s *instance) store(key, value string) error {
	dir := s.config.WorldDir
	tmp := filepath.Join(dir, key+"-"+rand.Text())
	if err := os.WriteFile(tmp, []byte(value+"\n"), 0640); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, key)); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
