package main

import (
	"bytes"
	"crypto/sha256"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	maxLogPageBytes     = 256 << 10
	maxLogDownloadBytes = 64 << 20
	logTailBytes        = 4 << 20
	logQuiet            = 20 * time.Second
)

// The writer only appends. A reader can keep a snapshot of the existing
// prefix without holding the lock during a slow download.
type logSnapshot struct {
	run    string
	start  int64 // File offset of data[0]. Nonzero for oversized logs.
	length int64 // Size reported by Pylon, including bytes still in transit.
	data   []byte
}

type serverLog struct {
	mu sync.Mutex
	logSnapshot
	owner [32]byte
	at    time.Time
}

func registerServerLogs(r *gin.Engine, auth *webAuth) {
	byID := make(map[string]*serverLog)
	byPort := make(map[string]*serverLog)
	for _, s := range communityServers {
		log := new(serverLog)
		byID[s.ID], byPort[strconv.Itoa(s.Port)] = log, log
	}
	// The map and chat stream is public. Log bytes never enter its state.
	r.PUT("/live/v1/log", officialAuthHandler, putServerLog(byPort))
	logs := r.Group("/admin/server-log", func(c *gin.Context) {
		c.Header("Cache-Control", "private, no-store")
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Referrer-Policy", "no-referrer")
	}, auth.requireAdmin)
	logs.GET("", readServerLog(byID, false))
	logs.GET("/download", readServerLog(byID, true))
}

var logRunID = regexp.MustCompile("^[0-9a-f]{32}$")

func putServerLog(byPort map[string]*serverLog) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, err := url.ParseQuery(c.Request.URL.RawQuery)
		run, tail := q.Get("run"), q.Has("tail")
		offset, e1 := strconv.ParseInt(q.Get("offset"), 10, 64)
		length, e2 := strconv.ParseInt(q.Get("length"), 10, 64)
		if err != nil || e1 != nil || e2 != nil || offset < 0 || offset > length || !logRunID.MatchString(run) ||
			len(q["port"]) != 1 || len(q["run"]) != 1 || len(q["offset"]) != 1 || len(q["length"]) != 1 ||
			(tail && (len(q["tail"]) != 1 || q.Get("tail") != "1" || length <= maxLogDownloadBytes || offset != length-logTailBytes)) {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		log := byPort[q.Get("port")]
		if log == nil {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		data, err := io.ReadAll(io.LimitReader(c.Request.Body, maxLogPageBytes+1))
		switch {
		case len(data) > maxLogPageBytes:
			c.AbortWithStatus(http.StatusRequestEntityTooLarge)
			return
		case err != nil || int64(len(data)) > length-offset || (len(data) == 0 && offset != length):
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		official := c.MustGet("official").(OfficialIdentity)
		owner := sha256.Sum256([]byte(official.Fingerprint))
		c.Status(log.append(owner, run, offset, length, tail, data))
	}
}

func (s *serverLog) append(owner [32]byte, run string, offset, length int64, tail bool, data []byte) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.at) < logQuiet && s.owner != owner {
		return http.StatusForbidden
	}
	if run != s.run || s.owner != owner {
		// After a Tavernkeep restart the next append or heartbeat asks
		// Pylon to replay the current file, even if the server is idle.
		if offset != 0 && !tail {
			return http.StatusConflict
		}
		if s.run == "" {
			time.AfterFunc(logQuiet, s.expire)
		}
		s.logSnapshot = logSnapshot{run: run, start: offset}
		s.owner = owner
	}
	i := offset - s.start
	if i == int64(len(s.data)) {
		s.data = append(s.data, data...)
		s.length = length
	} else if i < 0 || i > int64(len(s.data)) || !bytes.HasPrefix(s.data[i:], data) {
		// Only an exact retry of previously accepted bytes can overlap.
		return http.StatusConflict
	}
	if len(s.data) > maxLogDownloadBytes || (s.start > 0 && len(s.data) > 2*logTailBytes) {
		drop := len(s.data) - logTailBytes
		s.data = bytes.Clone(s.data[drop:])
		s.start += int64(drop)
	}
	s.at = time.Now()
	return http.StatusNoContent
}

// Drop private data even when nobody is watching the server.
func (s *serverLog) expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if remaining := logQuiet - time.Since(s.at); remaining > 0 {
		time.AfterFunc(remaining, s.expire)
		return
	}
	s.logSnapshot = logSnapshot{}
}

func (s *serverLog) snapshot() logSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.at) >= logQuiet {
		return logSnapshot{}
	}
	return s.logSnapshot
}

func readServerLog(byID map[string]*serverLog, download bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, err := url.ParseQuery(c.Request.URL.RawQuery)
		id, cursor := q.Get("id"), q.Get("cursor")
		withCursor := !download && len(q) == 2 && len(q["cursor"]) == 1 && cursor != ""
		if err != nil || len(q["id"]) != 1 || id == "" || (len(q) != 1 && !withCursor) {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		log := byID[id]
		if log == nil {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		s := log.snapshot()
		if s.run == "" || s.start+int64(len(s.data)) < s.length {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		if download {
			if s.start != 0 {
				c.AbortWithStatus(http.StatusRequestEntityTooLarge)
				return
			}
			c.Header("Content-Disposition", `attachment; filename="`+id+`.log"`)
			c.Data(http.StatusOK, "text/plain; charset=utf-8", s.data)
			return
		}
		page, err := s.page(id, cursor)
		if err != nil {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		c.JSON(http.StatusOK, page)
	}
}

type serverLogPage struct {
	Text   string `json:"text"`
	Cursor string `json:"cursor"`
	Reset  bool   `json:"reset"`
}

func (s logSnapshot) page(id, cursor string) (serverLogPage, error) {
	page := serverLogPage{Reset: true}
	prefix := id + "." + s.run
	start := max(0, len(s.data)-maxLogPageBytes)
	if cursor != "" {
		key, pos, ok := strings.Cut(cursor, ":")
		offset, err := strconv.ParseInt(pos, 10, 64)
		if !ok || key == "" || err != nil || offset < 0 {
			return page, ErrMalformedQuery
		}
		// A cursor must start at a complete line, even if edited by hand.
		i := offset - s.start
		if key == prefix && i >= int64(start) && i <= int64(len(s.data)) &&
			(offset == 0 || i > 0 && s.data[i-1] == '\n') {
			start, page.Reset = int(i), false
		}
	}
	data := s.data[start:]
	data = data[:bytes.LastIndexByte(data, '\n')+1]
	end := s.start + int64(start+len(data))
	if page.Reset && (start > 0 && s.data[start-1] != '\n' || start == 0 && s.start > 0) {
		data = data[bytes.IndexByte(data, '\n')+1:]
	}
	page.Text, page.Cursor = string(data), prefix+":"+strconv.FormatInt(end, 10)
	return page, nil
}
