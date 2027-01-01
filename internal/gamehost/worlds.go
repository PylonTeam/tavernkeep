package gamehost

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"resin/tavernkeep/internal/packs"
	"resin/tavernkeep/internal/worldgen"
)

const generated = "PylonWorlds" // Worlds made before they were saved under their own name.
const selection = ".pylon-world"

// Include pre-migration saves when the API first reserves a number.
func worldFloor(list []World) int {
	next := 1
	for _, w := range list {
		if suffix, ok := strings.CutPrefix(w.Name, "Adventure_"); ok {
			if n, err := strconv.ParseUint(suffix, 10, 32); err == nil {
				next = max(next, int(n)+1)
			}
		}
	}
	return next
}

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

func (s *instance) generate(options worldgen.Options) error {
	// The files inherit pylon-worlds from the shared setgid world directory.
	stage, err := os.MkdirTemp(s.config.WorldDir, ".creating-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	ctx, cancel := context.WithTimeout(s.host.ctx, 15*time.Minute)
	defer cancel()
	var pack string
	if options.Size == "atlas" {
		if err := packs.Verify(s.packDir, s.packID); err != nil {
			return err
		}
		pack = s.packDir
	}
	err = s.host.generate(ctx, stage, options, *s.host.config.Generator, pack, func(progress worldgen.Progress) {
		s.mu.Lock()
		s.generation = &progress
		s.mu.Unlock()
	})
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	list, err := worlds(stage)
	if err != nil || len(list) != 1 || list[0].Name != options.Name {
		return fmt.Errorf("missing completed world")
	}
	for _, ext := range []string{".wld", ".twld"} {
		path := filepath.Join(stage, options.Name+ext)
		if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("invalid world output %s", ext)
		}
		if err := os.Chmod(path, 0660); err != nil {
			return err
		}
	}
	// A link never replaces an existing save. The picker only lists a .wld,
	// so its sidecar goes first.
	source, target := filepath.Join(stage, options.Name), filepath.Join(s.config.WorldDir, options.Name)
	if err := os.Link(source+".twld", target+".twld"); err != nil {
		return err
	}
	if err := os.Link(source+".wld", target+".wld"); err != nil {
		os.Remove(target + ".twld")
		return err
	}
	// Keep the new world even if updating the selection file fails.
	s.mu.Lock()
	defer s.mu.Unlock()
	list, err = worlds(s.config.WorldDir)
	if err != nil {
		return err
	}
	for _, w := range list {
		if w.file == target+".wld" {
			return s.selectWorld(w)
		}
	}
	return fmt.Errorf("new world not found")
}

func (s *instance) runGeneration(options worldgen.Options, release func()) {
	defer s.host.jobs.Done()
	defer func() { <-s.host.generating }()
	err := s.generate(options)
	s.mu.Lock()
	defer s.mu.Unlock()
	release()
	s.pending = false
	s.transition("stopped", "")
	if err != nil {
		log.Printf("%s generation failed: %v", s.config.ID, err)
		s.problem = "World generation failed. The previous selection is unchanged."
	}
}
