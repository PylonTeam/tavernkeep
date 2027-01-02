package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"resin/tavernkeep/internal/gamehost"

	"github.com/gin-gonic/gin"
)

const (
	serverTTL      = 15 * time.Second
	lastCountTTL   = 2 * time.Minute
	publicGameHost = "tpvpa.terraria.sh"
)

type communityServer struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Mode string `json:"mode"`
	Port int    `json:"port"`
}

// Mirrors Pylon/Common/MainMenu/ServerList/CommunityServers.cs. Only these
// local game sockets are queried, regardless of the incoming URL.
var communityServers = [...]communityServer{
	communitySlot("adventure-1", "Adventure", 7777),
	communitySlot("adventure-2", "Adventure 2", 7778),
	communitySlot("adventure-3", "Adventure 3", 7779),
	communitySlot("adventure-4", "Adventure 4", 7776),
	communitySlot("arenas-1", "Arenas", 7780),
	communitySlot("arenas-2", "Arenas 2", 7781),
	communitySlot("duels-1", "Duels", 7791),
	communitySlot("duels-2", "Duels 2", 7792),
}

func communitySlot(id, name string, port int) communityServer {
	return communityServer{ID: id, Name: name, Mode: gamehost.ServerMode(id), Port: port}
}

// Keep browser rows in Pylon's display order. Workers identify the same
// servers by port, while all per-server state is keyed by ID.
var serverIndexByID, serverIDByPort = indexCommunityServers()

func indexCommunityServers() (map[string]int, map[string]string) {
	byID, byPort := make(map[string]int), make(map[string]string)
	for i, s := range communityServers {
		byID[s.ID] = i
		byPort[strconv.Itoa(s.Port)] = s.ID
	}
	return byID, byPort
}

type serverRow struct {
	communityServer
	Host             string       `json:"host"`
	WorldName        string       `json:"worldName,omitempty"`
	WorldGeneratedAt int64        `json:"worldGeneratedAt,omitempty"`
	State            string       `json:"state"`
	Transition       string       `json:"transition,omitempty"`
	Players          *int         `json:"players"`
	Capacity         *int         `json:"capacity"`
	CheckedAt        time.Time    `json:"checkedAt"`
	LastSuccessAt    *time.Time   `json:"lastSuccessAt"`
	ResponseMS       *int         `json:"responseMs"`
	Stale            bool         `json:"stale"`
	ModeVerified     *bool        `json:"modeVerified"`
	Match            *serverMatch `json:"match"`
	MatchDelay       int          `json:"matchDelay,omitempty"`
	MatchCheckedAt   *time.Time   `json:"matchCheckedAt,omitempty"`
	MatchPending     bool         `json:"matchPending,omitempty"`
	RequiredMods     []serverMod  `json:"requiredMods,omitempty"`

	retryDelay time.Duration
	session    int64
}

type serverList struct {
	Servers        []serverRow `json:"servers"`
	OnlinePlayers  int         `json:"onlinePlayers"`
	OnlineServers  int         `json:"onlineServers"`
	CountedServers int         `json:"countedServers"`
}

type serverBrowser struct {
	host       communityHost
	version    string
	avatars    *avatarCache
	probe      func(context.Context, string, string) serverProbeResult
	population *populationHistory

	mu         sync.Mutex
	raw        []serverRow // Full hashes for comparison across partial refreshes.
	rows       []serverRow
	expires    time.Time
	refreshing chan struct{}
	history    []serverSample
	hints      [len(communityServers)]string
	hintsUntil time.Time
}

type serverSample struct {
	at   time.Time
	rows []serverRow
}

func newServerBrowser(version string, avatars *avatarCache) *serverBrowser {
	if version == "" {
		version = "tModLoader v2026.10.3.1!2026.10.3"
	}
	return &serverBrowser{host: communityHost{lookup: localGameAddresses}, version: version, avatars: avatars, probe: probeServer}
}

func (b *serverBrowser) handle(c *gin.Context) {
	b.serve(c, false)
}

func (b *serverBrowser) delayed(c *gin.Context) {
	b.serve(c, true)
}

func (b *serverBrowser) serve(c *gin.Context, delayed bool) {
	c.Header("Cache-Control", "no-store")
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	id := query.Get("id")
	if err != nil || len(query) > 1 || len(query) == 1 && (id == "" || len(query["id"]) != 1) {
		abortStatusError(c, http.StatusBadRequest, ErrMalformedQuery)
		return
	}
	index, known := serverIndexByID[id]
	if id != "" && !known {
		abortStatusError(c, http.StatusNotFound, errors.New("unknown server"))
		return
	}
	rows := b.snapshot(c.Request.Context())
	if rows == nil { // the requesting client disconnected
		return
	}
	if delayed {
		rows = b.spectatorRows(rows, time.Now())
	}
	// Host actions are current even for spectators. Only attach these to the
	// response copy, keeping the probe cache and delayed match history intact.
	b.mu.Lock()
	hints := b.hints
	fresh := time.Now().Before(b.hintsUntil)
	b.mu.Unlock()
	if known {
		row := rows[index]
		if fresh {
			row.Transition = hints[index]
		}
		if row.Match != nil {
			match := *row.Match
			match.Players = slices.Clone(match.Players)
			for i, p := range match.Players {
				match.Players[i].AvatarURL = b.avatars.lookup(p.SteamID)
			}
			row.Match = &match
		}
		c.JSON(http.StatusOK, row)
		return
	}
	list := serverList{Servers: slices.Clone(rows)}
	for i, row := range list.Servers {
		if fresh {
			list.Servers[i].Transition = hints[i]
		}
		if row.State == "online" || row.State == "full" {
			list.OnlineServers++
		}
		if row.Players != nil && !row.Stale {
			list.OnlinePlayers += *row.Players
			list.CountedServers++
		}
		list.Servers[i].RequiredMods = nil
		if row.Match != nil {
			match := *row.Match
			match.Players = nil
			list.Servers[i].Match = &match
		}
	}
	c.JSON(http.StatusOK, list)
}

// Keep the delay populated even if nobody has the website open. Use the
// same shared probe and retry intervals as the HTTP handlers.
func (b *serverBrowser) monitor(ctx context.Context) {
	for ctx.Err() == nil {
		if rows := b.snapshot(ctx); b.population != nil && rows != nil {
			b.population.record(ctx, rows, time.Now())
		}
		b.mu.Lock()
		wait := time.Until(b.expires)
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Both the CLI and the website start games through the same controller.
// Check cheap socket metadata there, without running systemctl or reading
// game files as the API user. Keep normal polling if the host is down.
func (b *serverBrowser) watchReadiness(ctx context.Context, read func(context.Context) (gamehost.Readiness, error)) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var seen [len(communityServers)]int64
	var remaining [len(communityServers)]int
	var last [len(communityServers)]string
	var lastSeen [len(communityServers)]time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		ready, err := read(ctx)
		if err != nil {
			continue
		}
		var hints [len(communityServers)]string
		for id, hint := range ready.Transitions {
			if i, ok := serverIndexByID[id]; ok {
				switch hint {
				case "starting", "stopping", "restarting":
					hints[i] = hint
					lastSeen[i] = time.Now()
				case "busy":
					// A status request briefly holds this instance's lock.
					if time.Since(lastSeen[i]) < 5*time.Second {
						hints[i] = last[i]
					}
				}
			}
		}
		var changed map[int]int64
		for id, stamp := range ready.Sockets {
			i, ok := serverIndexByID[id]
			if !ok {
				continue
			}
			// A save can outlast the first retries. Recheck when the controller
			// finishes even if the socket was already closed.
			if stamp != seen[i] || (last[i] != "" && hints[i] == "") {
				seen[i], remaining[i] = stamp, 4
			}
			if remaining[i] > 0 {
				if changed == nil {
					changed = make(map[int]int64)
				}
				changed[i] = stamp
				remaining[i]--
			}
		}
		if len(changed) > 0 {
			rows := b.refreshSlots(ctx, changed)
			if rows == nil {
				return
			}
			// The listening port can briefly outlive the socket during save.
			// Bound retries even if a crashed wrapper left a stale socket.
			for i, stamp := range changed {
				if online := rows[i].State == "online" || rows[i].State == "full"; online == (stamp != 0) {
					remaining[i] = 0
				}
			}
		}
		last = hints
		// Let old hints expire if the controller stops answering. Publish
		// completed transitions only after the final probe has finished.
		b.mu.Lock()
		b.hints, b.hintsUntil = hints, time.Now().Add(5*time.Second)
		b.mu.Unlock()
	}
}

// Keep availability, address, world, mods and population current. Never
// fall back to a live scoreboard when there is no delayed sample yet.
func (b *serverBrowser) spectatorRows(current []serverRow, now time.Time) []serverRow {
	b.mu.Lock()
	defer b.mu.Unlock()
	var past []serverRow
	for _, sample := range b.history {
		age := now.Sub(sample.at)
		if age >= spectatorDelay && age < spectatorDelay+2*serverTTL {
			past = sample.rows
		}
	}
	rows := slices.Clone(current)
	for i := range rows {
		row := &rows[i]
		row.Match, row.MatchDelay = nil, int(spectatorDelay.Seconds())
		if (row.State != "online" && row.State != "full") || (row.ModeVerified != nil && !*row.ModeVerified) {
			continue
		}
		if past == nil || past[i].session != row.session || (past[i].State != "online" && past[i].State != "full") {
			row.MatchPending = true
			continue
		}
		row.Match = past[i].Match
		row.MatchCheckedAt = &past[i].CheckedAt
	}
	return rows
}

// A refresh belongs to all readers. A canceled HTTP request can stop waiting
// without interrupting other readers or starting another set of probes.
func (b *serverBrowser) snapshot(ctx context.Context) []serverRow {
	return b.refreshSlots(ctx, nil)
}

// A changed slot may be in the middle of a minute of offline backoff.
// Wait for any older probe to publish, then check the change once ourselves.
func (b *serverBrowser) refreshSlots(ctx context.Context, changed map[int]int64) []serverRow {
	for ctx.Err() == nil {
		b.mu.Lock()
		full := !time.Now().Before(b.expires)
		if !full && len(changed) == 0 {
			defer b.mu.Unlock()
			return b.rows
		}
		if b.refreshing == nil {
			b.refreshing = make(chan struct{})
			go b.refresh(b.raw, full, changed)
			changed = nil
		}
		done := b.refreshing
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil
		case <-done:
		}
	}
	return nil
}

func (b *serverBrowser) refresh(previous []serverRow, full bool, changed map[int]int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	rows := make([]serverRow, len(communityServers))
	slots := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, server := range communityServers {
		var old serverRow
		if previous != nil {
			old = previous[i]
		}
		if old.Stale && time.Since(*old.LastSuccessAt) >= lastCountTTL {
			old.Players, old.Capacity, old.Stale = nil, nil, false
		}
		session, force := changed[i]
		if !force && (!full || time.Since(old.CheckedAt) < old.retryDelay) {
			rows[i] = old
			continue
		}
		if force {
			old.session = session
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			result := b.probe(ctx, "127.0.0.1:"+strconv.Itoa(server.Port), b.version)
			rows[i] = checkedServer(server, old, result, time.Now().UTC())
		})
	}
	wg.Wait()
	raw := slices.Clone(rows)
	for i := range rows {
		rows[i].RequiredMods = slices.Clone(rows[i].RequiredMods)
	}
	compareMods(rows)

	b.mu.Lock()
	defer b.mu.Unlock()
	b.raw, b.rows = raw, rows
	// Keep the regular sampling cadence. Rapid restarts must not evict
	// the delayed scoreboards of other games or postpone their probes.
	if full {
		b.history = append(b.history, serverSample{time.Now(), rows})
		// Nine probes cover the 90-second delay plus refresh jitter.
		if len(b.history) > 9 {
			b.history = slices.Delete(b.history, 0, len(b.history)-9)
		}
		b.expires = time.Now().Add(serverTTL)
	}
	close(b.refreshing)
	b.refreshing = nil
}

func checkedServer(server communityServer, old serverRow, result serverProbeResult, now time.Time) serverRow {
	row := serverRow{communityServer: server, Host: publicGameHost, State: result.State, CheckedAt: now,
		ResponseMS: result.ResponseMS, LastSuccessAt: old.LastSuccessAt, session: old.session}
	switch result.State {
	case "online":
		row.Players, row.Capacity, row.LastSuccessAt = result.Players, result.Capacity, &now
		if details := result.Details; details != nil {
			row.WorldName = details.WorldName
			row.WorldGeneratedAt = details.WorldGeneratedAt
			if len(details.Mods) == 0 {
				return row
			}
			row.RequiredMods = slices.Clone(details.Mods)
			mode, known := gamehost.LookupMode(server.Mode)
			verified := known && slices.ContainsFunc(details.Mods, func(m serverMod) bool { return m.Name == mode.RequiredMod })
			row.ModeVerified = &verified
			if verified {
				row.Match = details.Match
			}
		}
	case "full", "protected", "rejected":
		// An admission response replaces any previous count, even when full.
	default:
		row.retryDelay = min(time.Minute, max(2*serverTTL, 2*old.retryDelay))
		if old.Players != nil && old.LastSuccessAt != nil && now.Sub(*old.LastSuccessAt) < lastCountTTL {
			row.Players, row.Capacity, row.Stale = old.Players, old.Capacity, true
		}
	}
	return row
}

// Compare the full tModLoader hashes before exposing short display values.
// Different packs can legitimately contain different builds of one version.
func compareMods(rows []serverRow) {
	type modVersion struct{ name, version string }
	hashes := make(map[modVersion]string)
	for _, row := range rows {
		for _, m := range row.RequiredMods {
			k := modVersion{m.Name, m.Version}
			if previous, found := hashes[k]; found && previous != m.Hash {
				hashes[k] = ""
			} else {
				hashes[k] = m.Hash
			}
		}
	}
	for i := range rows {
		for j := range rows[i].RequiredMods {
			m := &rows[i].RequiredMods[j]
			m.HashDiffers = hashes[modVersion{m.Name, m.Version}] == ""
			m.Hash = m.Hash[:min(len(m.Hash), 12)]
		}
	}
}
