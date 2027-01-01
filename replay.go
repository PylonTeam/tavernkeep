package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const reeseWorkers = 3

var replays *replayQueue

type replayJob struct {
	id    int64
	parts int // zero for a Reese file, otherwise the expected number of private map parts
}

func (j replayJob) name() string {
	return fmt.Sprintf("%d-%d", j.id, j.parts)
}

// Assign each match to one worker so a retry can't race its own upload.
// Keep a separate worker for multipart maps.
func (j replayJob) worker() int {
	if j.parts > 0 {
		return reeseWorkers
	}
	return int(j.id % reeseWorkers)
}

type replayQueue struct {
	dir  string
	wake [reeseWorkers + 1]chan replayJob
}

func newReplayQueue(dir string) (*replayQueue, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	// Only unfinished writes use the temporary prefix. Clean them before
	// accepting any requests, never while an upload might be staging.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), ".writing-") {
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				return nil, err
			}
		}
	}
	q := &replayQueue{dir: dir}
	for i := range q.wake {
		q.wake[i] = make(chan replayJob, 32)
	}
	return q, nil
}

// The HTTP server removes multipart files on return. Stage a private copy
// after the match commits, before replying. The DB owns the canonical mode.
func queueReplay(id int64, header *multipart.FileHeader) error {
	return replays.stage(replayJob{id: id}, func(_ int, dst io.Writer) error {
		src, err := header.Open()
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = io.Copy(dst, src)
		return err
	})
}

// A directory rename makes all parts visible to workers in one step.
// Concurrent resubmissions cannot replace an existing nonempty directory.
func (q *replayQueue) stage(j replayJob, write func(int, io.Writer) error) error {
	dest := filepath.Join(q.dir, j.name())
	if info, err := os.Lstat(dest); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("invalid replay directory for match %d", j.id)
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	dir, err := os.MkdirTemp(q.dir, ".writing-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	for i := range max(1, j.parts) {
		f, err := os.OpenFile(filepath.Join(dir, strconv.Itoa(i)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		err = write(i, f)
		if err == nil {
			err = f.Sync()
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	if err := os.Rename(dir, dest); err != nil {
		if info, statErr := os.Lstat(dest); statErr == nil && info.IsDir() {
			return nil
		}
		return err
	}
	select {
	case q.wake[j.worker()] <- j:
	default: // The next disk scan picks up overflow.
	}
	return nil
}

func (q *replayQueue) run(ctx context.Context, retry time.Duration) {
	var workers sync.WaitGroup
	for i, wake := range q.wake {
		workers.Go(func() {
			tick := time.NewTicker(retry)
			defer tick.Stop()
			q.scan(ctx, i)
			for ctx.Err() == nil {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					q.scan(ctx, i)
				case j := <-wake:
					q.attempt(ctx, j)
				}
			}
		})
	}
	workers.Wait()
}

func (q *replayQueue) scan(ctx context.Context, worker int) {
	entries, err := os.ReadDir(q.dir)
	if err != nil {
		log.Printf("Could not scan pending replays: %v", err)
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		var j replayJob
		if _, err := fmt.Sscanf(entry.Name(), "%d-%d", &j.id, &j.parts); err == nil && entry.IsDir() &&
			j.id > 0 && j.parts >= 0 && j.parts <= maxMapParts && j.name() == entry.Name() && j.worker() == worker {
			q.attempt(ctx, j)
		}
	}
}

func (q *replayQueue) attempt(ctx context.Context, j replayJob) {
	dir := filepath.Join(q.dir, j.name())
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err := j.upload(ctx, dir); err != nil {
		log.Printf("Replay %s pending retry: %v", j.name(), err)
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		log.Printf("Could not clean up published replay %s: %v", j.name(), err)
	}
}

func (j replayJob) upload(ctx context.Context, dir string) error {
	// A crash can leave staged files after a successful database write.
	// Also guard against a duplicate signal or a stale match response.
	var mode string
	var published bool
	err := db.QueryRowContext(ctx, `SELECT game_mode, CASE WHEN ? = 0 THEN replay_url IS NOT NULL
		ELSE EXISTS(SELECT 1 FROM match_map_replay WHERE match_id=match.id) END FROM match WHERE id=?`,
		j.parts, j.id).Scan(&mode, &published)
	if err != nil || published {
		return err
	}
	key := "replay/" + matchAttachmentStem(mode, j.id) + ".reese"
	for i := range max(1, j.parts) {
		f, err := os.Open(filepath.Join(dir, strconv.Itoa(i)))
		if err != nil {
			return err
		}
		put := s3.PutObjectInput{
			Bucket: aws.String(s3ReplayBucket), Body: f,
			Key: &key, ACL: types.ObjectCannedACLPublicRead,
		}
		if j.parts > 0 {
			put.Key, put.ACL = mapReplayPath(j.id, i), types.ObjectCannedACLPrivate
			put.ContentType = aws.String("application/gzip")
		}
		_, err = s3Client.PutObject(ctx, &put)
		f.Close()
		if err != nil {
			return err
		}
	}
	if j.parts == 0 {
		replayURL := (&url.URL{Scheme: "https", Host: s3Endpoint, Path: key}).String()
		_, err = execUpdateMatchReplayStmt.ExecContext(ctx, replayURL, j.id)
	} else {
		available := time.Now().Add(spectatorDelay + time.Second).Unix()
		_, err = db.ExecContext(ctx, "INSERT INTO match_map_replay(match_id, part_count, available_at) VALUES (?, ?, ?)", j.id, j.parts, available)
	}
	return err
}
