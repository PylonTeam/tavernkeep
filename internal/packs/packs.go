// Package packs manages immutable sets of tModLoader mods and their
// server configs. It never needs a live game's console or access to a world.
package packs

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

type Manifest struct {
	ID           string            `json:"id"`
	Mods         []Mod             `json:"mods"`
	Disabled     []Mod             `json:"disabled,omitempty"`
	Configs      []string          `json:"configs"`
	ConfigHashes map[string]string `json:"configHashes,omitempty"`
}

// Toggle changes only the enabled list. The mod and its configs stay in the
// release, including when a later upload updates a disabled mod.
type Toggle struct {
	Mod     string
	Enabled bool
}

// Edit applies to a managed release. If the base is a draft, ActiveDir is
// the original release whose enabled.json we can restore on a round trip.
type Edit struct {
	ActiveDir string
	Toggle    *Toggle
}

const (
	enabled     = "Mods/enabled.json"
	maxPack     = 256 << 20
	MaxFilename = 160
	MaxUpload   = 128 << 20 // Combined payload, excluding multipart headers.
)

var (
	releaseID  = regexp.MustCompile("^[a-f0-9]{64}$")
	modName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,95}$`)
	configName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*_[A-Za-z_][A-Za-z0-9_]*\.json$`)
)

func ValidID(id string) bool { return releaseID.MatchString(id) }

// ValidUpload accepts flat mod or ModConfig filenames. The enabled list is
// generated from the existing pack and uploaded mods, never from a web form.
func ValidUpload(name string) bool {
	if len(name) > MaxFilename || !filepath.IsLocal(name) {
		return false
	}
	if stem, ok := strings.CutSuffix(name, ".tmod"); ok {
		return modName.MatchString(stem)
	}
	return configName.MatchString(name)
}

func ValidConfigName(name string) bool {
	return strings.HasSuffix(name, ".json") && ValidUpload(name)
}

// Apply the same file limits while streaming uploads and reading them back.
func FileLimit(name string) int64 {
	if strings.HasSuffix(name, ".tmod") {
		return MaxUpload
	}
	return 1 << 20
}

func openDir(dir string) (*os.Root, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("expected a real directory")
	}
	return os.OpenRoot(dir)
}

func readFile(root *os.Root, path string) ([]byte, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > FileLimit(path) {
		return nil, fmt.Errorf("%s is unsafe or too large", path)
	}
	f, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !os.SameFile(info, st) {
		return nil, fmt.Errorf("%s changed while checking it", path)
	}
	data := make([]byte, info.Size())
	if _, err := io.ReadFull(f, data); err != nil {
		return nil, err
	}
	if _, err := f.Read(make([]byte, 1)); err != io.EOF {
		return nil, fmt.Errorf("%s changed while reading it", path)
	}
	return data, nil
}

func jsonBody(data []byte) []byte {
	return bytes.Trim(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), " \r\n\t")
}

// Reject duplicate object keys before the .NET loader gets to choose a value.
func validConfig(data []byte) bool {
	b := jsonBody(data)
	if len(b) == 0 || b[0] != '{' || !utf8.Valid(b) || !json.Valid(b) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var value func(int) bool
	value = func(depth int) bool {
		if depth > 64 {
			return false
		}
		t, err := d.Token()
		if err != nil {
			return false
		}
		if t != json.Delim('{') && t != json.Delim('[') {
			return true
		}
		keys := map[string]bool{}
		for d.More() {
			if t == json.Delim('{') {
				key, _ := d.Token()
				k := key.(string)
				if keys[k] {
					return false
				}
				keys[k] = true
			}
			if !value(depth + 1) {
				return false
			}
		}
		_, err = d.Token()
		return err == nil
	}
	return value(0)
}

type file struct {
	path string
	data []byte
}

// A release ID includes the exact bytes of enabled.json. Retain the original
// ordering and formatting whenever a draft restores the same enabled set.
// The remaining files (including disabled mods) are still hashed verbatim.
func restoreEnabled(dir string, names []string, list []byte) ([]byte, error) {
	root, err := openDir(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if info, err := root.Lstat("Mods"); err != nil || !info.IsDir() {
		return nil, errors.New("invalid active Mods folder")
	}
	original, err := readFile(root, enabled)
	var active []string
	if err != nil || json.Unmarshal(jsonBody(original), &active) != nil || active == nil {
		return nil, errors.New("missing or invalid active Mods/enabled.json")
	}
	slices.Sort(active)
	slices.Sort(names)
	if slices.Equal(names, active) {
		return original, nil
	}
	return list, nil
}

// Import only enabled files from a legacy save. In a managed release all
// .tmods are part of the content ID, even those omitted from enabled.json.
func snapshot(baseDir, uploadDir string, edit *Edit) (Manifest, []file, error) {
	var zero Manifest
	base, err := openDir(baseDir)
	if err != nil {
		return zero, nil, err
	}
	defer base.Close()
	for _, sub := range []string{"Mods", "ModConfigs"} {
		info, err := base.Lstat(sub)
		if sub == "ModConfigs" && os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.IsDir() {
			return zero, nil, fmt.Errorf("unsafe or missing %s folder", sub)
		}
	}
	list, err := readFile(base, enabled)
	var names []string
	if err != nil || json.Unmarshal(jsonBody(list), &names) != nil || names == nil {
		return zero, nil, errors.New("missing or invalid Mods/enabled.json")
	}
	modSet := map[string]bool{}
	// Exact upload names replace base files. Check case-only collisions
	// separately after gathering the complete package.
	inputs := map[string]*os.Root{}
	for _, name := range names {
		if !modName.MatchString(name) || modSet[name] {
			return zero, nil, errors.New("invalid or duplicate mod in enabled.json")
		}
		modSet[name] = true
		inputs[name+".tmod"] = base
	}
	if edit != nil {
		entries, err := fs.ReadDir(base.FS(), "Mods")
		if err != nil {
			return zero, nil, err
		}
		for _, entry := range entries {
			key := entry.Name()
			if key == "enabled.json" {
				continue
			}
			name, ok := strings.CutSuffix(key, ".tmod")
			if !ok || !ValidUpload(key) || !entry.Type().IsRegular() {
				return zero, nil, errors.New("unexpected contents of Mods")
			}
			if !modSet[name] {
				modSet[name] = false
				inputs[key] = base
			}
		}
	}
	if edit != nil && edit.Toggle != nil {
		toggle := edit.Toggle
		current, found := modSet[toggle.Mod]
		if !found {
			return zero, nil, errors.New("mod is not in this package")
		}
		if current == toggle.Enabled {
			return zero, nil, errors.New("mod already has the selected state")
		}
		modSet[toggle.Mod] = toggle.Enabled
		if toggle.Enabled {
			names = append(names, toggle.Mod)
			slices.Sort(names)
		} else {
			names = slices.DeleteFunc(names, func(name string) bool { return name == toggle.Mod })
		}
		list, _ = json.Marshal(names)
	}
	if uploadDir != "" {
		src, err := openDir(uploadDir)
		if err != nil {
			return zero, nil, err
		}
		defer src.Close()
		entries, err := fs.ReadDir(src.FS(), ".")
		if err != nil {
			return zero, nil, err
		}
		baseline := len(names)
		for _, entry := range entries {
			key := entry.Name()
			if !ValidUpload(key) || !entry.Type().IsRegular() {
				return zero, nil, errors.New("unexpected upload filename or type")
			}
			inputs[key] = src
			if name, mod := strings.CutSuffix(key, ".tmod"); mod {
				if _, exists := modSet[name]; !exists {
					names = append(names, name)
					modSet[name] = true
				}
			}
		}
		if len(names) != baseline {
			list, _ = json.Marshal(names)
		}
	}
	if len(names) == 0 || len(modSet) > 128 {
		return zero, nil, errors.New("expected at most 128 mods and at least one enabled mod")
	}
	if edit != nil && edit.ActiveDir != "" {
		list, err = restoreEnabled(edit.ActiveDir, names, list)
		if err != nil {
			return zero, nil, err
		}
	}
	configs, err := fs.ReadDir(base.FS(), "ModConfigs")
	if err != nil && !os.IsNotExist(err) {
		return zero, nil, err
	}
	for _, entry := range configs {
		key := entry.Name()
		if configName.MatchString(key) && ownsConfig(modSet, key) && inputs[key] == nil {
			inputs[key] = base
		}
	}
	return readPack(base, inputs, modSet, list)
}

// Configs stay with their mod even when it is disabled.
func ownsConfig(mods map[string]bool, filename string) bool {
	for name := range mods {
		if strings.HasPrefix(filename, name+"_") {
			return true
		}
	}
	return false
}

func readPack(base *os.Root, inputs map[string]*os.Root, mods map[string]bool, list []byte) (Manifest, []file, error) {
	var zero Manifest
	if len(inputs) > 512 {
		return zero, nil, errors.New("too many package files")
	}
	out := Manifest{Configs: []string{}}
	seen := map[string]bool{}
	files := []file{{enabled, list}}
	var refs []dependency
	total := len(list)
	for _, key := range slices.Sorted(maps.Keys(inputs)) {
		lower := strings.ToLower(key)
		if seen[lower] {
			return zero, nil, fmt.Errorf("duplicate filename %s", key)
		}
		seen[lower] = true
		name, mod := strings.CutSuffix(key, ".tmod")
		path := "ModConfigs/" + key
		if mod {
			path = "Mods/" + key
		} else if !ownsConfig(mods, key) {
			return zero, nil, fmt.Errorf("%s does not belong to a mod in this package", key)
		}
		src, from := inputs[key], key
		if src == base {
			from = path
		}
		data, err := readFile(src, from)
		if err != nil {
			return zero, nil, fmt.Errorf("cannot read %s: %w", key, err)
		}
		total += len(data)
		if total > maxPack {
			return zero, nil, errors.New("combined pack exceeds 256 MiB")
		}
		if mod {
			m, deps, err := parseMod(data, name)
			if err != nil {
				return zero, nil, fmt.Errorf("%s: %w", key, err)
			}
			if mods[m.Name] {
				refs = append(refs, deps...)
				out.Mods = append(out.Mods, m)
			} else {
				out.Disabled = append(out.Disabled, m)
			}
		} else {
			if !validConfig(data) {
				return zero, nil, fmt.Errorf("%s must be a valid JSON object with unique keys", key)
			}
			out.Configs = append(out.Configs, key)
		}
		files = append(files, file{path, data})
	}
	if err := checkDependencies(out.Mods, refs); err != nil {
		return zero, nil, err
	}
	h := sha256.New()
	if len(out.Configs) != 0 {
		out.ConfigHashes = make(map[string]string, len(out.Configs))
	}
	for _, f := range files {
		hash := sha256.Sum256(f.data)
		fmt.Fprintf(h, "%s %x\n", f.path, hash)
		if name, ok := strings.CutPrefix(f.path, "ModConfigs/"); ok {
			out.ConfigHashes[name] = hex.EncodeToString(hash[:])
		}
	}
	out.ID = hex.EncodeToString(h.Sum(nil))
	return out, files, nil
}

// A release contains exactly the files selected for deployment. Unlike an
// import from a game save, reject extra files before handing it to tML.
func verified(dir, id string) ([]file, error) {
	m, files, err := snapshot(dir, "", &Edit{})
	if err != nil {
		return nil, err
	}
	if m.ID != id {
		return nil, errors.New("package integrity check failed")
	}
	for name, count := range map[string]int{"Mods": len(m.Mods) + len(m.Disabled) + 1, "ModConfigs": len(m.Configs)} {
		entries, err := os.ReadDir(filepath.Join(dir, name))
		if err != nil || len(entries) != count {
			return nil, fmt.Errorf("unexpected contents of %s", name)
		}
	}
	return files, nil
}

func Verify(dir, id string) error {
	_, err := verified(dir, id)
	return err
}

// Config reads only a validated config from the exact immutable release.
// Keep its original JSON text so large numbers and whitespace survive edits.
func Config(dir, id, name string) (string, error) {
	if !ValidConfigName(name) {
		return "", errors.New("invalid config filename")
	}
	files, err := verified(dir, id)
	if err != nil {
		return "", err
	}
	for _, f := range files {
		if f.path == "ModConfigs/"+name {
			return strings.TrimPrefix(string(f.data), "\ufeff"), nil
		}
	}
	return "", errors.New("config is not in this package")
}

// Build overlays flat uploads on a base into a fresh private staging directory.
// An empty uploadDir imports the current enabled files without modification.
func Build(baseDir, uploadDir, dest string) (Manifest, error) {
	return build(baseDir, uploadDir, dest, nil)
}

// Stage starts from an already verified release, retaining disabled files.
func Stage(baseDir, uploadDir, dest string, edit Edit) (Manifest, error) {
	return build(baseDir, uploadDir, dest, &edit)
}

func build(baseDir, uploadDir, dest string, edit *Edit) (Manifest, error) {
	m, files, err := snapshot(baseDir, uploadDir, edit)
	if err != nil {
		return Manifest{}, err
	}
	if err = writeSnapshot(dest, files); err != nil {
		return Manifest{}, err
	}
	return m, nil
}
