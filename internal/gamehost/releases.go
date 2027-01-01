package gamehost

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"resin/tavernkeep/internal/packs"
	"resin/tavernkeep/internal/worldgen"
)

type Dimensions struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type Audit struct {
	At      int64    `json:"at"`
	Actor   string   `json:"actor"`
	Action  string   `json:"action"`
	Result  string   `json:"result"`
	Targets []string `json:"targets"`
	Files   []string `json:"files,omitempty"`
	Release string   `json:"release,omitempty"`
}

type Deployment struct {
	Mode      string          `json:"mode"`
	Revision  string          `json:"revision"`
	Active    packs.Manifest  `json:"active"`
	Staged    *packs.Manifest `json:"staged,omitempty"`
	Servers   []ServerPack    `json:"servers"`
	History   []Audit         `json:"history"`
	CanDeploy bool            `json:"canDeploy"`
	Config    *ModConfig      `json:"config,omitempty"`
}

// Config text is returned only for an explicit, revision-checked read.
type ModConfig struct {
	Name string `json:"name"`
	Raw  string `json:"raw"`
}

type ServerPack struct {
	ID        string          `json:"id"`
	Port      int             `json:"port"`
	Installed *packs.Manifest `json:"installed,omitempty"`
	Running   []packs.Mod     `json:"running,omitempty"`
}

// One atomically replaced file commits the entire selection. Readers never
// need the controller to be running, including during automatic recovery.
type releaseIndex struct {
	Revision string  `json:"revision"`
	Active   string  `json:"active"`
	Staged   string  `json:"staged,omitempty"`
	History  []Audit `json:"history"`
}

func (idx *releaseIndex) selected() string {
	if idx.Staged != "" {
		return idx.Staged
	}
	return idx.Active
}

var validRelease = regexp.MustCompile("^[a-f0-9]{64}$")
var errUnseeded = errors.New("Import this gamemode's initial files with deploy.py before deploying.")

func gameMode(id string) string {
	mode, _, _ := strings.Cut(id, "-")
	return mode
}

func loadIndex(dir string) (releaseIndex, error) {
	var index releaseIndex
	data, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if errors.Is(err, os.ErrNotExist) {
		return index, errUnseeded
	}
	if err != nil {
		return index, err
	}
	if err = json.Unmarshal(data, &index); err != nil || !validRelease.MatchString(index.Active) ||
		index.Staged != "" && !validRelease.MatchString(index.Staged) || index.Revision == "" {
		return index, errors.New("invalid package index")
	}
	return index, nil
}

func releaseDir(dir, id string) string { return filepath.Join(dir, "releases", id) }

// Every server runs its gamemode's active pack.
func assignedPack(root, id string) (string, string, error) {
	if root == "" {
		return "", "", nil
	}
	dir := filepath.Join(root, gameMode(id))
	index, err := loadIndex(dir)
	// Allow enabling gamemodes one at a time.
	if errors.Is(err, errUnseeded) {
		if _, statErr := os.Stat(filepath.Join(dir, "releases")); os.IsNotExist(statErr) {
			return "", "", nil
		}
		return "", "", errUnseeded
	}
	if err != nil {
		return "", "", errors.New("Cannot read the gamemode package index.")
	}
	return index.Active, releaseDir(dir, index.Active), nil
}

const installedFile = ".pylon-installed"

func installAssigned(root string, cfg Server, world string) error {
	id, dir, err := assignedPack(root, cfg.ID)
	if err != nil || dir == "" {
		return err
	}
	save := filepath.Dir(cfg.WorldDir)
	args := cfg.Launch.Args
	i := slices.Index(args, "-tmlsavedirectory")
	if i < 0 || i+1 >= len(args) || filepath.Clean(args[i+1]) != save || filepath.Base(cfg.WorldDir) != "Worlds" {
		return errors.New("the save directory must match the configured world directory")
	}
	backup := filepath.Join(save, ".pylon-backups", time.Now().UTC().Format("20060102T150405Z")+"-"+rand.Text())
	if err = packs.InstallVerified(dir, save, backup, id, world); err != nil {
		return err
	}
	return replaceFile(filepath.Join(save, installedFile), []byte(id+"\n"))
}

func replaceFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".new-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0640); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// The game account can only report an ID. Trust package information exclusively
// from the controller-owned manifest, never a path or executable from the game.
func installedID(save string) string {
	path := filepath.Join(save, installedFile)
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 65 {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 66))
	if err == nil && validRelease.MatchString(strings.TrimSpace(string(b))) {
		return strings.TrimSpace(string(b))
	}
	return ""
}

func manifest(dir, id string) (packs.Manifest, error) {
	var m packs.Manifest
	if !validRelease.MatchString(id) {
		return m, errors.New("invalid package ID")
	}
	b, err := os.ReadFile(releaseDir(dir, id) + ".json")
	if err != nil || json.Unmarshal(b, &m) != nil || m.ID != id {
		return m, errors.New("cannot read the saved package manifest")
	}
	return m, nil
}

func (h *Host) overview(mode, dir string, index releaseIndex) (Deployment, error) {
	view := Deployment{Mode: mode, Revision: index.Revision, History: index.History}
	var err error
	if view.Active, err = manifest(dir, index.Active); err != nil {
		return view, err
	}
	if index.Staged != "" {
		m, e := manifest(dir, index.Staged)
		if e != nil {
			return view, e
		}
		view.Staged = &m
	}
	for _, cfg := range h.config.Servers {
		if gameMode(cfg.ID) != mode {
			continue
		}
		row := ServerPack{ID: cfg.ID, Port: cfg.Port}
		if id := installedID(filepath.Dir(cfg.WorldDir)); id != "" {
			if m, e := manifest(dir, id); e == nil {
				row.Installed = &m
			}
		}
		view.Servers = append(view.Servers, row)
	}
	return view, nil
}

// Name what a pack changes: mods with their new version, then config files.
func changes(dir, from, to string) ([]string, error) {
	old, err := manifest(dir, from)
	if err != nil {
		return nil, err
	}
	next, err := manifest(dir, to)
	if err != nil {
		return nil, err
	}
	var list []string
	for _, m := range next.Mods {
		if !slices.ContainsFunc(old.Mods, func(o packs.Mod) bool { return o.Name == m.Name && o.Hash == m.Hash }) {
			list = append(list, m.Name+" "+m.Version)
		}
	}
	for _, m := range old.Mods {
		if !slices.ContainsFunc(next.Mods, func(n packs.Mod) bool { return n.Name == m.Name }) {
			list = append(list, m.Name+" off")
		}
	}
	for _, name := range next.Configs {
		if hash := old.ConfigHashes[name]; len(old.ConfigHashes) > 0 && hash != next.ConfigHashes[name] {
			list = append(list, name)
		}
	}
	return list, nil
}

// Keep the last three applied packs, the draft and whatever a server still has
// installed. A game keeps its pack until its next launch, so read its links too.
func (h *Host) prune(mode, dir string, idx releaseIndex) {
	keep := map[string]bool{}
	for _, a := range idx.History {
		if a.Result == "assigned" && len(keep) < 3 {
			keep[a.Release] = true
		}
	}
	keep[idx.Active], keep[idx.Staged] = true, true
	for _, id := range h.modeServers(mode) {
		save := filepath.Dir(h.servers[id].config.WorldDir)
		keep[installedID(save)] = true
		mods, _ := filepath.Glob(filepath.Join(save, "Mods", "*.tmod"))
		for _, mod := range mods {
			if target, err := os.Readlink(mod); err == nil {
				keep[filepath.Base(filepath.Dir(filepath.Dir(target)))] = true
			}
		}
	}
	entries, err := os.ReadDir(filepath.Join(dir, "releases"))
	for _, e := range entries {
		if keep[e.Name()] || !e.IsDir() || !validRelease.MatchString(e.Name()) {
			continue
		}
		// Rename first. A half-deleted pack must never look like a complete one.
		path, old := releaseDir(dir, e.Name()), releaseDir(dir, ".old-"+rand.Text())
		if failed := os.Rename(path, old); failed != nil {
			err = errors.Join(err, failed)
			continue
		}
		err = errors.Join(err, os.Remove(path+".json"), os.RemoveAll(old))
	}
	if err != nil {
		log.Printf("%s: remove old packs: %v", mode, err)
	}
}

func publish(dir, base string, d change) (string, error) {
	parent := filepath.Join(dir, "releases")
	if err := os.MkdirAll(parent, 0750); err != nil {
		return "", err
	}
	pending := filepath.Join(parent, ".building-"+rand.Text())
	defer os.RemoveAll(pending)
	m, err := packs.Stage(base, d.upload, pending, d.edit)
	if err != nil {
		return "", err
	}
	if !validRelease.MatchString(m.ID) {
		return "", errors.New("invalid package hash")
	}
	for key, modName := range map[string]string{"adventure": "PvPAdventure", "duels": "Duels", "arenas": "PvPArenas"} {
		present := slices.ContainsFunc(m.Mods, func(mod packs.Mod) bool { return mod.Name == modName })
		if key == d.mode && !present {
			return "", fmt.Errorf("missing required mod %s", modName)
		}
		if key != d.mode && present {
			return "", fmt.Errorf("%s belongs to a different gamemode", modName)
		}
	}
	if d.mode == "adventure" {
		if !slices.ContainsFunc(m.Mods, func(mod packs.Mod) bool { return mod.Name == "AtlasGen" }) {
			return "", errors.New("missing required mod AtlasGen")
		}
		if _, _, err = worldgen.AtlasSize(pending); err != nil {
			return "", err
		}
	}
	dst := releaseDir(dir, m.ID)
	if _, err = os.Lstat(dst); errors.Is(err, os.ErrNotExist) {
		if err = os.Rename(pending, dst); err != nil {
			return "", err
		}
	} else if err = packs.Verify(dst, m.ID); err != nil {
		return "", err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	if err = replaceFile(dst+".json", b); err != nil {
		return "", err
	}
	return m.ID, nil
}
