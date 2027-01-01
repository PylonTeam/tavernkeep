package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

type avatarTransport func(*http.Request) (*http.Response, error)

func (f avatarTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func avatarResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func TestSteamAvatarRefresh(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `INSERT INTO match(id, start, end, game_mode, official_identity_subject, official_identity_fingerprint)
		VALUES (1,1,2,'pvpa','a','b'), (2,3,4,'duels','a','b');
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 101)
		INSERT INTO match_player(match_id,id,name,team,kills,deaths,winner) SELECT 1,i,'Player',1,0,0,0 FROM n;
		INSERT INTO match_player(match_id,id,name,team,kills,deaths,winner) VALUES
		(2,1,'Repeat',1,0,0,0), (999,777,'Orphan',1,0,0,0);`)
	cache := newAvatarCache("fixture-key")
	requests := 0
	seen := map[string]bool{}
	cache.client.Transport = avatarTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("x-webapi-key") != "fixture-key" || strings.Contains(r.URL.String(), "fixture-key") {
			t.Fatal("expected credentials only in the Steam request header")
		}
		if conn.Stats().InUse != 0 {
			t.Fatal("database connection held during Steam call")
		}
		ids := strings.Split(r.URL.Query().Get("steamids"), ",")
		if len(ids) > 100 {
			t.Fatalf("%d IDs in batch", len(ids))
		}
		requests++
		var players []string
		for _, id := range ids {
			if seen[id] || id == "777" {
				t.Fatalf("unexpected or repeated Steam ID %q", id)
			}
			seen[id] = true
			link := "https://avatars.steamstatic.com/" + id + "_medium.jpg"
			switch id {
			case "1":
				continue
			case "2":
				link = "https://unrelated.example/image"
			case "3":
				link = "http://avatars.steamstatic.com/image"
			}
			players = append(players, fmt.Sprintf(`{"steamid":"%s","avatarmedium":%q}`, id, link))
		}
		return avatarResponse(200, `{"response":{"players":[`+strings.Join(players, ",")+`]}}`), nil
	})
	now := time.Now()
	if err := cache.prewarm(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{now, now.Add(15 * time.Minute)} {
		if err := cache.refresh(t.Context(), at); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 101 || requests != 2 {
		t.Fatalf("got %d IDs in %d requests", len(seen), requests)
	}
	for id := 1; id <= 101; id++ {
		want := "https://avatars.steamstatic.com/" + strconv.Itoa(id) + "_medium.jpg"
		if id <= 3 {
			want = ""
		}
		if got := cache.lookup(uint64(id)); got != want {
			t.Errorf("ID %d: got %q, want %q", id, got, want)
		}
	}
	if cache.entries[1].expires.Sub(now) != 30*time.Minute || cache.entries[4].expires.Sub(now) != 24*time.Hour {
		t.Fatal("missing avatars should retry sooner than successful avatars")
	}
	cache.entries[4] = avatarEntry{url: cache.entries[4].url, expires: now.Add(-time.Hour)}
	cache.lookup(4)
	if len(cache.pending) != 1 {
		t.Fatal("only the expired profile should be queued")
	}
	for _, response := range []*http.Response{avatarResponse(429, ""), avatarResponse(200, "{}")} {
		cache.client.Transport = avatarTransport(func(*http.Request) (*http.Response, error) { return response, nil })
		if err := cache.refresh(t.Context(), now.Add(24*time.Hour)); err == nil {
			t.Error("expected refresh failure")
		}
		if cache.lookup(4) == "" {
			t.Error("Steam failure discarded cached avatar")
		}
	}
}

func TestSteamAvatarWorker(t *testing.T) {
	if cache := newAvatarCache("  "); cache != nil || cache.lookup(1) != "" {
		t.Fatal("empty key must leave avatars disabled")
	}
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `INSERT INTO match(id, start, end, game_mode, official_identity_subject, official_identity_fingerprint)
		VALUES (1,1,2,'pvpa','a','b');
		INSERT INTO match_player(match_id,id,name,team,kills,deaths,winner) VALUES (1,1,'Player',1,0,0,0);`)
	cache := newAvatarCache("test")
	started := make(chan struct{})
	unblock := make(chan struct{})
	cache.client.Transport = avatarTransport(func(r *http.Request) (*http.Response, error) {
		close(started)
		select {
		case <-unblock:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		return avatarResponse(200, `{"response":{"players":[{"steamid":"1","avatarmedium":"https://avatars.steamstatic.com/new.jpg"}]}}`), nil
	})
	cache.entries[1] = avatarEntry{url: "old", expires: time.Now().Add(-1 * time.Second)}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	stopped := make(chan struct{})
	go func() { defer close(stopped); cache.run(ctx, conn) }()
	defer func() { cancel(); <-stopped }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("background warmup did not start")
	}
	for range 10 {
		if cache.lookup(1) != "old" {
			t.Fatal("no stale avatar during refresh")
		}
	}
	if len(cache.wake) != 0 {
		t.Fatal("pending refresh should be coalesced")
	}
	close(unblock)
	for cache.lookup(1) != "https://avatars.steamstatic.com/new.jpg" {
		select {
		case <-ctx.Done():
			t.Fatal("avatar never refreshed")
		case <-time.After(time.Millisecond):
		}
	}
}

func TestSteamAvatarWorkIsBounded(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `INSERT INTO match(id, start, end, game_mode, official_identity_subject, official_identity_fingerprint)
   VALUES (1,1,2,'pvpa','a','b');
   WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 250)
   INSERT INTO match_player(match_id,id,name,team,kills,deaths,winner) SELECT 1,i,'Player',1,0,0,0 FROM n;`)
	cache := newAvatarCache("test")
	if err := cache.prewarm(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	if len(cache.pending) != 200 {
		t.Fatalf("warmup queued %d IDs", len(cache.pending))
	}
	cache.client.Transport = avatarTransport(func(*http.Request) (*http.Response, error) {
		return avatarResponse(200, `{"response":{"players":[]}}`), nil
	})
	for batch := range 10 {
		for id := range 1000 {
			cache.lookup(uint64(1 + batch*1000 + id))
		}
		if len(cache.pending) != 512 || len(cache.wake) != 1 {
			t.Fatal("unbounded work queue")
		}
		if err := cache.refresh(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if len(cache.entries) != len(cache.order) || len(cache.pending) != 0 {
		t.Fatal("cache should evict older IDs and drain all pending lookups")
	}
}
