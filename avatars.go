package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const steamSummariesURL = "https://api.steampowered.com/ISteamUser/GetPlayerSummaries/v2/"

type avatarEntry struct {
	url     string
	expires time.Time
}

// One background worker per server. A reader never waits for Steam, and
// duplicate requests for an ID share one pending or in-flight lookup.
type avatarCache struct {
	key     string
	client  *http.Client
	wake    chan struct{}
	mu      sync.Mutex
	entries map[uint64]avatarEntry
	pending map[uint64]struct{}
	// Evict old profiles in insertion order rather than keeping all-time history.
	order [4096]uint64
	next  int
}

func newAvatarCache(key string) *avatarCache {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil
	}
	return &avatarCache{
		key: key,
		client: &http.Client{
			Timeout:       8 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		wake:    make(chan struct{}, 1),
		entries: make(map[uint64]avatarEntry),
		pending: make(map[uint64]struct{}),
	}
}

func (a *avatarCache) signal() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// Only call with IDs from public database rows, a just-committed match,
// or verified roster identities from the fixed community server registry.
// If the queue is full a subsequent visit can retry without slowing this one.
func (a *avatarCache) lookup(id uint64) string {
	if a == nil || id == 0 {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	entry := a.entries[id]
	if !time.Now().Before(entry.expires) && len(a.pending) < 512 {
		if _, exists := a.pending[id]; !exists {
			a.pending[id] = struct{}{}
			a.signal()
		}
	}
	return entry.url
}

func (a *avatarCache) run(ctx context.Context, db *sql.DB) {
	if err := a.prewarm(ctx, db); err != nil && ctx.Err() == nil {
		log.Printf("Steam avatar warmup failed: %v", err)
	}
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-a.wake:
		}
		if err := a.refresh(ctx, time.Now()); err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("Steam avatar refresh failed: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Minute):
				a.signal()
			}
		}
	}
}

// Bound startup work even when the server has years of match history.
// Older participants are queued on demand through normal public reads.
func (a *avatarCache) prewarm(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT id FROM match_player WHERE match_id IN (
		SELECT id FROM match ORDER BY id DESC LIMIT 100
	) GROUP BY id ORDER BY MAX(match_id) DESC LIMIT 200`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		a.lookup(id)
	}
	return rows.Err()
}

func (a *avatarCache) refresh(ctx context.Context, now time.Time) error {
	a.mu.Lock()
	ids := make([]uint64, 0, len(a.pending))
	for id := range a.pending {
		ids = append(ids, id)
	}
	a.mu.Unlock()

	// Do not hold the database connection or cache lock during Steam calls.
	for batch := range slices.Chunk(ids, 100) {
		avatars, err := a.fetch(ctx, batch)
		if err != nil {
			return err
		}
		a.mu.Lock()
		for _, id := range batch {
			if _, exists := a.entries[id]; !exists {
				delete(a.entries, a.order[a.next])
				a.order[a.next] = id
				a.next = (a.next + 1) % len(a.order)
			}
			ttl := 24 * time.Hour
			if avatars[id] == "" {
				ttl = 30 * time.Minute
			}
			a.entries[id] = avatarEntry{url: avatars[id], expires: now.Add(ttl)}
			delete(a.pending, id)
		}
		a.mu.Unlock()
	}
	return nil
}

func (a *avatarCache) fetch(ctx context.Context, ids []uint64) (map[uint64]string, error) {
	values := make([]string, len(ids))
	for i, id := range ids {
		values[i] = strconv.FormatUint(id, 10)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, steamSummariesURL+"?steamids="+strings.Join(values, ","), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-webapi-key", a.key)
	res, err := a.client.Do(req)
	if err != nil {
		return nil, errors.New("Steam request failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Steam returned HTTP %d", res.StatusCode)
	}
	var body struct {
		Response struct {
			Players []struct {
				ID     uint64 `json:"steamid,string"`
				Avatar string `json:"avatarmedium"`
			} `json:"players"`
		} `json:"response"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&body); err != nil || body.Response.Players == nil {
		return nil, errors.New("invalid Steam player summary")
	}
	result := make(map[uint64]string, len(ids))
	for _, player := range body.Response.Players {
		u, err := url.Parse(player.Avatar)
		if err == nil && u.Scheme == "https" && u.User == nil && (strings.HasSuffix(u.Host, ".steamstatic.com") || u.Host == "steamcdn-a.akamaihd.net" || u.Host == "steamcommunity-a.akamaihd.net") {
			result[player.ID] = player.Avatar
		}
	}
	return result, nil
}
