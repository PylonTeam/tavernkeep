// Package packs manages immutable sets of enabled tModLoader mods and their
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
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

type Manifest struct {
	ID      string   `json:"id"`
	Mods    []Mod    `json:"mods"`
	Configs []string `json:"configs"`
}

const (
	enabled = "Mods/enabled.json"
	maxPack = 256 << 20
)

var (
	modName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,95}$`)
	configName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*_[A-Za-z_][A-Za-z0-9_]*\.json$`)
)

// ValidUpload accepts flat mod or ModConfig filenames. The enabled list is
// generated from the existing pack and uploaded mods, never from a web form.
func ValidUpload(name string) bool {
	if len(name) > 160 || !filepath.IsLocal(name) {
		return false
	}
	if stem, ok := strings.CutSuffix(name, ".tmod"); ok {
		return modName.MatchString(stem)
	}
	return configName.MatchString(name)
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
	limit := int64(1 << 20)
	if strings.HasSuffix(path, ".tmod") {
		limit = 128 << 20
	}
	info, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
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

// snapshot also accepts a legacy game save as the base. Only copy enabled
// mods and their JSON configs, ignoring disabled mods, saves and log files.
func snapshot(baseDir, uploadDir string) (Manifest, []file, error) {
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
	var paths []string
	for _, name := range names {
		if !modName.MatchString(name) || modSet[name] {
			return zero, nil, errors.New("invalid or duplicate mod in enabled.json")
		}
		modSet[name] = true
		paths = append(paths, name+".tmod")
	}
	inputs := map[string]*os.Root{}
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
			if name, ok := strings.CutSuffix(key, ".tmod"); ok {
				if !modSet[name] {
					names = append(names, name)
					paths = append(paths, key)
					modSet[name] = true
				}
			} else {
				paths = append(paths, key)
			}
		}
		if len(names) != baseline {
			list, _ = json.Marshal(names)
		}
	}
	if len(names) == 0 || len(names) > 128 {
		return zero, nil, errors.New("expected 1 to 128 enabled mods")
	}
	managed := func(filename string) bool {
		for _, name := range names {
			if strings.HasPrefix(filename, name+"_") {
				return true
			}
		}
		return false
	}
	configs, err := fs.ReadDir(base.FS(), "ModConfigs")
	if err != nil && !os.IsNotExist(err) {
		return zero, nil, err
	}
	for _, entry := range configs {
		key := entry.Name()
		if configName.MatchString(key) && managed(key) && inputs[key] == nil {
			paths = append(paths, key)
		}
	}
	if len(paths) > 512 {
		return zero, nil, errors.New("too many package files")
	}
	slices.Sort(paths)
	out := Manifest{Configs: []string{}}
	seen := map[string]bool{}
	files := []file{{enabled, list}}
	var refs []dependency
	total := len(list)
	for _, key := range paths {
		lower := strings.ToLower(key)
		if seen[lower] {
			return zero, nil, fmt.Errorf("duplicate filename %s", key)
		}
		seen[lower] = true
		mod := strings.HasSuffix(key, ".tmod")
		path := "ModConfigs/" + key
		if mod {
			path = "Mods/" + key
		} else if !managed(key) {
			return zero, nil, fmt.Errorf("%s does not belong to an enabled mod", key)
		}
		src, from := base, path
		if inputs[key] != nil {
			src, from = inputs[key], key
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
			m, deps, err := parseMod(data, strings.TrimSuffix(key, ".tmod"))
			if err != nil {
				return zero, nil, fmt.Errorf("%s: %w", key, err)
			}
			refs = append(refs, deps...)
			out.Mods = append(out.Mods, m)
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
	for _, f := range files {
		fmt.Fprintf(h, "%s %x\n", f.path, sha256.Sum256(f.data))
	}
	out.ID = hex.EncodeToString(h.Sum(nil))
	return out, files, nil
}

// A release contains exactly the files selected for deployment. Unlike an
// import from a game save, reject extra files before handing it to tML.
func verified(dir, id string) ([]file, error) {
	m, files, err := snapshot(dir, "")
	if err != nil {
		return nil, err
	}
	if m.ID != id {
		return nil, errors.New("package integrity check failed")
	}
	for name, count := range map[string]int{"Mods": len(m.Mods) + 1, "ModConfigs": len(m.Configs)} {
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

// Build overlays flat uploads on a base into a fresh private staging directory.
// An empty uploadDir imports the current enabled files without modification.
func Build(baseDir, uploadDir, dest string) (Manifest, error) {
	m, files, err := snapshot(baseDir, uploadDir)
	if err != nil {
		return Manifest{}, err
	}
	if err = writeSnapshot(dest, files); err != nil {
		return Manifest{}, err
	}
	return m, nil
}
