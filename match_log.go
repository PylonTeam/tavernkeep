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
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/gin-gonic/gin"
)

const maxMatchLogBytes = 8 * 1024 * 1024

var (
	errInvalidMatchLog   = errors.New("invalid match log")
	errForeignMatchLog   = errors.New("match belongs to another official host")
	errMatchLogConflict  = errors.New("a different log already exists for this match")
	errMatchLogStorage   = errors.New("could not save match log")
	nativeMatchLogHeader = regexp.MustCompile(`^\[(?:[01][0-9]|2[0-3]):[0-5][0-9]:[0-5][0-9]\.[0-9]{3}\] \[[A-Za-z0-9 ._#:+()/-]{1,80}/(?:TRACE|DEBUG|INFO|WARN|ERROR|FATAL)\] \[[A-Za-z0-9 ._+-]{1,80}\]:`)
)

func matchLogID(c *gin.Context) (int64, bool) {
	raw := c.Param("id")
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != raw {
		abortStatusError(c, http.StatusBadRequest, ErrMalformedQuery)
		return 0, false
	}
	return id, true
}

// Never fetch a URL stored in an old match row. Resolve only the two known
// object layouts in our own bucket, after requireAdmin checks the session.
func matchLogDownloadHandler(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	id, ok := matchLogID(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	var gameMode string
	var version int
	err := queryMatchLogStmt.QueryRowContext(ctx, id).Scan(&gameMode, &version)
	if errors.Is(err, sql.ErrNoRows) {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if err != nil {
		reportMatchLogDatabaseError(c, err)
		return
	}
	key := fmt.Sprintf("match-logs/v2/%d.log", id)
	if version == 1 {
		key = fmt.Sprintf("match-logs/%d.log", id)
	}
	object, err := s3Client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s3ReplayBucket), Key: aws.String(key)})
	if err != nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	defer object.Body.Close()
	data, err := io.ReadAll(io.LimitReader(object.Body, maxMatchLogBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxMatchLogBytes {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+matchAttachmentStem(gameMode, id)+`-ServerLog.log"`)
	c.Data(http.StatusOK, "text/plain; charset=utf-8", data)
}

func matchLogUploadHandler(c *gin.Context) {
	officialValue, _ := c.Get("official")
	official, ok := officialValue.(OfficialIdentity)
	if !ok {
		abortStatusError(c, http.StatusUnauthorized, ErrNoOfficialAuth)
		return
	}

	matchID, valid := matchLogID(c)
	if !valid {
		return
	}

	contentType, params, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || contentType != "text/plain" ||
		(params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		c.AbortWithStatus(http.StatusUnsupportedMediaType)
		return
	}
	if c.Request.ContentLength > maxMatchLogBytes {
		abortStatusError(c, http.StatusRequestEntityTooLarge, errInvalidMatchLog)
		return
	}

	ctx := c.Request.Context()
	var owner, gameMode string
	err = db.QueryRowContext(ctx, "SELECT official_identity_fingerprint, game_mode FROM match WHERE id = ?", matchID).
		Scan(&owner, &gameMode)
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

	body := http.MaxBytesReader(c.Writer, c.Request.Body, maxMatchLogBytes)
	defer body.Close()
	data, err := io.ReadAll(body)
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		abortStatusError(c, http.StatusRequestEntityTooLarge, errInvalidMatchLog)
		return
	case err != nil:
		abortStatusError(c, http.StatusBadRequest, errInvalidMatchLog)
		return
	}

	if !utf8.Valid(data) || !nativeMatchLogHeader.Match(bytes.TrimPrefix(data, []byte("\uFEFF"))) {
		abortStatusError(c, http.StatusBadRequest, errInvalidMatchLog)
		return
	}

	alreadyStored, err := storeMatchLog(ctx, matchID, gameMode, data)
	switch {
	case errors.Is(err, errMatchLogConflict):
		abortStatusError(c, http.StatusConflict, errMatchLogConflict)
	case errors.Is(err, errMatchLogStorage):
		c.Error(err)
		abortStatusError(c, http.StatusServiceUnavailable, errMatchLogStorage)
	case err != nil:
		reportMatchLogDatabaseError(c, err)
	case alreadyStored:
		c.JSON(http.StatusOK, gin.H{"stored": true})
	default:
		c.JSON(http.StatusCreated, gin.H{"stored": true})
	}
}

func reportMatchLogDatabaseError(c *gin.Context, err error) {
	c.Error(fmt.Errorf("%w: %w", ErrDatabase, err))
	abortStatusError(c, http.StatusInternalServerError, ErrDatabase)
}

func storeMatchLog(ctx context.Context, matchID int64, gameMode string, data []byte) (bool, error) {
	digest := fmt.Sprintf("%x", sha256.Sum256(data))

	// Reserve the immutable key before touching storage. Concurrent different
	// content cannot overwrite it and identical uploads can recover a failed
	// transfer. Match listings signal availability only once storage has confirmed.
	_, err := db.ExecContext(ctx, `INSERT INTO match_log_v2 (match_id, sha256, byte_size)
		VALUES (?, ?, ?) ON CONFLICT(match_id) DO NOTHING`, matchID, digest, len(data))
	if err != nil {
		return false, err
	}
	var savedDigest string
	var stored bool
	err = db.QueryRowContext(ctx, `SELECT sha256, published_at IS NOT NULL FROM match_log_v2 WHERE match_id = ?`, matchID).
		Scan(&savedDigest, &stored)
	if err != nil {
		return false, err
	}
	if savedDigest != digest {
		return false, errMatchLogConflict
	}
	if stored {
		return true, nil
	}

	objectKey := "match-logs/v2/" + strconv.FormatInt(matchID, 10) + ".log"
	filename := matchAttachmentStem(gameMode, matchID) + "-ServerLog.log"
	_, err = s3Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:             aws.String(s3ReplayBucket),
		Key:                aws.String(objectKey),
		Body:               bytes.NewReader(data),
		ContentLength:      aws.Int64(int64(len(data))),
		ContentType:        aws.String("text/plain; charset=utf-8"),
		ContentDisposition: aws.String(`attachment; filename="` + filename + `"`),
		ACL:                types.ObjectCannedACLPrivate,
	})
	if err != nil {
		return false, fmt.Errorf("%w: %w", errMatchLogStorage, err)
	}

	// Keep the receipt compatible with older databases without recording a public storage link.
	logURL := "/admin/match-logs/" + strconv.FormatInt(matchID, 10)
	result, err := db.ExecContext(ctx, `UPDATE match_log_v2 SET log_url = ?, published_at = unixepoch()
		WHERE match_id = ? AND log_url IS NULL`, logURL, matchID)
	if err != nil {
		return false, err
	}
	updated, err := result.RowsAffected()
	return updated == 0, err
}
