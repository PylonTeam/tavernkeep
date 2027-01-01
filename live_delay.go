package main

import (
	"bytes"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const spectatorDelay = 90 * time.Second

func registerLive(r *gin.Engine, auth *webAuth) {
	now, public := newLiveFeed(), newLiveFeed()
	for id, s := range now {
		s.delay = &liveDelay{target: public[id]}
	}
	r.PUT("/live/v1", officialAuthHandler, now.putState)
	r.PUT("/live/v1/world", officialAuthHandler, now.putWorld)
	r.GET("/live/v1", corsPublic, public.watch)
	r.GET("/live/v1/world", corsPublic, public.getWorld)
	r.GET("/admin/live/v1", auth.requireAdmin, func(c *gin.Context) { now.stream(c, auth) })
	r.GET("/admin/live/v1/world", auth.requireAdmin, now.getWorld)
}

// Each server has one ordered queue. Delaying only the event stream would
// still expose fresh terrain to anyone downloading the public world file.
type liveDelay struct {
	mu      sync.Mutex
	target  *liveServer
	pending []delayedUpdate
	bytes   int
}

type delayedUpdate struct {
	due    time.Time
	world  []byte // Retain full replacements compressed until playback.
	update liveUpdate
}

func (u delayedUpdate) size() int {
	return cap(u.world) + cap(u.update.State) + 8*cap(u.update.Tiles)
}

func (d *liveDelay) enqueue(u delayedUpdate) bool {
	if d == nil { // Already playing a delayed upload.
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	// Normally about 180 entries per active server. Reject overload so
	// Pylon retries with a full world instead of dropping a tile change.
	if len(d.pending) >= 512 || d.bytes+u.size() > 64<<20 {
		return false
	}
	u.due = time.Now().Add(spectatorDelay)
	d.pending = append(d.pending, u)
	d.bytes += u.size()
	if len(d.pending) == 1 {
		time.AfterFunc(spectatorDelay, d.play)
	}
	return true
}

func (d *liveDelay) play() {
	d.mu.Lock()
	for len(d.pending) > 0 {
		u := d.pending[0]
		if wait := time.Until(u.due); wait > 0 {
			time.AfterFunc(wait, d.play)
			d.mu.Unlock()
			return
		}
		d.mu.Unlock()

		// Keep the head in place until applied. Concurrent uploads queue
		// behind it while the public world is decompressed.
		if u.world != nil {
			tiles, err := readLiveTiles(bytes.NewReader(u.world), maxLiveTileBytes)
			if err == nil { // Already validated before enqueue.
				d.target.replaceWorld(tiles, nil)
			}
		} else {
			d.target.apply(u.update)
		}

		d.mu.Lock()
		d.pending[0] = delayedUpdate{}
		d.pending = d.pending[1:]
		d.bytes -= u.size()
	}
	d.mu.Unlock()
}
