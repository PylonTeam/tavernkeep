package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/gin-gonic/gin"
)

const (
	publicMatchLogHeader     = "# PvP Hub public match log v1\n"
	maxPublicMatchLogBytes   = 2 * 1024 * 1024
	matchLogDurationSlopSecs = 15
)

var (
	errInvalidPublicMatchLog = errors.New("invalid public match log")
	errForeignMatchLog       = errors.New("match belongs to another official host")
	errMatchLogConflict      = errors.New("a different public log already exists for this match")
	errMatchLogStorage       = errors.New("could not save public match log")
)

type publicMatchLogReceipt struct {
	LogURL string `json:"logUrl"`
}

func matchLogUploadHandler(c *gin.Context) {
	officialValue, _ := c.Get("official")
	official, ok := officialValue.(OfficialIdentity)
	if !ok {
		abortStatusError(c, http.StatusUnauthorized, ErrNoOfficialAuth)
		return
	}

	matchIDText := c.Param("id")
	matchID, err := strconv.ParseInt(matchIDText, 10, 64)
	if err != nil || matchID <= 0 || strconv.FormatInt(matchID, 10) != matchIDText {
		abortStatusError(c, http.StatusBadRequest, ErrMalformedQuery)
		return
	}

	contentType, params, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || contentType != "text/plain" ||
		(params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		c.AbortWithStatus(http.StatusUnsupportedMediaType)
		return
	}
	if c.Request.ContentLength > maxPublicMatchLogBytes {
		abortStatusError(c, http.StatusRequestEntityTooLarge, errInvalidPublicMatchLog)
		return
	}

	ctx := c.Request.Context()
	var owner string
	var duration int64
	err = db.QueryRowContext(ctx, `SELECT official_identity_fingerprint, "end" - "start"
		FROM match WHERE id = ?`, matchID).Scan(&owner, &duration)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		c.AbortWithStatus(http.StatusNotFound)
		return
	case err != nil:
		reportMatchLogDatabaseError(c, err)
		return
	case owner != official.Fingerprint:
		abortStatusError(c, http.StatusForbidden, errForeignMatchLog)
		return
	}

	body := http.MaxBytesReader(c.Writer, c.Request.Body, maxPublicMatchLogBytes)
	defer body.Close()
	data, err := io.ReadAll(body)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		abortStatusError(c, http.StatusRequestEntityTooLarge, errInvalidPublicMatchLog)
		return
	case err != nil || !validPublicMatchLog(string(data), duration):
		abortStatusError(c, http.StatusBadRequest, errInvalidPublicMatchLog)
		return
	}

	logURL, alreadyPublished, err := publishMatchLog(ctx, matchID, data)
	switch {
	case errors.Is(err, errMatchLogConflict):
		abortStatusError(c, http.StatusConflict, errMatchLogConflict)
	case errors.Is(err, errMatchLogStorage):
		c.Error(err)
		abortStatusError(c, http.StatusServiceUnavailable, errMatchLogStorage)
	case err != nil:
		reportMatchLogDatabaseError(c, err)
	case alreadyPublished:
		c.JSON(http.StatusOK, publicMatchLogReceipt{LogURL: logURL})
	default:
		c.JSON(http.StatusCreated, publicMatchLogReceipt{LogURL: logURL})
	}
}

func reportMatchLogDatabaseError(c *gin.Context, err error) {
	c.Error(fmt.Errorf("%w: %w", ErrDatabase, err))
	abortStatusError(c, http.StatusInternalServerError, ErrDatabase)
}

// Only fixed event names reach public object storage. Reject all source log
// text, player names, identifiers, private messages, addresses and paths.
func validPublicMatchLog(content string, duration int64) bool {
	eventLines, ok := strings.CutPrefix(content, publicMatchLogHeader+"[00:00:00] Match started\n")
	if !ok {
		return false
	}
	eventLines, ok = strings.CutSuffix(eventLines, "\n")
	if !ok {
		return false
	}

	var lastElapsed int64
	var ended bool
	for line := range strings.SplitSeq(eventLines, "\n") {
		elapsed, ok := matchLogElapsed(line)
		if !ok || elapsed < lastElapsed || ended {
			return false
		}
		switch line[11:] {
		case "Match ended":
			ended = true
		case "Player joined", "Player left", "Player changed team", "Player killed", "Boss spawned", "Boss defeated",
			"Objective completed", "Match paused", "Match resumed", "World save started", "Server warning", "Server error":
		default:
			return false
		}
		lastElapsed = elapsed
	}
	return ended && lastElapsed >= duration-matchLogDurationSlopSecs && lastElapsed <= duration+matchLogDurationSlopSecs
}

func matchLogElapsed(line string) (int64, bool) {
	if len(line) < 12 || line[0] != '[' || line[3] != ':' || line[6] != ':' || line[9:11] != "] " {
		return 0, false
	}
	var parts [3]int64
	for part, i := range []int{1, 4, 7} {
		tens, units := line[i], line[i+1]
		if tens < '0' || tens > '9' || units < '0' || units > '9' {
			return 0, false
		}
		parts[part] = int64(10*(tens-'0') + (units - '0'))
	}
	if parts[1] > 59 || parts[2] > 59 {
		return 0, false
	}
	return parts[0]*3600 + parts[1]*60 + parts[2], true
}

func publishMatchLog(ctx context.Context, matchID int64, data []byte) (string, bool, error) {
	digest := fmt.Sprintf("%x", sha256.Sum256(data))

	// Reserve the immutable key before touching storage. Concurrent different
	// content cannot overwrite it and identical uploads can recover a failed
	// transfer. Match listings show the URL only once storage has confirmed.
	_, err := db.ExecContext(ctx, `INSERT INTO match_log (match_id, sha256, byte_size)
		VALUES (?, ?, ?) ON CONFLICT(match_id) DO NOTHING`, matchID, digest, len(data))
	if err != nil {
		return "", false, err
	}
	var savedDigest string
	var publishedURL sql.NullString
	err = db.QueryRowContext(ctx, `SELECT sha256, log_url FROM match_log WHERE match_id = ?`, matchID).
		Scan(&savedDigest, &publishedURL)
	if err != nil {
		return "", false, err
	}
	if savedDigest != digest {
		return "", false, errMatchLogConflict
	}
	if publishedURL.Valid {
		return publishedURL.String, true, nil
	}

	filename := strconv.FormatInt(matchID, 10) + ".log"
	objectKey := "match-logs/" + filename
	_, err = s3Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:             aws.String(s3ReplayBucket),
		Key:                aws.String(objectKey),
		Body:               bytes.NewReader(data),
		ContentLength:      aws.Int64(int64(len(data))),
		ContentType:        aws.String("text/plain; charset=utf-8"),
		ContentDisposition: aws.String(`attachment; filename="match-` + filename + `"`),
		ACL:                types.ObjectCannedACLPublicRead,
	})
	if err != nil {
		return "", false, fmt.Errorf("%w: %w", errMatchLogStorage, err)
	}

	publicURL := url.URL{Scheme: "https", Host: s3Endpoint, Path: objectKey}
	logURL := publicURL.String()
	result, err := db.ExecContext(ctx, `UPDATE match_log SET log_url = ?, published_at = unixepoch()
		WHERE match_id = ? AND log_url IS NULL`, logURL, matchID)
	if err != nil {
		return "", false, err
	}
	updated, err := result.RowsAffected()
	return logURL, updated == 0, err
}
