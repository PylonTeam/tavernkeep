package main

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	liveQuiet        = 10 * time.Second // A server that stops sending disappears.
	liveZipAge       = 5 * time.Second
	liveChanges      = 40 // At two updates a second, well over liveZipAge.
	maxLiveState     = 1 << 20
	maxLiveWorld     = 8 << 20
	maxLiveTileBytes = 64 << 20 // A large 8400 × 2400 world takes about 38 MiB.
)

// What one server looks like right now, held in memory only.
type liveServer struct {
	upload        sync.Mutex // Keep accepted uploads and their replay snapshots in the same order.
	delay         *liveDelay // Only the official upload side queues public updates.
	mu            sync.Mutex
	at            time.Time
	state         []byte
	updated       chan struct{} // Closed by the next update.
	tiles         []byte        // Two bytes per tile, column by column.
	worldRevision uint64        // Even a same-size replacement needs a new replay checkpoint.

	// Recently changed tiles. The oldest entry is number first.
	changes [][]byte
	first   int

	zipping  sync.Mutex
	zipped   []byte
	zippedAt time.Time
}

type liveFeed map[string]*liveServer

func newLiveFeed() liveFeed {
	f := liveFeed{}
	for _, s := range communityServers {
		f[s.ID] = &liveServer{updated: make(chan struct{})}
	}
	return f
}

// Live uploads have always accepted numeric ports with leading zeroes.
func (f liveFeed) sender(c *gin.Context) *liveServer {
	port, _ := strconv.Atoi(c.Query("port"))
	return f.server(c, serverIDByPort[strconv.Itoa(port)])
}

func (f liveFeed) server(c *gin.Context, id string) *liveServer {
	s := f[id]
	if s == nil {
		c.AbortWithStatus(http.StatusNotFound)
	}
	return s
}

func readLiveTiles(body io.Reader, limit int64) ([]byte, error) {
	zip, err := gzip.NewReader(body)
	if err != nil {
		return nil, err
	}
	defer zip.Close()
	tiles, err := io.ReadAll(io.LimitReader(zip, limit+1))
	if err != nil {
		return nil, err
	}
	if len(tiles) == 0 || int64(len(tiles)) > limit || len(tiles)%2 != 0 {
		return nil, fmt.Errorf("invalid world size, expected complete 16-bit tiles within %d bytes", limit)
	}
	return tiles, nil
}

func (f liveFeed) putWorld(c *gin.Context) {
	s := f.sender(c)
	if s == nil {
		return
	}
	compressed, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxLiveWorld))
	if err != nil {
		abortStatusError(c, http.StatusBadRequest, err)
		return
	}
	tiles, err := readLiveTiles(bytes.NewReader(compressed), maxLiveTileBytes)
	if err != nil {
		abortStatusError(c, http.StatusBadRequest, err)
		return
	}
	s.upload.Lock()
	defer s.upload.Unlock()
	c.Status(s.replaceWorld(tiles, compressed))
}

func (s *liveServer) replaceWorld(tiles, compressed []byte) int {
	s.zipping.Lock()
	defer s.zipping.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.delay.enqueue(delayedUpdate{world: compressed}) {
		return http.StatusServiceUnavailable
	}
	s.zipped, s.tiles = nil, tiles
	s.worldRevision++
	s.state, s.at = nil, time.Time{}
	// Past the number every viewer waits for, so they all load this world.
	s.first += len(s.changes) + 1
	s.changes = nil
	return http.StatusNoContent
}

type liveUpdate struct {
	State json.RawMessage
	Tiles []int // Index and new number, for each changed tile.
}

func (f liveFeed) putState(c *gin.Context) {
	s := f.sender(c)
	if s == nil {
		return
	}
	var update struct {
		liveUpdate
		MapReplayToken string
		MapReplayStart bool
	}
	if err := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxLiveState)).Decode(&update); err != nil {
		abortStatusError(c, http.StatusBadRequest, err)
		return
	}
	s.upload.Lock()
	defer s.upload.Unlock()
	status := s.apply(update.liveUpdate)
	if status == http.StatusNoContent && update.MapReplayToken != "" {
		if host, ok := c.Get("official"); ok {
			// The match tag is outside state, so it never enters either SSE stream.
			mapRecordings.capture(host.(OfficialIdentity), update.MapReplayToken, update.MapReplayStart, s, update.liveUpdate)
		}
	}
	c.Status(status)
}

func (s *liveServer) apply(update liveUpdate) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tiles == nil { // Tavernkeep restarted. The game server sends the world again.
		return http.StatusConflict
	}
	// Validate the full batch first. A rejected update must leave the world intact.
	for change := range slices.Chunk(update.Tiles, 2) {
		if len(change) != 2 || change[0] < 0 || change[0] >= len(s.tiles)/2 || change[1] < 0 || change[1] > math.MaxUint16 {
			return http.StatusBadRequest
		}
	}
	if !s.delay.enqueue(delayedUpdate{update: update}) {
		return http.StatusServiceUnavailable
	}
	for change := range slices.Chunk(update.Tiles, 2) {
		binary.LittleEndian.PutUint16(s.tiles[change[0]*2:], uint16(change[1]))
	}
	if len(update.Tiles) > 0 {
		tiles, _ := json.Marshal(update.Tiles)
		s.changes = append(s.changes, tiles)
	}
	if len(s.changes) > liveChanges {
		s.changes = slices.Delete(s.changes, 0, 1)
		s.first++
	}
	s.at, s.state = time.Now(), update.State
	close(s.updated)
	s.updated = make(chan struct{})
	return http.StatusNoContent
}

// Server-sent events: one connection per viewer, written to as updates arrive.
// A slow viewer skips states but never tiles.
func (f liveFeed) watch(c *gin.Context) {
	f.stream(c, nil)
}

func (f liveFeed) stream(c *gin.Context, auth *webAuth) {
	s := f.server(c, c.Query("id"))
	if s == nil {
		return
	}
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-store")
	c.Header("X-Accel-Buffering", "no") // Without it nginx holds small events back.
	next := -1
	for {
		// The initial request was authorized by requireAdmin. An open
		// stream must also stop if the session or admin entry goes away.
		if auth != nil && c.Writer.Written() && auth.current(c).Role != "admin" {
			fmt.Fprint(c.Writer, "event: denied\ndata: denied\n\n")
			c.Writer.Flush()
			return
		}
		events, cursor, updated := s.events(next)
		next = cursor
		if _, err := events.WriteTo(c.Writer); err != nil {
			return
		}
		c.Writer.Flush()
		select {
		case <-updated:
		case <-time.After(liveQuiet):
		case <-c.Request.Context().Done():
			return
		}
	}
}

// Read the events and subscribe to the next update under the same lock.
// A slow network write must never block the next upload.
func (s *liveServer) events(next int) (*bytes.Buffer, int, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	events := bytes.NewBufferString(":\n\n") // Keep quiet connections open.
	if time.Since(s.at) >= liveQuiet {
		return events, next, s.updated
	}
	fmt.Fprintf(events, "data: %s\n\n", s.state)
	if next < s.first {
		events.WriteString("event: world\ndata: load\n\n")
		// The cached world can be liveZipAge old. Include every retained change.
		next = s.first
	}
	for _, tiles := range s.changes[next-s.first:] {
		fmt.Fprintf(events, "event: tiles\ndata: %s\n\n", tiles)
	}
	return events, s.first + len(s.changes), s.updated
}

func (f liveFeed) getWorld(c *gin.Context) {
	s := f.server(c, c.Query("id"))
	if s == nil {
		return
	}
	body := s.zip()
	if body == nil {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Encoding", "gzip")
	c.Data(http.StatusOK, "application/octet-stream", body)
}

// Viewers that arrive within a few seconds share one compressed world.
func (s *liveServer) zip() []byte {
	s.zipping.Lock()
	defer s.zipping.Unlock()
	if s.zipped != nil && time.Since(s.zippedAt) < liveZipAge {
		return s.zipped
	}
	s.mu.Lock()
	tiles := bytes.Clone(s.tiles)
	s.mu.Unlock()
	if tiles == nil {
		return nil
	}
	s.zippedAt = time.Now()
	s.zipped = compressTiles(tiles)
	return s.zipped
}

func compressTiles(tiles []byte) []byte {
	var out bytes.Buffer
	zip, _ := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	zip.Write(tiles)
	zip.Close()
	return out.Bytes()
}
