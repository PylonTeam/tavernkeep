package gamehost

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

var (
	errArchive        = errors.New("could not archive previous worlds")
	errArchiveCleanup = errors.New("new world selected, archive cleanup failed")
)

func (s *instance) archiveDir() string {
	if root := s.host.config.WorldArchive; root != "" && ServerMode(s.config.ID) == "adventure" {
		return filepath.Join(root, s.config.ID)
	}
	return ""
}

func realDirectory(path string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	return err == nil && resolved == path
}

// Archive directories are provisioned separately. Never silently create a
// replacement when the backup volume is unavailable or follow a symlink.
func (s *instance) archivedWorlds() ([]World, error) {
	dir := s.archiveDir()
	if dir == "" {
		return nil, nil
	}
	if !realDirectory(dir) {
		return nil, errors.New("The Adventure world archive is unavailable.")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, errors.New("The Adventure world archive is unavailable.")
	}
	var list []World
	for _, entry := range entries {
		if name, ok := strings.CutSuffix(entry.Name(), ".zip"); ok {
			list = append(list, World{Name: name})
		}
	}
	return list, nil
}

func (s *instance) checkArchive(name string) error {
	list, err := s.archivedWorlds()
	if err != nil {
		return err
	}
	if HasWorldName(list, name) {
		return errors.New("A world with this name is already archived. Choose another name.")
	}
	return nil
}

type archiveFile struct {
	path string
	info os.FileInfo
}

func (f archiveFile) unchanged() bool {
	if !realDirectory(filepath.Dir(f.path)) {
		return false
	}
	info, err := os.Lstat(f.path)
	return err == nil && os.SameFile(info, f.info) && info.Size() == f.info.Size() && info.ModTime().Equal(f.info.ModTime())
}

type archivedWorlds struct {
	archives, sources []archiveFile
}

// The caller holds the slot's exclusive world lock from preflight through
// selection and cleanup. Verify all archives before touching any live file.
func (s *instance) archiveWorlds(next string) (archivedWorlds, error) {
	var retired archivedWorlds
	dir := s.archiveDir()
	if dir == "" {
		return retired, nil
	}
	if err := s.checkArchive(next); err != nil {
		return retired, err
	}
	root := s.config.WorldDir
	if !realDirectory(root) {
		return retired, fmt.Errorf("unsafe world directory %q", root)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return retired, err
	}
	var backups []os.DirEntry
	backupDir := filepath.Join(root, "Backups")
	if info, err := os.Lstat(backupDir); err == nil {
		if !info.IsDir() {
			return retired, fmt.Errorf("unsafe backup directory %q", backupDir)
		}
		backups, err = os.ReadDir(backupDir)
		if err != nil {
			return retired, err
		}
	} else if !os.IsNotExist(err) {
		return retired, err
	}
	for _, entry := range entries {
		name, ok := strings.CutSuffix(entry.Name(), ".wld")
		if !ok || name == "" {
			continue
		}
		if !entry.Type().IsRegular() || strings.Contains(name, `\`) || name == next {
			return retired, fmt.Errorf("unsafe world %q", name)
		}
		var files []archiveFile
		for _, ext := range worldExtensions {
			path := filepath.Join(root, name+ext)
			info, err := os.Lstat(path)
			if os.IsNotExist(err) && ext != ".wld" {
				continue
			}
			if err != nil || !info.Mode().IsRegular() || ext == ".wld" && info.Size() == 0 {
				return retired, fmt.Errorf("unsafe or unavailable save %q", path)
			}
			files = append(files, archiveFile{path, info})
		}
		for _, backup := range backups {
			date, ok := strings.CutSuffix(backup.Name(), "-"+name+".zip")
			if _, err := time.Parse(time.DateOnly, date); !ok || err != nil {
				continue
			}
			info, err := backup.Info()
			if err != nil || !info.Mode().IsRegular() {
				return retired, fmt.Errorf("unsafe backup %q", backup.Name())
			}
			files = append(files, archiveFile{filepath.Join(backupDir, backup.Name()), info})
		}
		archive := archiveFile{path: filepath.Join(dir, name+".zip")}
		if err := archive.prepare(root, files); err != nil {
			return retired, fmt.Errorf("%s: %w", archive.path, err)
		}
		retired.archives = append(retired.archives, archive)
		retired.sources = append(retired.sources, files...)
	}
	return retired, syncDirectory(dir)
}

func syncDirectory(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// Only called after the selection marker has been replaced. A cleanup
// failure leaves the new world selected and the verified archives intact.
func (a archivedWorlds) cleanup() error {
	if len(a.sources) == 0 {
		return nil
	}
	if err := syncDirectory(filepath.Dir(a.sources[0].path)); err != nil {
		return err
	}
	for _, files := range [][]archiveFile{a.archives, a.sources} {
		for _, f := range files {
			if !f.unchanged() {
				return fmt.Errorf("%s changed during archiving", f.path)
			}
		}
	}
	for _, f := range a.sources {
		if err := os.Remove(f.path); err != nil {
			return err
		}
	}
	return nil
}

// Publish by linking, so even a concurrent writer cannot be overwritten.
// A retry after a failed selection may reuse an exact, verified archive.
func (a *archiveFile) prepare(root string, files []archiveFile) error {
	if info, err := os.Lstat(a.path); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("unsafe archive")
		}
		a.info = info
		return verifyArchive(root, a.path, files)
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(a.path), ".archiving-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	w := zip.NewWriter(tmp)
	for _, file := range files {
		header, err := zip.FileInfoHeader(file.info)
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, file.path)
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(name)
		if !strings.HasSuffix(name, ".zip") {
			header.Method = zip.Deflate
		}
		out, err := w.CreateHeader(header)
		if err != nil {
			return err
		}
		if err := file.copyTo(out); err != nil {
			return err
		}
	}
	if err := w.Close(); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	// Remember the exact file we verified, even if its final name is
	// replaced between publication and cleanup.
	a.info, err = tmp.Stat()
	if err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := verifyArchive(root, tmp.Name(), files); err != nil {
		return err
	}
	return os.Link(tmp.Name(), a.path)
}

func (f archiveFile) copyTo(out io.Writer) error {
	if !f.unchanged() {
		return fmt.Errorf("source changed: %s", f.path)
	}
	in, err := os.Open(f.path)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil || !os.SameFile(info, f.info) {
		return fmt.Errorf("source changed: %s", f.path)
	}
	_, err = io.Copy(out, in)
	return err
}

func verifyArchive(root, path string, files []archiveFile) error {
	r, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer r.Close()
	if len(r.File) != len(files) {
		return errors.New("different archive contents")
	}
	want := make(map[string]archiveFile, len(files))
	for _, f := range files {
		name, err := filepath.Rel(root, f.path)
		if err != nil {
			return err
		}
		want[filepath.ToSlash(name)] = f
	}
	for _, entry := range r.File {
		src, ok := want[entry.Name]
		if !ok || !entry.Mode().IsRegular() || entry.UncompressedSize64 != uint64(src.info.Size()) {
			return fmt.Errorf("unexpected entry %q", entry.Name)
		}
		delete(want, entry.Name)
		in, err := entry.Open()
		if err != nil {
			return err
		}
		got, expected := sha256.New(), sha256.New()
		_, err = io.Copy(got, in)
		in.Close()
		if err != nil {
			return err
		}
		if err := src.copyTo(expected); err != nil {
			return err
		}
		if !bytes.Equal(got.Sum(nil), expected.Sum(nil)) {
			return fmt.Errorf("contents differ for %q", entry.Name)
		}
	}
	return nil
}
