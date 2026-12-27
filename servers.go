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

	"github.com/gin-gonic/gin"
)

const (
	serverTTL      = 15 * time.Second
	lastCountTTL   = 2 * time.Minute
	publicGameHost = "94.130.143.111"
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
	{"adventure-1", "Adventure", "adventure", 7777},
	{"adventure-2", "Adventure 2", "adventure", 7778},
	{"adventure-3", "Adventure 3", "adventure", 7779},
	{"adventure-4", "Adventure 4", "adventure", 7776},
	{"arenas-1", "Arenas", "arenas", 7780},
	{"arenas-2", "Arenas 2", "arenas", 7781},
	{"duels-1", "Duels", "duels", 7791},
	{"duels-2", "Duels 2", "duels", 7792},
}

type serverRow struct {
	communityServer
	Host          string       `json:"host"`
	State         string       `json:"state"`
	Players       *int         `json:"players"`
	Capacity      *int         `json:"capacity"`
	CheckedAt     time.Time    `json:"checkedAt"`
	LastSuccessAt *time.Time   `json:"lastSuccessAt"`
	ResponseMS    *int         `json:"responseMs"`
	Stale         bool         `json:"stale"`
	ModeVerified  *bool        `json:"modeVerified"`
	Match         *serverMatch `json:"match"`
	RequiredMods  []serverMod  `json:"requiredMods,omitempty"`

	retryDelay time.Duration
}

type serverList struct {
	Servers        []serverRow `json:"servers"`
	OnlinePlayers  int         `json:"onlinePlayers"`
	OnlineServers  int         `json:"onlineServers"`
	CountedServers int         `json:"countedServers"`
}

type serverBrowser struct {
	version string
	avatars *avatarCache
	probe   func(context.Context, string, string) serverProbeResult

	mu         sync.Mutex
	rows       []serverRow
	expires    time.Time
	refreshing chan struct{}
}

func newServerBrowser(version string, avatars *avatarCache) *serverBrowser {
	if version == "" {
		version = "tModLoader v2026.10.3.1!2026.10.3"
	}
	return &serverBrowser{version: version, avatars: avatars, probe: probeServer}
}

func (b *serverBrowser) handle(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if c.GetUint32("version") != 1 || c.Param("v") != "v1" {
		abortStatusError(c, http.StatusBadRequest, ErrVersion)
		return
	}
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	id := query.Get("id")
	if err != nil || len(query) > 1 || len(query) == 1 && (id == "" || len(query["id"]) != 1) {
		abortStatusError(c, http.StatusBadRequest, ErrMalformedQuery)
		return
	}
	index := slices.IndexFunc(communityServers[:], func(s communityServer) bool { return s.ID == id })
	if id != "" && index < 0 {
		abortStatusError(c, http.StatusNotFound, errors.New("unknown server"))
		return
	}
	rows := b.snapshot(c.Request.Context())
	if rows == nil { // the requesting client disconnected
		return
	}
	if index >= 0 {
		row := rows[index]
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

// A refresh belongs to all readers. A canceled HTTP request can stop waiting
// without interrupting other readers or starting another set of probes.
func (b *serverBrowser) snapshot(ctx context.Context) []serverRow {
	b.mu.Lock()
	if time.Now().Before(b.expires) {
		defer b.mu.Unlock()
		return b.rows
	}
	if b.refreshing == nil {
		b.refreshing = make(chan struct{})
		go b.refresh(b.rows)
	}
	done := b.refreshing
	b.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil
	case <-done:
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.rows
	}
}

func (b *serverBrowser) refresh(previous []serverRow) {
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
		if old.retryDelay > 0 && time.Since(old.CheckedAt) < old.retryDelay {
			rows[i] = old
			continue
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			result := b.probe(ctx, "127.0.0.1:"+strconv.Itoa(server.Port), b.version)
			rows[i] = checkedServer(server, old, result, time.Now().UTC())
		})
	}
	wg.Wait()
	compareMods(rows)

	b.mu.Lock()
	defer b.mu.Unlock()
	b.rows = rows
	b.expires = time.Now().Add(serverTTL)
	close(b.refreshing)
	b.refreshing = nil
}

func checkedServer(server communityServer, old serverRow, result serverProbeResult, now time.Time) serverRow {
	row := serverRow{communityServer: server, Host: publicGameHost, State: result.State, CheckedAt: now,
		ResponseMS: result.ResponseMS, LastSuccessAt: old.LastSuccessAt}
	switch result.State {
	case "online":
		row.Players, row.Capacity, row.LastSuccessAt = result.Players, result.Capacity, &now
		if details := result.Details; details != nil {
			row.RequiredMods = slices.Clone(details.Mods)
			expected := map[string]string{"adventure": "PvPAdventure", "arenas": "PvPArenas", "duels": "Duels"}[server.Mode]
			verified := slices.ContainsFunc(details.Mods, func(m serverMod) bool { return m.Name == expected })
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
