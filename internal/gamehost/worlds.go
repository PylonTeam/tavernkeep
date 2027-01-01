package gamehost

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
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

const selection = ".pylon-world"

// Explicit Adventure numbers from the CLI or website bypass the API's
// reservation. Check every other slot without acquiring a second slot lock.
func (s *instance) checkAdventureNumber(name string) error {
	suffix, ok := strings.CutPrefix(name, "Adventure_")
	if !ok || ServerMode(s.config.ID) != "adventure" {
		return nil
	}
	n, err := strconv.ParseUint(suffix, 10, 64)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != suffix {
		return nil
	}
	for _, other := range s.host.servers {
		if other == s || ServerMode(other.config.ID) != "adventure" {
			continue
		}
		list, err := worlds(other.config.WorldDir)
		if err != nil && other.archiveDir() != "" {
			return fmt.Errorf("Cannot check worlds on %s.", other.config.ID)
		}
		if HasWorldName(list, name) {
			return fmt.Errorf("%s already has a world named %s. Choose another name.", other.config.ID, name)
		}
		if err := other.checkArchive(name); err != nil {
			return fmt.Errorf("%s: %w", other.config.ID, err)
		}
	}
	return nil
}

// A manual generation on one slot also advances the API's next reservation
// on the other slots. Retiring a save must never lower that floor.
func (h *Host) noteAdventureWorlds(list []World) int {
	next := 1
	for _, w := range list {
		if suffix, ok := strings.CutPrefix(w.Name, "Adventure_"); ok {
			if n, err := strconv.ParseUint(suffix, 10, 32); err == nil {
				next = max(next, int(n)+1)
			}
		}
	}
	for {
		floor := h.adventureFloor.Load()
		if int(floor) >= next {
			return int(floor)
		}
		if h.adventureFloor.CompareAndSwap(floor, int64(next)) {
			return next
		}
	}
}

type World struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Updated int64  `json:"updated"`
	Bytes   int64  `json:"bytes"`
	file    string // Only the host sees a path.
}

// Only list completed saves directly in the configured world directory.
func worlds(dir string) ([]World, error) {
	if _, err := os.Lstat(filepath.Join(dir, removing)); err == nil {
		return nil, errInterruptedRemoval
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	list := []World{}
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), ".wld")
		if !ok || name == "" || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			continue
		}
		other, err := os.Lstat(filepath.Join(dir, name+".twld"))
		if err != nil && !os.IsNotExist(err) || err == nil && !other.Mode().IsRegular() {
			continue
		}
		// The relative path includes the extension and must match .pylon-world.
		id := fmt.Sprintf("%x", sha256.Sum256([]byte(e.Name())))
		list = append(list, World{ID: id, Name: name, Updated: info.ModTime().UnixMilli(), Bytes: info.Size(), file: filepath.Join(dir, e.Name())})
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Updated > list[j].Updated })
	return list, nil
}

// Use the configured initial world only until the first explicit selection.
// Never treat an unreadable or stale marker as permission to delete a save.
func (s *instance) refreshSelection(list []World) error {
	dir := s.config.WorldDir
	saved, err := os.ReadFile(filepath.Join(dir, selection))
	initial := os.IsNotExist(err)
	if err != nil && !initial {
		return errors.New("Could not read the selected world.")
	}
	id := strings.TrimSpace(string(saved))
	var selected string
	for _, w := range list {
		if w.ID == id || initial && w.file == filepath.Join(dir, s.config.InitialWorld) {
			selected = w.ID
			break
		}
	}
	if selected != s.selected {
		s.selected, s.revision = selected, rand.Text()
	}
	if selected == "" && (!initial || s.config.InitialWorld != "") {
		return errors.New("The selected world is missing. Choose an available copy.")
	}
	return nil
}

// A selection is committed only after the new world is fully written.
func (s *instance) selectWorld(w World) error {
	if err := s.store(selection, w.ID); err != nil {
		return err
	}
	s.selected = w.ID
	return nil
}

var worldExtensions = [...]string{".wld", ".twld", ".wld.bak", ".twld.bak", ".wld.bak2", ".twld.bak2"}

// Never remove the primary save until every sidecar has passed preflight.
func deleteWorld(w World) error {
	files, err := worldFiles(w.file)
	if err != nil {
		return err
	}
	return removeWorldFiles(context.Background(), filepath.Dir(w.file), files)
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
	s.generationStep("generate")
	err = s.host.generate(ctx, stage, options, *s.host.config.Generator, pack, func(progress worldgen.Progress) {
		s.mu.Lock()
		s.generation = &progress
		s.operation.generationProgress(progress, nowMS())
		s.mu.Unlock()
	})
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.generationStep("verify")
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
	// Keep the world lock, but allow progress reads while compressing. The
	// old saves stay playable if archiving or publishing the new pair fails.
	if s.archiveDir() != "" {
		s.generationStep("archive")
	}
	archived, err := s.archiveWorlds(ctx, options.Name)
	if err != nil {
		return fmt.Errorf("%w: %w", errArchive, err)
	}
	defer archived.discard()
	if err := ctx.Err(); err != nil {
		return err
	}
	// A link never replaces an existing save. The picker only lists a .wld,
	// so its sidecar goes first.
	s.generationStep("select")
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
	if ServerMode(s.config.ID) == "adventure" {
		s.host.noteAdventureWorlds(list)
	}
	for _, w := range list {
		if w.file == target+".wld" {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.selectWorld(w); err != nil {
				return err
			}
			if err := archived.cleanup(ctx); err != nil {
				return fmt.Errorf("%w: %w", errArchiveCleanup, err)
			}
			return nil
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
	if errors.Is(err, context.Canceled) {
		s.operation.finish("cancelled", nowMS())
	} else if err != nil {
		s.operation.finish("failed", nowMS())
	} else {
		s.operation.finish("complete", nowMS())
	}
	switch {
	case errors.Is(err, errArchiveCleanup):
		log.Printf("%s: %v", s.config.ID, err)
		s.problem = "The new world is selected. Archiving the previous worlds did not finish. Check the host log before retrying."
	case errors.Is(err, errArchive):
		log.Printf("%s: %v", s.config.ID, err)
		s.problem = "Could not archive the previous worlds. The previous selection is unchanged."
	case err != nil:
		log.Printf("%s generation failed: %v", s.config.ID, err)
		s.problem = "World generation failed. The previous selection is unchanged."
	}
}
