package packs

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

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

// A slot may reference immutable binaries. Releases, uploads and all writable
// tML state (including enabled.json) still require real files.
type slotFile struct {
	data []byte
	link string
}

type change struct {
	path          string
	before, after slotFile
}

// LinkedReleases checks installed links with the same rules as installation.
// A partial install can still reference a release other than the marked one.
func LinkedReleases(save, releases string) ([]string, error) {
	root, err := openDir(save)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if info, err := root.Lstat("Mods"); err != nil || !info.IsDir() {
		return nil, errors.New("cannot inspect installed mods")
	}
	links, err := installedLinks(root, releases)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, target := range links {
		ids = append(ids, filepath.Base(filepath.Dir(filepath.Dir(target))))
	}
	return ids, nil
}

// Never read through a game-owned link. Only recognize an earlier install
// pointing at the same filename in the same mode's controller-owned store.
func installedLinks(root *os.Root, releases string) (map[string]string, error) {
	entries, err := fs.ReadDir(root.FS(), "Mods")
	if err != nil {
		return nil, err
	}
	links := make(map[string]string)
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".tmod") || entry.Type()&os.ModeSymlink == 0 {
			continue
		}
		path := "Mods/" + entry.Name()
		target, err := root.Readlink(path)
		dir := filepath.Dir(filepath.Dir(target))
		if err != nil || !ValidUpload(entry.Name()) || !ValidID(filepath.Base(dir)) ||
			filepath.Dir(dir) != releases || target != filepath.Join(dir, path) {
			return nil, fmt.Errorf("unsafe installed mod link %s", path)
		}
		for _, folder := range []string{dir, filepath.Join(dir, "Mods")} {
			if st, err := os.Lstat(folder); err != nil || !st.IsDir() {
				return nil, fmt.Errorf("invalid release directory for %s", path)
			}
		}
		if st, err := os.Lstat(target); err != nil || !st.Mode().IsRegular() {
			return nil, fmt.Errorf("invalid release file for %s", path)
		}
		links[path] = target
	}
	return links, nil
}

func replace(root *os.Root, path string, f slotFile) error {
	if f.link == "" && f.data == nil {
		return root.Remove(path)
	}
	tmp := filepath.Join(filepath.Dir(path), ".install-"+rand.Text())
	var err error
	if f.link != "" {
		err = root.Symlink(f.link, tmp)
	} else {
		err = writeNew(root, tmp, f.data)
	}
	if err != nil {
		return err
	}
	if err := root.Rename(tmp, path); err != nil {
		root.Remove(tmp)
		return err
	}
	return nil
}

func applyChanges(root *os.Root, changes []change) error {
	for i, c := range changes {
		if err := replace(root, c.path, c.after); err != nil {
			for j := i - 1; j >= 0; j-- {
				done := changes[j]
				err = errors.Join(err, replace(root, done.path, done.before))
			}
			return fmt.Errorf("install %s: %w", c.path, err)
		}
	}
	return nil
}

func backupChanges(dir string, changes []change) error {
	var old []file
	hasLinks := false
	for _, c := range changes {
		if c.before.link != "" {
			hasLinks = true
		}
		// The assigned release already preserves identical bytes.
		if c.before.data != nil && !bytes.Equal(c.before.data, c.after.data) {
			old = append(old, file{c.path, c.before.data})
		}
	}
	if !hasLinks && len(old) == 0 {
		return nil
	}
	if err := writeSnapshot(dir, old); err != nil {
		return err
	}
	root, err := openDir(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, c := range changes {
		if c.before.link != "" {
			if err := root.Symlink(c.before.link, c.path); err != nil {
				return err
			}
		}
	}
	return nil
}

// InstallVerified runs with the game stopped and its instance lock held. Fully validate
// before replacing any file, retain changed originals, and undo partial writes
// on error. Unrelated instance files (including worlds and SSC) are untouched.
func InstallVerified(packDir, saveDir, backupDir, id, world string) error {
	return InstallRelease(packDir, saveDir, backupDir, id, world, Manifest{})
}

// InstallRelease also retires files owned by the last installed release.
// Never infer ownership from a directory listing or a mod name prefix.
func InstallRelease(packDir, saveDir, backupDir, id, world string, previous Manifest) error {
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
	// Only managed, content-addressed releases have persistent paths. Private
	// staging folders and non-Linux installations continue to use copies.
	shared := runtime.GOOS == "linux" && filepath.IsAbs(packDir) &&
		filepath.Base(filepath.Dir(packDir)) == "releases" && filepath.Base(packDir) == id
	var links map[string]string
	if shared {
		links, err = installedLinks(root, filepath.Dir(packDir))
		if err != nil {
			return err
		}
	}
	var changes []change
	total := 0
	retire := make(map[string]string)
	for _, name := range previous.Configs {
		if ValidConfigName(name) {
			retire[strings.ToLower("ModConfigs/"+name)] = "ModConfigs/" + name
		}
	}
	for _, mod := range slices.Concat(previous.Mods, previous.Disabled) {
		if ValidUpload(mod.Name + ".tmod") {
			path := "Mods/" + mod.Name + ".tmod"
			retire[strings.ToLower(path)] = path
		}
	}
	for _, f := range files {
		delete(retire, strings.ToLower(f.path))
		if f.path == "ModConfigs/AtlasGen_WorldConfig.json" && world != "" {
			f.data, err = worldgen.ForSelectedWorld(world, f.data)
			if err != nil {
				return err
			}
		}
		c := change{path: f.path, after: slotFile{data: f.data}}
		if shared && strings.HasSuffix(f.path, ".tmod") {
			c.after.link = filepath.Join(packDir, f.path)
		}
		if target, ok := links[f.path]; ok {
			delete(links, f.path)
			if target == c.after.link {
				continue
			}
			c.before.link = target
		} else if data, err := readFile(root, f.path); err == nil {
			if c.after.link == "" && bytes.Equal(data, f.data) {
				continue
			}
			total += len(data)
			if total > maxPack {
				return errors.New("previous pack exceeds 256 MiB")
			}
			c.before.data = data
		} else if !os.IsNotExist(err) {
			return err
		}
		changes = append(changes, c)
	}
	// A rollback to a smaller package must not leave managed mods from a
	// later release visible to tML. Unmanaged files are left untouched.
	for path, target := range links {
		delete(retire, strings.ToLower(path))
		changes = append(changes, change{path: path, before: slotFile{link: target}})
	}
	// Configs and non-linked mods are writable copies. Include their local
	// contents in the same backup and undo plan as the replacements.
	for _, path := range retire {
		data, err := readFile(root, path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		total += len(data)
		if total > maxPack {
			return errors.New("previous pack exceeds 256 MiB")
		}
		changes = append(changes, change{path: path, before: slotFile{data: data}})
	}
	if len(changes) == 0 {
		return nil
	}
	if err = backupChanges(backupDir, changes); err != nil {
		return fmt.Errorf("back up previous pack: %w", err)
	}
	return applyChanges(root, changes)
}
