package main

import (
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
	q := replays
	time.AfterFunc(5*time.Second, func() {
		m := mapRecordings.finish(host, token, start, end)
		if m == nil {
			return
		}
		err := q.stage(replayJob{id: id, parts: len(m.parts)}, func(i int, dst io.Writer) error {
			data, err := m.encode(i)
			if err != nil {
				return err
			}
			_, err = dst.Write(data)
			return err
		})
		if err != nil {
			log.Printf("Could not stage map replay for match %d: %v", id, err)
		}
	})
}

// The route sets private cache headers for every response.
func adminMapReplayHandler(c *gin.Context) {
	id, ok := matchLogID(c)
	if !ok {
		return
	}
	part, err := strconv.Atoi(c.DefaultQuery("part", "0"))
	if err != nil || part < 0 {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	ctx := c.Request.Context()
	var ready int
	err = db.QueryRowContext(ctx, "SELECT 1 FROM match_map_replay WHERE match_id=? AND part_count>? AND available_at<=unixepoch()", id, part).Scan(&ready)
	if errors.Is(err, sql.ErrNoRows) {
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
	c.Header("Content-Encoding", "gzip")
	c.Header("Content-Type", "application/json")
	c.Status(http.StatusOK)
	io.Copy(c.Writer, io.LimitReader(object.Body, maxMapReplayBytes))
}
