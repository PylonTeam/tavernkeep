package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/gin-gonic/gin"
)

// The initial single-object recorder stored only match_id and available_at.
// Those existing objects keep their original path and count as one part.
func ensureReplayPartCount(conn *sql.DB) error {
	var exists bool
	if err := conn.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info('match_map_replay') WHERE name = 'part_count')").Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	_, err := conn.Exec("ALTER TABLE match_map_replay ADD COLUMN part_count INTEGER NOT NULL DEFAULT 1")
	return err
}

func mapReplayPath(id int64, part int) *string {
	if part == 0 {
		return aws.String(fmt.Sprintf("map-replays/v1/%d.json.gz", id))
	}
	return aws.String(fmt.Sprintf("map-replays/v1/%d-%d.json.gz", id, part))
}

// The last live upload may still be in flight when the independent match
// report commits. Closing the recorder must never block the game report.
func publishMapReplay(id int64, host OfficialIdentity, token string, start, end time.Time) {
	time.AfterFunc(5*time.Second, func() {
		m := mapRecordings.finish(host, token, start, end)
		if m == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if err := saveMapReplay(ctx, id, m); err != nil {
			log.Printf("Could not save map replay for match %d: %v", id, err)
		}
	})
}

func saveMapReplay(ctx context.Context, id int64, m *completedMap) error {
	// All objects remain private until the complete index is published in
	// SQLite. A failed upload must never make just the first few parts playable.
	for i := range m.parts {
		data, err := m.encode(i)
		if err != nil {
			return err
		}
		_, err = s3Client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String(s3ReplayBucket), Key: mapReplayPath(id, i),
			Body: bytes.NewReader(data), ContentLength: aws.Int64(int64(len(data))),
			ContentType: aws.String("application/gzip"), ACL: types.ObjectCannedACLPrivate,
		})
		if err != nil {
			return err
		}
	}
	available := time.Now().Add(spectatorDelay + time.Second).Unix()
	_, err := db.ExecContext(ctx, "INSERT INTO match_map_replay(match_id, part_count, available_at) VALUES (?, ?, ?)", id, len(m.parts), available)
	return err
}

func mapReplayHandler(c *gin.Context) {
	id, err := strconv.ParseInt(c.Query("id"), 10, 64)
	if err != nil || id <= 0 {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	serveMapReplay(c, id, "public, max-age=86400")
}

func adminMapReplayHandler(c *gin.Context) {
	if id, ok := matchLogID(c); ok {
		serveMapReplay(c, id, "private, no-store")
	}
}

func serveMapReplay(c *gin.Context, id int64, cacheControl string) {
	part, err := strconv.Atoi(c.DefaultQuery("part", "0"))
	if err != nil || part < 0 {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	ctx := c.Request.Context()
	var ready int
	err = db.QueryRowContext(ctx, "SELECT 1 FROM match_map_replay WHERE match_id=? AND part_count>? AND available_at<=unixepoch()", id, part).Scan(&ready)
	if errors.Is(err, sql.ErrNoRows) {
		c.Header("Cache-Control", "no-store")
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if err != nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	object, err := s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s3ReplayBucket), Key: mapReplayPath(id, part),
	})
	if err != nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	defer object.Body.Close()
	c.Header("Cache-Control", cacheControl)
	c.Header("Content-Encoding", "gzip")
	c.Header("Content-Type", "application/json")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Status(http.StatusOK)
	io.Copy(c.Writer, io.LimitReader(object.Body, maxMapReplayBytes))
}
