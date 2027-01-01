package gamehost

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"

	"resin/tavernkeep/internal/packs"
)

const retainedReleases = 20

// A release is an assignment, not a distinct set of files. Restoring a pack
// gives it a new number without copying or changing the package itself.
type Release struct {
	Number       int            `json:"number"`
	At           int64          `json:"at"`
	Actor        string         `json:"actor"`
	Files        []string       `json:"files"`
	Pack         packs.Manifest `json:"pack"`
	RestoredFrom int            `json:"restoredFrom,omitempty"`
}

// Launchers read index.json too. Keep manifests in their existing sidecars.
type releaseRecord struct {
	Number       int      `json:"number"`
	At           int64    `json:"at"`
	Actor        string   `json:"actor"`
	Files        []string `json:"files"`
	ID           string   `json:"id"`
	RestoredFrom int      `json:"restoredFrom,omitempty"`
}

func (idx *releaseIndex) record(entry Audit) {
	idx.ReleaseNumber++
	r := releaseRecord{
		Number: idx.ReleaseNumber, ID: entry.Release, At: entry.At, Actor: entry.Actor,
		Files: append([]string{}, entry.Files...), RestoredFrom: entry.RestoredFrom,
	}
	idx.Releases = append([]releaseRecord{r}, idx.Releases[:min(retainedReleases-1, len(idx.Releases))]...)
}

// Only the controller migrates indexes, under the release lock. Persist the
// numbering before exposing it so a missing file cannot renumber a later
// restore request. Ordinary launches only need the active content ID.
func deploymentIndex(dir string) (releaseIndex, error) {
	idx, err := loadIndex(dir)
	if err != nil {
		return idx, err
	}
	if idx.ReleaseNumber == 0 && idx.Releases == nil {
		if err := idx.seedReleases(dir); err != nil {
			return idx, err
		}
		data, err := json.Marshal(idx)
		if err != nil {
			return idx, err
		}
		return idx, replaceFile(filepath.Join(dir, "index.json"), data)
	}
	invalid := errors.New("invalid numbered release history")
	if idx.ReleaseNumber < 1 || len(idx.Releases) != min(idx.ReleaseNumber, retainedReleases) || idx.Releases[0].ID != idx.Active {
		return idx, invalid
	}
	for i, r := range idx.Releases {
		if r.Number != idx.ReleaseNumber-i || !packs.ValidID(r.ID) || r.RestoredFrom < 0 || r.RestoredFrom >= r.Number {
			return idx, invalid
		}
		if r.RestoredFrom > 0 && idx.ReleaseNumber-r.RestoredFrom < len(idx.Releases) &&
			idx.Releases[idx.ReleaseNumber-r.RestoredFrom].ID != r.ID {
			return idx, invalid
		}
	}
	return idx, nil
}

// The old audit log holds at most 50 actions. Recover only known assignments
// whose files are still intact. recentAssignments can outlive that log, so
// a missing actor or time means the information is no longer available.
func (idx *releaseIndex) seedReleases(dir string) error {
	var candidates []Audit
	seen := map[string]bool{}
	for _, entry := range idx.History {
		if entry.Result == "assigned" && packs.ValidID(entry.Release) {
			candidates = append(candidates, entry)
			seen[entry.Release] = true
		}
	}
	if len(candidates) == 0 || candidates[0].Release != idx.Active {
		candidates = append([]Audit{{Release: idx.Active}}, candidates...)
		seen[idx.Active] = true
	}
	for _, id := range idx.RecentAssignments {
		if !seen[id] && packs.ValidID(id) {
			candidates = append(candidates, Audit{Release: id})
			seen[id] = true
		}
	}
	var available []Audit
	verified := map[string]bool{}
	for _, entry := range candidates {
		id := entry.Release
		if _, ok := verified[id]; !ok {
			_, err := manifest(dir, id)
			verified[id] = err == nil && packs.Verify(releaseDir(dir, id), id) == nil
		}
		if !verified[id] {
			if id == idx.Active {
				return errors.New("cannot verify the active package")
			}
			continue
		}
		available = append(available, entry)
		if len(available) == retainedReleases {
			break
		}
	}
	slices.Reverse(available)
	for _, entry := range available {
		idx.record(entry)
	}
	idx.RecentAssignments = nil
	return nil
}

func (idx *releaseIndex) restore(dir, mode string, number int) (string, error) {
	if idx.Staged != "" {
		return "", errors.New("Apply or discard the staged changes before restoring a release.")
	}
	if number == idx.ReleaseNumber {
		return "", errors.New("That release is already active.")
	}
	offset := idx.ReleaseNumber - number
	if number < 1 || offset < 0 || offset >= len(idx.Releases) {
		return "", errors.New("That release is no longer available.")
	}
	id := idx.Releases[offset].ID
	m, err := manifest(dir, id)
	path := releaseDir(dir, id)
	if err != nil || packs.Verify(path, id) != nil || validateMode(mode, m.Mods, path) != nil {
		return "", errors.New("The saved release is missing or failed verification.")
	}
	return id, nil
}
