package gamehost

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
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
	At           int64    `json:"at"`
	Actor        string   `json:"actor"`
	Action       string   `json:"action"`
	Result       string   `json:"result"`
	Targets      []string `json:"targets"`
	Files        []string `json:"files,omitempty"`
	Release      string   `json:"release,omitempty"`
	Number       int      `json:"number,omitempty"`
	RestoredFrom int      `json:"restoredFrom,omitempty"`
}

type Deployment struct {
	BuildOnly     bool            `json:"buildOnly,omitempty"`
	Mode          string          `json:"mode"`
	Revision      string          `json:"revision"`
	ReleaseNumber int             `json:"releaseNumber"`
	Releases      []Release       `json:"releases"`
	Active        packs.Manifest  `json:"active"`
	Staged        *packs.Manifest `json:"staged,omitempty"`
	Servers       []ServerPack    `json:"servers"`
	History       []Audit         `json:"history"`
	CanDeploy     bool            `json:"canDeploy"`
	Config        *ModConfig      `json:"config,omitempty"`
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
	Revision          string          `json:"revision"`
	Active            string          `json:"active"`
	Staged            string          `json:"staged,omitempty"`
	ReleaseNumber     int             `json:"releaseNumber"`
	Releases          []releaseRecord `json:"releases"`
	RecentAssignments []string        `json:"recentAssignments,omitempty"` // Pre-numbering indexes only.
	History           []Audit         `json:"history"`
}

func (idx *releaseIndex) selected() string {
	if idx.Staged != "" {
		return idx.Staged
	}
	return idx.Active
}

var errUnseeded = errors.New("Import this gamemode's initial files with deploy.py before deploying.")

func loadIndex(dir string) (releaseIndex, error) {
	var index releaseIndex
	data, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if errors.Is(err, os.ErrNotExist) {
		return index, errUnseeded
	}
	if err != nil {
		return index, err
	}
	if err = json.Unmarshal(data, &index); err != nil || !packs.ValidID(index.Active) ||
		index.Staged != "" && !packs.ValidID(index.Staged) || index.Revision == "" {
		return index, errors.New("invalid package index")
	}
	return index, nil
}

// Switch the operator links and the launch index together. Restore the
// previous links if the index cannot be replaced.
func (idx *releaseIndex) save(dir, previous string, entry Audit) error {
	idx.Revision = rand.Text()
	if entry.Result == "assigned" {
		idx.record(entry)
		entry.Number = idx.ReleaseNumber
	}
	idx.History = append([]Audit{entry}, idx.History[:min(49, len(idx.History))]...)
	data, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	if previous != idx.Active {
		if err = linkDefault(dir, idx.Active); err != nil {
			return err
		}
	}
	if err = replaceFile(filepath.Join(dir, "index.json"), data); err != nil {
		if previous != "" && previous != idx.Active {
			return errors.Join(err, linkDefault(dir, previous))
		}
		return err
	}
	return nil
}

func releaseDir(dir, id string) string { return filepath.Join(dir, "releases", id) }

// Every server runs its gamemode's active pack.
func assignedPack(root, id string) (string, string, error) {
	if root == "" {
		return "", "", nil
	}
	dir := filepath.Join(root, ServerMode(id))
	index, err := loadIndex(dir)
	if errors.Is(err, errUnseeded) {
		return "", "", errUnseeded
	}
	if err != nil {
		return "", "", errors.New("Cannot read the gamemode package index.")
	}
	return index.Active, releaseDir(dir, index.Active), nil
}

const installedFile = ".pylon-installed"

func checkManagedSave(cfg Server) error {
	save := filepath.Dir(cfg.WorldDir)
	args := cfg.Launch.Args
	i := slices.Index(args, "-tmlsavedirectory")
	if filepath.Base(save) != cfg.ID || filepath.Base(cfg.WorldDir) != "Worlds" ||
		i < 0 || i+1 >= len(args) || filepath.Clean(args[i+1]) != save || slices.Contains(args[i+1:], "-tmlsavedirectory") {
		return fmt.Errorf("%s requires its server directory as -tmlsavedirectory and Worlds directly inside it", cfg.ID)
	}
	return nil
}

func installAssigned(root string, cfg Server, world string) error {
	id, dir, err := assignedPack(root, cfg.ID)
	if err != nil || dir == "" {
		return err
	}
	if err := checkManagedSave(cfg); err != nil {
		return err
	}
	save := filepath.Dir(cfg.WorldDir)
	backup := filepath.Join(save, ".pylon-backups", time.Now().UTC().Format("20060102T150405Z")+"-"+rand.Text())
	// Only the controller-owned manifest identifies files we can retire.
	// A missing previous release must not prevent a recovery install.
	var previous packs.Manifest
	if old, err := installedID(save); err == nil && old != "" && old != id {
		if m, err := manifest(filepath.Join(root, ServerMode(cfg.ID)), old); err == nil {
			previous = m
		}
	}
	if err = packs.InstallRelease(dir, save, backup, id, world, previous); err != nil {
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
func installedID(save string) (string, error) {
	path := filepath.Join(save, installedFile)
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() || st.Size() > 65 {
		return "", errors.New("invalid installed package marker")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 66))
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(b))
	if len(b) > 65 || !packs.ValidID(id) {
		return "", errors.New("invalid installed package ID")
	}
	return id, nil
}

func manifest(dir, id string) (packs.Manifest, error) {
	var m packs.Manifest
	if !packs.ValidID(id) {
		return m, errors.New("invalid package ID")
	}
	path := releaseDir(dir, id)
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		return m, errors.New("missing package directory")
	}
	if info, err := os.Lstat(path + ".json"); err != nil || !info.Mode().IsRegular() {
		return m, errors.New("missing package manifest")
	}
	b, err := os.ReadFile(path + ".json")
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
	view.ReleaseNumber = index.ReleaseNumber
	for _, record := range index.Releases {
		m := view.Active
		if record.ID != index.Active {
			m, err = manifest(dir, record.ID)
			if err != nil {
				// One lost historical pack must not hide the rest or shift numbers.
				continue
			}
		}
		view.Releases = append(view.Releases, Release{
			Number: record.Number, At: record.At, Actor: record.Actor, Files: record.Files,
			Pack: m, RestoredFrom: record.RestoredFrom,
		})
	}
	if index.Staged != "" {
		m, e := manifest(dir, index.Staged)
		if e != nil {
			return view, e
		}
		view.Staged = &m
	}
	for _, cfg := range h.config.Servers {
		if ServerMode(cfg.ID) != mode {
			continue
		}
		row := ServerPack{ID: cfg.ID, Port: cfg.Port}
		if id, err := installedID(filepath.Dir(cfg.WorldDir)); err == nil && id != "" {
			if m, e := manifest(dir, id); e == nil {
				row.Installed = &m
			}
		}
		view.Servers = append(view.Servers, row)
	}
	return view, nil
}

// Legacy manifests can omit config hashes. Match the raw bytes hashed by
// packs.Stage, including any BOM. An unreadable file has no known hash.
func releaseConfigHash(dir string, m packs.Manifest, name string) string {
	if hash := m.ConfigHashes[name]; hash != "" {
		return hash
	}
	if !packs.ValidConfigName(name) {
		return ""
	}
	root, err := os.OpenRoot(releaseDir(dir, m.ID))
	if err != nil {
		return ""
	}
	defer root.Close()
	if info, err := root.Lstat("ModConfigs"); err != nil || !info.IsDir() {
		return ""
	}
	path := filepath.Join("ModConfigs", name)
	limit := packs.FileLimit(name)
	info, err := root.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return ""
	}
	f, err := root.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !os.SameFile(info, st) {
		return ""
	}
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(f, limit+1)); err != nil || n != info.Size() {
		return ""
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// Include updates to disabled mods without losing the shorter "Tool off"
// label for a simple toggle. Config contents never belong in the history.
func changes(dir, from, to string) ([]string, error) {
	old, err := manifest(dir, from)
	if err != nil {
		return nil, err
	}
	next, err := manifest(dir, to)
	if err != nil {
		return nil, err
	}
	sameMod := func(mods []packs.Mod, mod packs.Mod) bool {
		return slices.ContainsFunc(mods, func(m packs.Mod) bool { return m.Name == mod.Name && m.Hash == mod.Hash })
	}
	var list []string
	for _, m := range next.Mods {
		if !sameMod(old.Mods, m) {
			list = append(list, m.Name+" "+m.Version)
		}
	}
	for _, m := range next.Disabled {
		if sameMod(old.Mods, m) {
			list = append(list, m.Name+" off")
		} else if !sameMod(old.Disabled, m) {
			list = append(list, m.Name+" "+m.Version+" (disabled)")
		}
	}
	// Legacy manifests can omit disabled mods entirely.
	for _, m := range old.Mods {
		named := func(n packs.Mod) bool { return n.Name == m.Name }
		if !slices.ContainsFunc(next.Mods, named) && !slices.ContainsFunc(next.Disabled, named) {
			list = append(list, m.Name+" off")
		}
	}
	for _, m := range old.Disabled {
		if !slices.ContainsFunc(next.Mods, func(n packs.Mod) bool { return n.Name == m.Name }) &&
			!slices.ContainsFunc(next.Disabled, func(n packs.Mod) bool { return n.Name == m.Name }) {
			list = append(list, m.Name+" removed")
		}
	}
	for _, name := range next.Configs {
		if !slices.Contains(old.Configs, name) {
			list = append(list, name)
			continue
		}
		before, after := releaseConfigHash(dir, old, name), releaseConfigHash(dir, next, name)
		if before == "" || after == "" {
			list = append(list, name+" (change unknown)")
		} else if before != after {
			list = append(list, name)
		}
	}
	for _, name := range old.Configs {
		if !slices.Contains(next.Configs, name) {
			list = append(list, name)
		}
	}
	return list, nil
}

// An empty mount point can look like a new slot. Require its save layout
// before treating an absent marker and Mods folder as a first install.
func keepInstalled(worlds, releases string, keep map[string]bool) error {
	save := filepath.Dir(worlds)
	id, err := installedID(save)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(worlds); err != nil || !info.IsDir() {
		return errors.New("world storage unavailable")
	}
	if id == "" {
		if _, err := os.Lstat(filepath.Join(save, "Mods")); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	linked, err := packs.LinkedReleases(save, releases)
	if err != nil {
		return err
	}
	keep[id] = true
	for _, release := range linked {
		keep[release] = true
	}
	return nil
}

// Keep the numbered releases, the draft and whatever a server still has
// installed. A game keeps its pack until its next launch, so read its links too.
func (h *Host) prune(mode, dir string, idx releaseIndex) {
	keep := map[string]bool{}
	for _, release := range idx.Releases {
		keep[release.ID] = true
	}
	keep[idx.Active], keep[idx.Staged] = true, true
	releases := filepath.Join(dir, "releases")
	for _, id := range h.modeServers(mode) {
		if err := keepInstalled(h.servers[id].config.WorldDir, releases, keep); err != nil {
			log.Printf("%s: defer pack cleanup: %v", id, err)
			return
		}
	}
	entries, err := os.ReadDir(releases)
	if err != nil {
		log.Printf("%s: list releases: %v", mode, err)
		return
	}
	for _, e := range entries {
		if keep[e.Name()] || !e.IsDir() || !packs.ValidID(e.Name()) {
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
	if !packs.ValidID(m.ID) {
		return "", errors.New("invalid package hash")
	}
	if err := validateMode(d.mode, m.Mods, pending); err != nil {
		return "", err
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

// Only enabled mods can satisfy a gamemode requirement.
func validateMode(name string, mods []packs.Mod, dir string) error {
	enabled := func(name string) bool {
		return slices.ContainsFunc(mods, func(m packs.Mod) bool { return m.Name == name })
	}
	for _, mode := range modes {
		present := enabled(mode.RequiredMod)
		if mode.Name == name && !present {
			return fmt.Errorf("missing required mod %s", mode.RequiredMod)
		}
		if mode.Name != name && present {
			return fmt.Errorf("%s belongs to a different gamemode", mode.RequiredMod)
		}
	}
	if name != "adventure" {
		return nil
	}
	if !enabled("AtlasGen") {
		return errors.New("missing required mod AtlasGen")
	}
	_, _, err := worldgen.AtlasSize(dir)
	return err
}
