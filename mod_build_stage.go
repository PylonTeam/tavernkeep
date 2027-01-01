package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"slices"

	"github.com/gin-gonic/gin"
	"resin/tavernkeep/internal/gamehost"
	"resin/tavernkeep/internal/packs"
)

func (b *modBuilds) selectBuilds(actor, mode string, ids []string) ([]*buildJob, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var selected []*buildJob
	var size int64
	seen := map[string]bool{}
	for _, id := range ids {
		j := b.find(actor, mode, id)
		if j == nil || j.Status != "ready" || j.staging {
			return nil, errors.New("Choose ready builds that have not expired or been discarded.")
		}
		if seen[j.Mod] {
			return nil, errors.New("Select only one build per mod.")
		}
		seen[j.Mod] = true
		size += j.artifact.size
		if size > packs.MaxUpload {
			return nil, errors.New("Stage up to 128 MiB at a time.")
		}
		selected = append(selected, j)
	}
	for _, j := range selected {
		j.staging = true
	}
	return selected, nil
}

func (b *modBuilds) releaseBuilds(jobs []*buildJob) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, j := range jobs {
		j.staging = false
	}
	b.prune()
}

// The host checks the same revision again under its release lock. Send one
// multipart request so the host validates the entire proposed pack together.
func (b *modBuilds) stage(c *gin.Context) {
	form, err := buildForm(c, "id", "revision")
	mode, revision := form.Get("mode"), form.Get("revision")
	if err != nil || len(form["id"]) == 0 || revision == "" || len(revision) > 128 {
		c.JSON(400, gin.H{"error": "Choose builds and a package revision."})
		return
	}
	actor := c.GetString("webAdmin")
	jobs, err := b.selectBuilds(actor, mode, form["id"])
	if err != nil {
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	defer b.releaseBuilds(jobs)
	view, ok := b.current(c, mode, revision)
	if !ok {
		return
	}
	body, contentType, err := buildUpload(mode, revision, jobs)
	if err != nil {
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	ctx := c.Request.Context()
	if err := b.recordBuilds(ctx, view, jobs); err != nil {
		c.JSON(409, gin.H{"error": err.Error()})
		return
	}
	if !requireDeployer(c, b.allowed(actor)) {
		return
	}
	view, code, err := b.host.Deploy(ctx, "", actor, contentType, body)
	if err != nil {
		c.JSON(code, gin.H{"error": err.Error()})
		b.auth.audit(c, mode, "build.stage")
		return
	}
	b.auth.enrichDeployment(c, &view, nil, true)
	c.JSON(200, view)
}

func buildUpload(mode, revision string, jobs []*buildJob) (*bytes.Buffer, string, error) {
	var form bytes.Buffer
	size := 1024
	for _, j := range jobs {
		size += int(j.artifact.size) + 256
	}
	form.Grow(size)
	writer := multipart.NewWriter(&form)
	for _, field := range [][2]string{{"mode", mode}, {"action", "stage"}, {"revision", revision}} {
		if err := writer.WriteField(field[0], field[1]); err != nil {
			return nil, "", err
		}
	}
	for _, j := range jobs {
		part, err := writer.CreateFormFile("files", j.Mod+".tmod")
		if err != nil {
			return nil, "", err
		}
		m := j.artifact
		start := form.Len()
		n, err := io.Copy(part, io.NewSectionReader(m.file, 0, m.size))
		if err != nil || n != m.size || sha256.Sum256(form.Bytes()[start:]) != m.digest {
			return nil, "", fmt.Errorf("The cached %s package changed. Discard it and rebuild.", j.Mod)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return &form, writer.FormDataContentType(), nil
}

// Store provenance before crossing the host boundary. Even if the client
// disconnects or a revision race rejects the stage, a verified hash still
// identifies its source. Never attribute a hash returned by a later request.
func (b *modBuilds) recordBuilds(ctx context.Context, view gamehost.Deployment, jobs []*buildJob) error {
	fail := func(err error) error {
		log.Printf("record mod build: %v", err)
		return errors.New("Cannot verify and save build history. Try again.")
	}
	tx, err := b.auth.db.BeginTx(ctx, nil)
	if err != nil {
		return fail(err)
	}
	defer tx.Rollback()
	pins := map[string]string{}
	merge := func(sources map[string]string) error {
		for name, sha := range sources {
			if prev := pins[name]; prev != "" && prev != sha {
				return fmt.Errorf("Builds use different commits of %s (%.7s and %.7s). Build %s first, then rebuild its dependents and stage them together.", name, prev, sha, name)
			}
			pins[name] = sha
		}
		return nil
	}
	replacing := map[string]bool{}
	for _, j := range jobs {
		if err := merge(j.Pins); err != nil {
			return err
		}
		replacing[j.Mod] = true
	}
	// Include previous stages in this draft, even after a service restart.
	// An unchanged active mod or an explicit manual upload may have no pins.
	if view.Staged != nil {
		active := map[string]string{}
		for _, mod := range slices.Concat(view.Active.Mods, view.Active.Disabled) {
			active[mod.Name] = mod.Hash
		}
		for _, mod := range slices.Concat(view.Staged.Mods, view.Staged.Disabled) {
			if replacing[mod.Name] || mod.Hash == active[mod.Name] {
				continue
			}
			var commit string
			var raw sql.NullString
			err := tx.QueryRowContext(ctx, "SELECT commit_id, pins FROM mod_builds LEFT JOIN mod_build_pins USING(hash) WHERE hash=?", mod.Hash).Scan(&commit, &raw)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return fail(err)
			}
			sources := map[string]string{mod.Name: commit}
			if raw.Valid {
				if err := json.Unmarshal([]byte(raw.String), &sources); err != nil {
					return fail(err)
				}
			}
			if err := merge(sources); err != nil {
				return err
			}
		}
	}
	for _, j := range jobs {
		data, err := json.Marshal(j.Pins)
		if err != nil {
			return fail(err)
		}
		// Different commits can produce byte-identical builds. Keep the
		// first verified source, including for hashes recorded before pins.
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO mod_builds(hash,commit_id) VALUES(?,?)", j.Hash, j.Commit); err != nil {
			return fail(err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO mod_build_pins(hash,pins) SELECT hash,? FROM mod_builds WHERE hash=? AND commit_id=?", string(data), j.Hash, j.Commit); err != nil {
			return fail(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fail(err)
	}
	return nil
}
