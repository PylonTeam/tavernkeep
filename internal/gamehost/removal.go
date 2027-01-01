package gamehost

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const removing = ".pylon-removing"

var errInterruptedRemoval = errors.New("Interrupted world removal. Check the host log and restart the controller to recover.")

func worldFiles(path string) ([]archiveFile, error) {
	var files []archiveFile
	base := strings.TrimSuffix(path, ".wld")
	for _, ext := range worldExtensions {
		path := base + ext
		info, err := os.Lstat(path)
		if os.IsNotExist(err) && ext != ".wld" {
			continue
		}
		if err != nil || !info.Mode().IsRegular() || ext == ".wld" && info.Size() == 0 {
			return nil, fmt.Errorf("unsafe or unavailable save %q", path)
		}
		files = append(files, archiveFile{path, info})
	}
	return files, nil
}

// Stage every file on the same filesystem under the exclusive world lock.
// A single directory rename commits the logical deletion. Failure to purge
// an already retired directory must not leave the caller with a stale list.
func removeWorldFiles(ctx context.Context, root string, files []archiveFile) (err error) {
	stage := filepath.Join(root, removing)
	if !realDirectory(root) {
		return fmt.Errorf("unsafe world directory %q", root)
	}
	if err := os.Mkdir(stage, 0700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, restoreWorldFiles(root))
		}
	}()
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !file.unchanged() {
			return fmt.Errorf("save changed: %s", file.path)
		}
		rel, err := filepath.Rel(root, file.path)
		if err != nil || !filepath.IsLocal(rel) {
			return fmt.Errorf("invalid world path %q", file.path)
		}
		dest := filepath.Join(stage, rel)
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return err
		}
		if err := os.Rename(file.path, dest); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	trash := filepath.Join(root, ".pylon-removed-"+rand.Text())
	if err := os.Rename(stage, trash); err != nil {
		return err
	}
	if err := os.RemoveAll(trash); err != nil {
		log.Printf("purge retired world files in %q: %v", trash, err)
	}
	return nil
}

func recoverWorldFiles(root string) error {
	if !realDirectory(root) {
		return fmt.Errorf("unsafe world directory %q", root)
	}
	release, err := lockWorld(root)
	if err != nil {
		return err
	}
	defer release()
	return restoreWorldFiles(root)
}

// Restore by linking first so a conflicting replacement is never clobbered.
// A crash between linking and unlinking is safe to retry.
func restoreWorldFiles(root string) error {
	stage := filepath.Join(root, removing)
	for _, sub := range []string{"Backups", ""} {
		dir := filepath.Join(stage, sub)
		if _, err := os.Lstat(dir); os.IsNotExist(err) && sub != "" {
			continue
		}
		if !realDirectory(dir) || !realDirectory(filepath.Join(root, sub)) {
			return fmt.Errorf("unsafe recovery directory %q", dir)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			valid := slices.ContainsFunc(worldExtensions[:], func(ext string) bool { return strings.HasSuffix(name, ext) })
			if sub == "Backups" {
				valid = strings.HasSuffix(name, ".zip")
			}
			if !entry.Type().IsRegular() || !valid {
				return fmt.Errorf("unexpected staged file %q", name)
			}
			from, to := filepath.Join(dir, name), filepath.Join(root, sub, name)
			if err := os.Link(from, to); err != nil {
				a, e1 := os.Lstat(from)
				b, e2 := os.Lstat(to)
				if e1 != nil || e2 != nil || !os.SameFile(a, b) {
					return err
				}
			}
			if err := os.Remove(from); err != nil {
				return err
			}
		}
		if err := os.Remove(dir); err != nil {
			return err
		}
	}
	return nil
}
