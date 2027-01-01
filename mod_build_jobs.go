package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log"
	"maps"
	"os"
	"slices"
	"time"

	"resin/tavernkeep/internal/packs"
)

const (
	buildParallelism = 3
	maxBuildJobs     = 48
	maxBuildStorage  = 512 << 20
	buildTTL         = 24 * time.Hour
)

type buildJob struct {
	buildStatus
	actor    string
	staging  bool
	artifact *builtMod
}

type builtMod struct {
	file   *os.File
	remove bool
	size   int64
	digest [sha256.Size]byte
	hash   string
}

func (m *builtMod) close() {
	if m != nil {
		m.file.Close()
		if m.remove {
			if err := os.Remove(m.file.Name()); err != nil && !os.IsNotExist(err) {
				log.Printf("remove cached build: %v", err)
			}
		}
	}
}

// Use private, process-local files. Unlink the open descriptor immediately
// where supported so even an abrupt shutdown leaves no artifact on disk.
func saveBuiltMod(name string, data io.Reader) (*builtMod, error) {
	file, err := os.CreateTemp("", "tavernkeep-build-*")
	if err != nil {
		return nil, errors.New("Cannot store the build artifact.")
	}
	m := &builtMod{file: file, remove: os.Remove(file.Name()) != nil}
	m.size, err = io.Copy(file, io.LimitReader(data, packs.MaxUpload+1))
	if err != nil || m.size == 0 || m.size > packs.MaxUpload {
		m.close()
		return nil, errors.New("Invalid or oversized build artifact.")
	}
	raw := make([]byte, m.size)
	if _, err := file.ReadAt(raw, 0); err != nil {
		m.close()
		return nil, errors.New("Cannot read the build artifact.")
	}
	mod, err := packs.InspectMod(raw, name)
	if err != nil {
		m.close()
		return nil, err
	}
	m.hash, m.digest = mod.Hash, sha256.Sum256(raw)
	return m, nil
}

// Call under b.mu. A staging request keeps its files until the body has
// been read. IDs are only matched against the caller's own jobs.
func (b *modBuilds) find(actor, mode, id string) *buildJob {
	for _, j := range b.jobs {
		if j.ID == id && j.actor == actor && j.Mode == mode &&
			(j.ExpiresAt == 0 || j.ExpiresAt > time.Now().UnixMilli()) {
			return j
		}
	}
	return nil
}

func (b *modBuilds) cleanup() {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
		case <-b.ctx.Done():
		}
		b.mu.Lock()
		stopped := b.ctx.Err() != nil
		b.prune()
		b.mu.Unlock()
		if stopped {
			return
		}
	}
}

func (b *modBuilds) prune() {
	now := time.Now().UnixMilli()
	b.jobs = slices.DeleteFunc(b.jobs, func(j *buildJob) bool {
		if !j.staging && (b.ctx.Err() != nil || j.ExpiresAt > 0 && j.ExpiresAt <= now) {
			j.artifact.close()
			return true
		}
		return false
	})
}

// Resolve dependencies in request order for each operator and mode. Each
// explicit selection overrides earlier pins. The workflow itself runs in
// parallel as soon as its sources are known.
func (b *modBuilds) prior(job *buildJob) map[string]string {
	pins := map[string]string{}
	for _, j := range b.jobs {
		if j == job {
			break
		}
		if j.actor == job.actor && j.Mode == job.Mode && j.Status != "failed" {
			if j.Pins == nil {
				return nil
			}
			maps.Copy(pins, j.Pins)
		}
	}
	return pins
}

func (b *modBuilds) enqueue(actor string, status buildStatus) (buildStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.prune()
	job := &buildJob{buildStatus: status, actor: actor}
	for i, j := range b.jobs {
		if j.actor != actor || j.Mode != job.Mode || j.Mod != job.Mod || j.Branch != job.Branch || j.Commit != job.Commit || j.Status == "failed" {
			continue
		}
		if matchesDependencies(j, b.jobs[i+1:]) {
			return j.buildStatus, nil
		}
	}
	if len(b.jobs) >= maxBuildJobs {
		return buildStatus{}, errors.New("Build queue is full. Discard old builds or try again later.")
	}
	b.jobs = append(b.jobs, job)
	b.schedule()
	return status, nil
}

func matchesDependencies(j *buildJob, later []*buildJob) bool {
	for _, next := range later {
		if next.actor != j.actor || next.Mode != j.Mode || next.Status == "failed" {
			continue
		}
		if sha := j.Pins[next.Mod]; sha != "" && next.Commit != sha {
			return false
		}
	}
	return true
}

func (b *modBuilds) schedule() {
	for _, j := range b.jobs {
		if b.running >= buildParallelism || b.ctx.Err() != nil {
			return
		}
		if j.Status != "queued" {
			continue
		}
		prior := b.prior(j)
		if prior == nil {
			continue
		}
		b.running++
		j.Status = "building"
		go b.run(j, prior)
	}
}

func (b *modBuilds) run(job *buildJob, prior map[string]string) {
	ctx, cancel := context.WithTimeout(b.ctx, 35*time.Minute)
	defer cancel()
	var artifact *builtMod
	const denied = "Deployment permission was revoked."
	build := func() error {
		if !b.allowed(job.actor) {
			return errors.New(denied)
		}
		pins, err := b.builder.Resolve(ctx, job.Mod, job.Branch, job.Commit, prior)
		if err != nil {
			return err
		}
		b.mu.Lock()
		job.Pins = pins
		b.schedule()
		b.mu.Unlock()
		if !b.allowed(job.actor) {
			return errors.New(denied)
		}
		return b.builder.Build(ctx, job.ID, job.Mod, pins, func(run int64) {
			b.mu.Lock()
			job.RunID = run
			b.mu.Unlock()
		}, func(data io.Reader) error {
			if !b.allowed(job.actor) {
				return errors.New(denied)
			}
			artifact, err = saveBuiltMod(job.Mod, data)
			return err
		})
	}
	err := build()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.running--
	b.prune()
	if ctx.Err() != nil {
		err = errors.New("Build timed out or was interrupted. Try again.")
	}
	if err == nil && artifact == nil {
		err = errors.New("Missing build artifact.")
	}
	if err == nil {
		size := artifact.size
		for _, j := range b.jobs {
			if j.artifact != nil {
				size += j.artifact.size
			}
		}
		if size > maxBuildStorage {
			err = errors.New("Build storage is full. Discard old builds and try again.")
		}
	}
	job.ExpiresAt = time.Now().Add(buildTTL).UnixMilli()
	if err != nil {
		artifact.close()
		job.Status, job.Error = "failed", err.Error()
	} else {
		job.Status, job.Hash, job.artifact = "ready", artifact.hash, artifact
	}
	log.Printf("actor=%s mode=%s mod=%s commit=%s run=%d build=%s", job.actor, job.Mode, job.Mod, job.Commit, job.RunID, job.Status)
	b.schedule()
}
