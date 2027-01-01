package gamehost

import (
	"archive/zip"
	"bytes"
	"context"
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
	if err := s.checkLegacyWorlds(); err != nil {
		return err
	}
	if HasWorldName(list, name) {
		return errors.New("A world with this name is already archived. Choose another name.")
	}
	return nil
}

// The picker and archive format both require flat saves. Do not silently
// skip a legacy world or reuse its match number during an upgrade.
func (s *instance) checkLegacyWorlds() error {
	root := s.config.WorldDir
	dirs := []string{filepath.Join(root, "PylonWorlds")}
	if s.host.config.PackRoot != "" {
		dirs = append(dirs, filepath.Join(filepath.Dir(root), "save", "Worlds"))
	}
	for _, dir := range dirs {
		if _, err := os.Lstat(dir); os.IsNotExist(err) {
			continue
		}
		if !realDirectory(dir) {
			return errors.New("Cannot inspect legacy saves. Check the world directories before generation.")
		}
		err := filepath.WalkDir(dir, func(_ string, entry os.DirEntry, err error) error {
			if err != nil || entry.Type()&os.ModeSymlink != 0 || strings.HasSuffix(entry.Name(), ".wld") {
				return errors.New("Check legacy saves in " + filepath.Base(filepath.Dir(dir)) + "/" + filepath.Base(dir) + ". Move save pairs to Worlds and reselect the active world before generation.")
			}
			return nil
		})
		if err != nil {
			return err
		}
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

type worldArchive struct {
	archiveFile
	temp string // Empty when a matching archive already exists.
}

type archivedWorlds struct {
	archives []worldArchive
	sources  []archiveFile
}

// The caller holds the slot's exclusive world lock from preflight through
// selection and cleanup. Verify all archives before touching any live file.
func (s *instance) archiveWorlds(ctx context.Context, next string) (retired archivedWorlds, err error) {
	defer func() {
		if err != nil {
			retired.discard()
		}
	}()
	if err := ctx.Err(); err != nil {
		return retired, err
	}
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
		if err := ctx.Err(); err != nil {
			return retired, err
		}
		name, ok := strings.CutSuffix(entry.Name(), ".wld")
		if !ok || name == "" {
			continue
		}
		if !entry.Type().IsRegular() || strings.Contains(name, `\`) || name == next {
			return retired, fmt.Errorf("unsafe world %q", name)
		}
		files, err := worldFiles(filepath.Join(root, entry.Name()))
		if err != nil {
			return retired, err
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
		archive := worldArchive{archiveFile: archiveFile{path: filepath.Join(dir, name+".zip")}}
		if err := archive.prepare(ctx, root, files); err != nil {
			return retired, fmt.Errorf("%s: %w", archive.path, err)
		}
		retired.archives = append(retired.archives, archive)
		retired.sources = append(retired.sources, files...)
	}
	return retired, ctx.Err()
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

// A failed generation or selection must never reserve an old world's
// archive name. It can still be played and changed before the next retry.
func (a archivedWorlds) discard() {
	for _, archive := range a.archives {
		if archive.temp == "" {
			continue
		}
		if info, err := os.Lstat(archive.temp); err == nil && os.SameFile(info, archive.info) {
			os.Remove(archive.temp)
		}
	}
}

// Publish only after selection. Link without replacing anything, then
// verify identities and sync the archive directory before retiring saves.
func (a archivedWorlds) cleanup(ctx context.Context) error {
	if len(a.sources) == 0 {
		return nil
	}
	root := filepath.Dir(a.sources[0].path)
	if err := syncDirectory(root); err != nil {
		return err
	}
	for _, file := range a.sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !file.unchanged() {
			return fmt.Errorf("%s changed during archiving", file.path)
		}
	}
	for _, archive := range a.archives {
		if err := ctx.Err(); err != nil {
			return err
		}
		if archive.temp != "" {
			temp := archiveFile{archive.temp, archive.info}
			if !temp.unchanged() {
				return fmt.Errorf("%s changed before publication", archive.temp)
			}
			if err := os.Link(archive.temp, archive.path); err != nil {
				return err
			}
		}
		if !archive.unchanged() {
			return fmt.Errorf("%s changed during archiving", archive.path)
		}
	}
	if err := syncDirectory(filepath.Dir(a.archives[0].path)); err != nil {
		return err
	}
	return removeWorldFiles(ctx, root, a.sources)
}

func (a *worldArchive) prepare(ctx context.Context, root string, files []archiveFile) error {
	if info, err := os.Lstat(a.path); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("unsafe archive")
		}
		a.info = info
		return verifyArchive(ctx, root, a.path, files)
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(a.path), ".archiving-")
	if err != nil {
		return err
	}
	defer func() {
		if a.temp == "" {
			os.Remove(tmp.Name())
		}
	}()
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
		if err := file.copyTo(ctx, out); err != nil {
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
	if err := verifyArchive(ctx, root, tmp.Name(), files); err != nil {
		return err
	}
	a.temp = tmp.Name()
	return nil
}

// Limit cancellation latency during both compression and read-back.
// Wrapping the reader also avoids bypassing the check via os.File.WriteTo.
type archiveReader struct {
	ctx context.Context
	r   io.Reader
}

func (r archiveReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func (f archiveFile) copyTo(ctx context.Context, out io.Writer) error {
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
	_, err = io.Copy(out, archiveReader{ctx, in})
	return err
}

func verifyArchive(ctx context.Context, root, path string, files []archiveFile) error {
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
		_, err = io.Copy(got, archiveReader{ctx, in})
		in.Close()
		if err != nil {
			return err
		}
		if err := src.copyTo(ctx, expected); err != nil {
			return err
		}
		if !bytes.Equal(got.Sum(nil), expected.Sum(nil)) {
			return fmt.Errorf("contents differ for %q", entry.Name)
		}
	}
	return nil
}
