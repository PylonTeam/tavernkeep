package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// The replay is a stream of snapshots and tile changes, separate from Reese.
// Only the official uploader and its per-game GUID can complete a recording.
type mapReplayKey struct{ owner, token string }

func (host OfficialIdentity) replayKey(token string) mapReplayKey {
	if host.HostID != 0 {
		return mapReplayKey{fmt.Sprintf("host:%d", host.HostID), token}
	}
	return mapReplayKey{host.Fingerprint, token}
}

var mapRecordings = replayStore{active: make(map[mapReplayKey]*mapRecording)}

type replayStore struct {
	mu     sync.Mutex
	active map[mapReplayKey]*mapRecording
}

type replayWorld struct {
	Width   int     `json:"width"`
	Height  int     `json:"height"`
	Surface float64 `json:"surface"`
}

type replayLook struct {
	SkinVariant     int      `json:"skinVariant"`
	Hair            int      `json:"hair"`
	HairColor       uint32   `json:"hairColor"`
	SkinColor       uint32   `json:"skinColor"`
	EyeColor        uint32   `json:"eyeColor"`
	ShirtColor      uint32   `json:"shirtColor"`
	UnderShirtColor uint32   `json:"underShirtColor"`
	PantsColor      uint32   `json:"pantsColor"`
	ShoeColor       uint32   `json:"shoeColor"`
	Direction       int      `json:"direction"`
	Head            int      `json:"head"`
	Body            int      `json:"body"`
	Legs            int      `json:"legs"`
	Accessories     [][3]int `json:"accessories,omitempty"`
	Dyes            [3]int   `json:"dyes"`
	SpiritAnimal    string   `json:"spiritAnimal,omitempty"`
}

// Attacks are sampled relative to the owning frame. Keep them out of the
// appearance dictionary, which can be referenced long after a swing ends.
type replayAttack struct {
	Item       int     `json:"item"`
	OffsetMS   int     `json:"offsetMs"`
	DurationMS int     `json:"durationMs"`
	Direction  int     `json:"direction"`
	Angle      float64 `json:"angle"`
	Style      string  `json:"style"`
}

type replayAttacks []replayAttack

// An invalid optional pose should not cost the rest of the match. Limit
// decoding as well as storage, and never copy unknown fields into a replay.
func (a *replayAttacks) UnmarshalJSON(b []byte) error {
	*a = nil
	d := json.NewDecoder(bytes.NewReader(b))
	if t, err := d.Token(); err != nil || t != json.Delim('[') {
		return nil
	}
	last := -3000
	for i := 0; i < 16 && d.More(); i++ {
		// Angle and offset are the only fields for which zero is valid.
		var event struct {
			replayAttack
			Angle  *float64 `json:"angle"`
			Offset *int     `json:"offsetMs"`
		}
		if d.Decode(&event) != nil || event.Angle == nil || event.Offset == nil {
			continue
		}
		e := event.replayAttack
		e.Angle, e.OffsetMS = *event.Angle, *event.Offset
		if e.Item < 1 || e.Item > 65535 || e.OffsetMS < last || e.OffsetMS > 0 ||
			e.DurationMS < 1 || e.DurationMS > 3000 || (e.Direction != 1 && e.Direction != -1) ||
			e.Angle < -3.142 || e.Angle > 3.142 {
			continue
		}
		switch e.Style {
		case "swing", "thrust", "shoot", "hold":
			*a = append(*a, e)
			last = e.OffsetMS
		}
	}
	return nil
}

// Allowlist fields even inside the arrays. Chat and extra fields in the
// uploaded game state (including future ones) must not enter the archive.
type replaySnapshot struct {
	Players []struct {
		Name    string        `json:"name"`
		SteamID string        `json:"steamId,omitempty"`
		Look    *replayLook   `json:"look,omitempty"`
		LookRef int           `json:"lookRef,omitempty"`
		Team    uint8         `json:"team"`
		X       float64       `json:"x"`
		Y       float64       `json:"y"`
		Life    int           `json:"life"`
		MaxLife int           `json:"maxLife"`
		Dead    bool          `json:"dead"`
		Motion  string        `json:"motion,omitempty"`
		Attacks replayAttacks `json:"attacks,omitempty"`
	} `json:"players"`
	Markers []struct {
		Kind string  `json:"kind"`
		Type int     `json:"type"`
		Name string  `json:"name"`
		Team uint8   `json:"team"`
		X    float64 `json:"x"`
		Y    float64 `json:"y"`
	} `json:"markers"`
	Outlines []struct {
		X      float64 `json:"x"`
		Y      float64 `json:"y"`
		Width  float64 `json:"width"`
		Height float64 `json:"height"`
		Color  string  `json:"color"`
	} `json:"outlines"`
}

type replayFrame struct {
	replaySnapshot
	At         int64  `json:"at,omitempty"`
	Checkpoint []byte `json:"checkpoint,omitempty"`
	Tiles      []int  `json:"tiles,omitempty"`
}

const (
	mapPartDuration      = 15 * time.Minute
	maxMapReplayBytes    = 16 << 20 // one independently downloadable part
	maxMapReplayJSON     = 40 << 20
	maxMapRecordingBytes = 160 << 20
	maxMapParts          = 64
	maxMapFrames         = 50_000
	// Normal uploads are 500 ms apart, or 3 s while idle. Allow a retry
	// and a world resend, but don't publish a long outage as a frozen map.
	maxMapGap = 25 * time.Second
)

// The exact start/end come from the official report, which arrives after play.
// Store the game clock separately from compressed snapshots until then.
type mapPart struct {
	times []int64
	data  bytes.Buffer
}

type mapRecording struct {
	lastSeen                     time.Time // Protected by the store lock.
	mu                           sync.Mutex
	source                       *liveServer
	world                        replayWorld
	revision                     uint64
	parts                        []*mapPart
	zip                          *gzip.Writer
	frames, partSize, compressed int
	lastAt                       int64
	last                         replaySnapshot
	looks                        map[string]int
	closed                       bool
}

func (store *replayStore) capture(host OfficialIdentity, token string, first bool, source *liveServer, update liveUpdate) {
	if host.Fingerprint == "" || !pylonGUID.MatchString(token) {
		return
	}
	key := host.replayKey(token)
	now := time.Now()
	store.mu.Lock()
	for k, rec := range store.active {
		if now.Sub(rec.lastSeen) > 10*time.Minute {
			delete(store.active, k)
		}
	}
	rec := store.active[key]
	// After a restart a world resend is enough to resume live viewing, but
	// it can never turn the remaining tail into a new match recording.
	if rec == nil && first && len(store.active) < 2*len(communityServers) {
		rec = &mapRecording{source: source}
		store.active[key] = rec
	}
	if rec == nil || rec.source != source {
		store.mu.Unlock()
		return
	}
	rec.lastSeen = now
	store.mu.Unlock()

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if !rec.closed && !rec.append(update) {
		rec.closed = true
		rec.zip, rec.parts, rec.looks = nil, nil, nil
	}
}

func (r *mapRecording) append(update liveUpdate) bool {
	var state struct {
		At    int64       `json:"at"`
		World replayWorld `json:"world"`
		replaySnapshot
	}
	if json.Unmarshal(update.State, &state) != nil || state.Players == nil || state.Markers == nil || state.Outlines == nil {
		return false
	}
	world := state.World
	if world.Width < 1 || world.Width > 8400 || world.Height < 1 || world.Height > 8400 ||
		state.At <= 0 || r.frames >= maxMapFrames || (r.frames > 0 &&
		(r.world != world || state.At < r.lastAt || state.At-r.lastAt > maxMapGap.Milliseconds())) {
		return false
	}

	tiles, ok := r.checkpoint(world, state.At)
	if !ok {
		return false
	}
	frame := replayFrame{replaySnapshot: state.replaySnapshot, Tiles: update.Tiles}
	if tiles != nil {
		if len(r.parts) >= maxMapParts || !r.closePart() {
			return false
		}
		part := &mapPart{}
		r.parts = append(r.parts, part)
		r.zip, _ = gzip.NewWriterLevel(&part.data, gzip.BestSpeed)
		r.world, r.looks, r.partSize = world, make(map[string]int), 0
		// The live world already includes this frame's tile changes.
		frame.Checkpoint, frame.Tiles = compressTiles(tiles), nil
	}
	r.recordLooks(&frame)
	r.lastAt, r.last = state.At, frame.replaySnapshot
	r.frames++
	return r.writeFrame(frame, state.At)
}

// Validate the live terrain and copy it only at a part boundary. Compression
// happens after releasing the live feed so viewers can keep reading.
func (r *mapRecording) checkpoint(world replayWorld, at int64) ([]byte, bool) {
	s := r.source
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.tiles) != 2*world.Width*world.Height {
		return nil, false
	}
	if len(r.parts) > 0 && r.revision == s.worldRevision {
		part := r.parts[len(r.parts)-1]
		if at-part.times[0] < mapPartDuration.Milliseconds() &&
			r.partSize < maxMapReplayJSON-(2<<20) && part.data.Len() < maxMapReplayBytes-(2<<20) {
			return nil, true
		}
	}
	r.revision = s.worldRevision
	return bytes.Clone(s.tiles), true
}

// Each part gets its own dictionary. Never trust a client-supplied reference.
func (r *mapRecording) recordLooks(frame *replayFrame) {
	for i := range frame.Players {
		p := &frame.Players[i]
		switch p.Motion {
		case "run", "jump", "idle":
		default:
			p.Motion = ""
		}
		p.LookRef = 0
		if p.Look == nil {
			continue
		}
		if len(p.Look.Accessories) > 70 || len(p.Look.SpiritAnimal) > 64 {
			p.Look = nil
			continue
		}
		key, _ := json.Marshal(p.Look)
		if ref := r.looks[string(key)]; ref != 0 {
			p.Look, p.LookRef = nil, ref
		} else if len(r.looks) < 4096 {
			r.looks[string(key)] = len(r.looks) + 1
		}
	}
}

func (r *mapRecording) writeFrame(frame replayFrame, at int64) bool {
	part := r.parts[len(r.parts)-1]
	b, err := json.Marshal(frame)
	if err != nil {
		return false
	}
	part.times = append(part.times, at)
	r.zip.Write(b)
	r.zip.Write([]byte{'\n'})
	r.partSize += len(b) + 32 // timestamp and separator
	return r.partSize < maxMapReplayJSON-4096 && r.compressed+part.data.Len() <= maxMapRecordingBytes
}

func (r *mapRecording) closePart() bool {
	if r.zip == nil {
		return true
	}
	if r.zip.Close() != nil {
		return false
	}
	r.zip = nil
	r.compressed += r.parts[len(r.parts)-1].data.Len()
	return r.compressed <= maxMapRecordingBytes
}

type replayIndex struct {
	World    replayWorld `json:"world"`
	Duration int64       `json:"durationMs"`
	Starts   []int64     `json:"parts"`
}

type completedMap struct {
	replayIndex
	parts []*mapPart
}

func (store *replayStore) finish(host OfficialIdentity, token string, start, end time.Time) *completedMap {
	key := host.replayKey(token)
	store.mu.Lock()
	rec := store.active[key]
	delete(store.active, key)
	store.mu.Unlock()
	if rec == nil {
		return nil
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	from, to := start.UnixMilli(), end.UnixMilli()
	duration := to - from
	if rec.closed || len(rec.parts) == 0 || duration <= 0 || duration > int64(24*time.Hour/time.Millisecond) {
		return nil
	}
	rec.closed = true
	// The mode's UTC interval excludes lobby and countdown. Arrival time at
	// Tavernkeep (including time spent uploading a world or Reese) is irrelevant.
	first := rec.parts[0].times[0]
	if first < from-1000 || first > from+maxMapGap.Milliseconds() ||
		rec.lastAt < to-maxMapGap.Milliseconds() || rec.lastAt > to+1000 {
		return nil
	}

	// Hold the last observed state up to the exact reported end, without
	// rebasing old attacks onto a new timestamp or applying tiles twice.
	for i := range rec.last.Players {
		rec.last.Players[i].Attacks = nil
	}
	if (rec.frames == 1 || rec.lastAt < to) && !rec.writeFrame(replayFrame{replaySnapshot: rec.last}, to) {
		return nil
	}
	if !rec.closePart() {
		return nil
	}
	m := &completedMap{replayIndex: replayIndex{World: rec.world, Duration: duration}, parts: rec.parts}
	var previous int64
	for i, part := range m.parts {
		for j, at := range part.times {
			part.times[j] = min(duration, max(0, at-from))
		}
		if i == 0 {
			part.times[0] = 0
		} else if part.times[0] <= previous {
			return nil
		}
		previous = part.times[len(part.times)-1]
		m.Starts = append(m.Starts, part.times[0])
	}
	return m
}

// Join bounded newline-delimited records with the final clock and seek index.
// Re-encode one part at a time; never materialize an entire match's JSON.
func (m *completedMap) encode(i int) ([]byte, error) {
	part := m.parts[i]
	src, err := gzip.NewReader(bytes.NewReader(part.data.Bytes()))
	if err != nil {
		return nil, err
	}
	defer src.Close()
	lines := bufio.NewReader(src)
	var buf bytes.Buffer
	out, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	header, err := json.Marshal(m.replayIndex)
	if err != nil {
		return nil, err
	}
	out.Write(header[:len(header)-1])
	out.Write([]byte(`,"frames":[`))
	for j, at := range part.times {
		b, err := lines.ReadBytes('\n')
		if err != nil {
			return nil, err
		}
		if j > 0 {
			out.Write([]byte{','})
		}
		// The body is a marshalled replayFrame with its zero “at” omitted.
		fmt.Fprintf(out, `{"at":%d,`, at)
		out.Write(b[1:])
	}
	out.Write([]byte("]}"))
	if err := out.Close(); err != nil {
		return nil, err
	}
	if buf.Len() > maxMapReplayBytes {
		return nil, fmt.Errorf("map replay part %d too large", i)
	}
	return buf.Bytes(), nil
}
