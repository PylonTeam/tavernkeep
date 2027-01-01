package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func startTestReplayQueue(t *testing.T) {
	t.Helper()
	runTestReplayQueue(t, t.TempDir(), 100*time.Millisecond)
}

func runTestReplayQueue(t *testing.T, dir string, retry time.Duration) {
	t.Helper()
	q, err := newReplayQueue(dir)
	if err != nil {
		t.Fatal(err)
	}
	old := replays
	replays = q
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		q.run(ctx, retry)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		replays = old
	})
}

func waitForReplay(t *testing.T, id int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var ready bool
		if err := db.QueryRow("SELECT replay_url IS NOT NULL FROM match WHERE id=?", id).Scan(&ready); err != nil {
			t.Fatal(err)
		}
		if ready {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("waiting for replay upload")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type replayStorage func(*http.Request) (*http.Response, error)

func (s replayStorage) Do(r *http.Request) (*http.Response, error) { return s(r) }

func TestRestartPendingReplays(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `INSERT INTO match(id,start,end,game_mode,official_identity_subject,official_identity_fingerprint)
		VALUES (1,1,2,'duels','Host','test')`)
	dir := t.TempDir()
	before, err := newReplayQueue(dir)
	if err != nil {
		t.Fatal(err)
	}
	reese, recording := replayJob{id: 1}, replayJob{id: 1, parts: 2}
	// Even with a full notification channel the file must survive on disk.
	wake := before.wake[reese.worker()]
	for range cap(wake) {
		wake <- replayJob{}
	}
	for _, job := range []replayJob{reese, recording} {
		if err := before.stage(job, func(i int, dst io.Writer) error {
			_, err := fmt.Fprintf(dst, "%s/%d", job.name(), i)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// A repeated report cannot overwrite a pending file.
	if err := before.stage(reese, func(int, io.Writer) error {
		t.Fatal("attempt to replace a staged replay")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, bucket, endpoint := s3Client, s3ReplayBucket, s3Endpoint
	t.Cleanup(func() { s3Client, s3ReplayBucket, s3Endpoint = old, bucket, endpoint })
	s3ReplayBucket, s3Endpoint = "bucket", "example.invalid"
	offline := true
	s3Client = s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String("https://example.invalid"), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("access", "secret", ""), Retryer: aws.NopRetryer{},
		HTTPClient: replayStorage(func(r *http.Request) (*http.Response, error) {
			want := map[string]string{
				"/bucket/replay/Duels-1.reese":       "public-read 1-0/0",
				"/bucket/map-replays/v1/1.json.gz":   "private 1-2/0",
				"/bucket/map-replays/v1/1-1.json.gz": "private 1-2/1",
			}
			body, err := io.ReadAll(r.Body)
			got := r.Header.Get("X-Amz-Acl") + " " + string(body)
			if err != nil || want[r.URL.Path] != got {
				t.Errorf("unexpected replay %s: %s (%v)", r.URL.Path, got, err)
			}
			rec := httptest.NewRecorder()
			if offline && !strings.HasSuffix(r.URL.Path, "/1.json.gz") {
				rec.WriteHeader(http.StatusServiceUnavailable)
			}
			return rec.Result(), nil
		}),
	})
	before.scan(t.Context(), reese.worker())
	before.attempt(t.Context(), recording)
	var published bool
	if err := conn.QueryRow("SELECT replay_url IS NOT NULL OR EXISTS(SELECT 1 FROM match_map_replay) FROM match").Scan(&published); err != nil || published {
		t.Fatal("failed replay or partial map published", err)
	}

	// An object may reach storage just as the index write fails.
	offline = false
	arenasTestExec(t, conn, `CREATE TRIGGER reject_url BEFORE UPDATE OF replay_url ON match
		BEGIN SELECT RAISE(ABORT, 'fixture'); END`)
	before.scan(t.Context(), reese.worker())
	arenasTestExec(t, conn, "DROP TRIGGER reject_url")

	// A crash after publication but before cleanup must not cause another
	// PUT. The storage stub rejects anything except the first match.
	arenasTestExec(t, conn, `INSERT INTO match(id,start,end,game_mode,official_identity_subject,official_identity_fingerprint,replay_url)
		VALUES (2,1,2,'duels','Host','test','https://example.invalid/replay/Duels-2.reese')`)
	if err := before.stage(replayJob{id: 2}, func(int, io.Writer) error { return nil }); err != nil {
		t.Fatal(err)
	}

	// Start with an empty in-memory queue and no incoming requests.
	runTestReplayQueue(t, dir, time.Hour)
	waitForReplay(t, 1)
	deadline := time.Now().Add(5 * time.Second)
	for {
		entries, err := os.ReadDir(dir)
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("pending files after restart: %v %v", entries, err)
		}
		if len(entries) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var url string
	var parts int
	if err := conn.QueryRow("SELECT replay_url,part_count FROM match JOIN match_map_replay ON match.id=match_id").Scan(&url, &parts); err != nil ||
		url != "https://example.invalid/replay/Duels-1.reese" || parts != 2 {
		t.Fatal("restart did not publish both replays", err, url, parts)
	}
}

func TestIncompleteRecordingNeverQueued(t *testing.T) {
	dir := t.TempDir()
	q, err := newReplayQueue(dir)
	if err != nil {
		t.Fatal(err)
	}
	j := replayJob{id: 4, parts: 2}
	err = q.stage(j, func(i int, dst io.Writer) error {
		if i == 1 {
			return io.ErrUnexpectedEOF
		}
		_, err := io.WriteString(dst, "first")
		return err
	})
	if err != io.ErrUnexpectedEOF {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, j.name())); !os.IsNotExist(err) || len(q.wake[j.worker()]) != 0 {
		t.Fatal("incomplete map queued")
	}
}
