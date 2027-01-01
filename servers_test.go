package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"resin/tavernkeep/internal/gamehost"

	"github.com/gin-gonic/gin"
)

func serverTestRouter(b *serverBrowser) *gin.Engine {
	r := gin.New()
	r.GET("/servers/:v", corsPublic, requireVersionHandler, b.handle)
	return r
}

func TestCommunityServerDefinitions(t *testing.T) {
	// Pylon displays these in this order. Adventure 4 is on the lowest port.
	want := [...]communityServer{
		{"adventure-1", "Adventure", "adventure", 7777},
		{"adventure-2", "Adventure 2", "adventure", 7778},
		{"adventure-3", "Adventure 3", "adventure", 7779},
		{"adventure-4", "Adventure 4", "adventure", 7776},
		{"arenas-1", "Arenas", "arenas", 7780},
		{"arenas-2", "Arenas 2", "arenas", 7781},
		{"duels-1", "Duels", "duels", 7791},
		{"duels-2", "Duels 2", "duels", 7792},
	}
	if communityServers != want {
		t.Fatalf("unexpected community servers: %+v", communityServers)
	}
	logs := newServerLogFixture(t)
	browser := &serverBrowser{expires: time.Now().Add(time.Hour)}
	for _, s := range want {
		logs.put(t, s.Port, testLogRun, 0, s.ID+"\n")
		browser.rows = append(browser.rows, serverRow{communityServer: s})
	}
	r := serverTestRouter(browser)
	for _, s := range want {
		// Uploaded logs are addressed by port, downloads and status by ID.
		logs.read(t, s.ID, "", s.ID+"\n", true)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/servers/v1?id="+s.ID, nil))
		var got communityServer
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got != s {
			t.Errorf("server %s: %d %s", s.ID, w.Code, w.Body)
		}
	}
}

func TestServerModeVerification(t *testing.T) {
	for _, tc := range []struct{ mode, mod string }{
		{"adventure", "PvPAdventure"}, {"arenas", "PvPArenas"}, {"duels", "Duels"},
	} {
		details := &serverDetails{Match: &serverMatch{StageID: "playing"}}
		probe := func() serverRow {
			return checkedServer(communityServer{Mode: tc.mode}, serverRow{}, serverProbeResult{State: "online", Details: details}, time.Now())
		}
		if row := probe(); row.ModeVerified != nil || row.Match != nil {
			t.Errorf("%s verified without a mod list", tc.mode)
		}
		details.Mods = []serverMod{{Name: "Pylon"}}
		if row := probe(); row.ModeVerified == nil || *row.ModeVerified || row.Match != nil {
			t.Errorf("%s exposed a match without %s", tc.mode, tc.mod)
		}
		details.Mods = append(details.Mods, serverMod{Name: tc.mod})
		if row := probe(); row.ModeVerified == nil || !*row.ModeVerified || row.Match != details.Match {
			t.Errorf("%s failed verification with %s", tc.mode, tc.mod)
		}
	}
}

func TestServersEndToEnd(t *testing.T) {
	// A real local game socket supplies Pylon's status frames. The HTTP
	// clients see one snapshot and cannot provide a dial target or Steam ID.
	game, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer game.Close()
	go func() {
		conn, err := game.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(4 * time.Second))
		if _, err := io.ReadFull(conn, make([]byte, 4+len(probeVersion)+len(populationTag))); err != nil {
			return
		}
		data := append(statusCounts(4, 16), statusFrame(0, statusRoster())...)
		data = append(data, statusIdentities(probeAccount, 0, probeAccount+1)...)
		data = append(data, statusWorld("Düels_42")...)
		conn.Write(append(data, probeWorldTime...))
	}()

	const avatar = "https://avatars.steamstatic.com/22_medium.jpg"
	cache := newAvatarCache("test")
	cache.entries[probeAccount] = avatarEntry{avatar, time.Now().Add(time.Hour)}
	b := newServerBrowser("", cache)
	var calls atomic.Int32
	b.probe = func(ctx context.Context, address, version string) serverProbeResult {
		calls.Add(1)
		if version != probeVersion {
			t.Errorf("unexpected network version %q", version)
		}
		switch address {
		case "127.0.0.1:7791":
			return probeServer(ctx, game.Addr().String(), version)
		case "127.0.0.1:7777":
			n, capacity := 0, 16
			return serverProbeResult{State: "online", Players: &n, Capacity: &capacity, Details: &serverDetails{WorldName: "Adventure_24"}}
		case "127.0.0.1:7780":
			return serverProbeResult{State: "full"}
		case "127.0.0.1:7778", "127.0.0.1:7779", "127.0.0.1:7776", "127.0.0.1:7781", "127.0.0.1:7792":
			return serverProbeResult{State: "timeout"}
		default:
			t.Errorf("unexpected address %q", address)
			return serverProbeResult{State: "unavailable"}
		}
	}
	api := httptest.NewServer(serverTestRouter(b))
	defer api.Close()
	get := func(path string, data any) {
		t.Helper()
		res, err := api.Client().Get(api.URL + "/servers/v1" + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != 200 || res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("Access-Control-Allow-Origin") != "https://emyhrberg.github.io" {
			t.Fatalf("unexpected HTTP response: %s %v", res.Status, res.Header)
		}
		if err := json.NewDecoder(res.Body).Decode(data); err != nil {
			t.Fatal(err)
		}
	}

	var list serverList
	get("", &list)
	if len(list.Servers) != 8 || list.OnlineServers != 3 || list.OnlinePlayers != 4 || list.CountedServers != 2 {
		t.Fatalf("wrong server totals: %+v", list)
	}
	empty, full, duels := list.Servers[0], list.Servers[4], list.Servers[6]
	if empty.WorldName != "Adventure_24" || duels.WorldName != "Düels_42" || full.WorldName != "" {
		t.Fatal("only the reporting servers should have a world name")
	}
	if duels.WorldGeneratedAt != 1700000000123 || empty.WorldGeneratedAt != 0 || full.WorldGeneratedAt != 0 {
		t.Fatal("only Duels supplied a generation time")
	}
	if empty.Players == nil || *empty.Players != 0 || empty.Match != nil || empty.ModeVerified != nil || full.Players != nil || full.State != "full" {
		t.Fatalf("unexpected empty/full rows: %+v %+v", empty, full)
	}
	if duels.ID != "duels-1" || duels.Host != publicGameHost || duels.Port != 7791 || duels.Match == nil || duels.Match.StageID != "playing" || duels.Match.Clock != "elapsed" || duels.Match.Seconds != 713 || duels.ModeVerified == nil || !*duels.ModeVerified {
		t.Fatalf("unexpected duels row: %+v", duels)
	}
	if len(duels.Match.Players) > 0 || len(duels.RequiredMods) > 0 || len(cache.pending) > 0 {
		t.Fatal("list must not project rosters, enqueue avatars or include mods")
	}

	var row serverRow
	get("?id=duels-1", &row)
	if row.WorldName != duels.WorldName || row.WorldGeneratedAt != duels.WorldGeneratedAt {
		t.Fatalf("world changed between list and detail: %q", row.WorldName)
	}
	if row.CheckedAt != duels.CheckedAt || len(row.RequiredMods) != 2 || row.RequiredMods[0].Hash != "aaaaaaaaaaaa" || row.Match == nil || len(row.Match.Players) != 3 {
		t.Fatalf("unexpected detail: %+v", row)
	}
	players := row.Match.Players
	if players[0].AvatarURL != avatar || players[0].SteamID != probeAccount || players[1].SteamID != 0 || players[2].Assists != 2 || players[2].SteamID != probeAccount+1 {
		t.Fatalf("roster identities: %+v", players)
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if _, ok := cache.pending[probeAccount+1]; !ok || len(cache.pending) != 1 {
		t.Fatalf("unexpected avatar lookups: %v", cache.pending)
	}
	if calls.Load() != 8 {
		t.Fatalf("got %d upstream calls for list + detail", calls.Load())
	}
}

func TestServerQueryIsClosed(t *testing.T) {
	b := newServerBrowser("", nil)
	var calls atomic.Int32
	b.probe = func(context.Context, string, string) serverProbeResult { calls.Add(1); return serverProbeResult{} }
	router := serverTestRouter(b)
	for path, status := range map[string]int{
		"/servers/v2": 400, "/servers/v1bogus": 400, "/servers/v1?id=": 400,
		"/servers/v1?id=duels-1&id=arenas-2": 400, "/servers/v1?port=7777": 400,
		"/servers/v1?id=duels-1&host=example.com": 400, "/servers/v1?id=adventure-1&steamId=777": 400,
		"/servers/v1?id=elsewhere": 404, "/servers/v1?id=duels-1&bad=%xx": 400,
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != status {
			t.Errorf("%s returned %d, want %d", path, w.Code, status)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("invalid queries triggered probes")
	}
}

func TestServerCacheSharesRefreshAndBacksOff(t *testing.T) {
	b := newServerBrowser("custom", nil)
	var calls, active atomic.Int32
	wait := make(chan struct{})
	b.probe = func(ctx context.Context, addr, version string) serverProbeResult {
		defer active.Add(-1)
		if active.Add(1) > 4 {
			t.Error("exceeded parallel probe limit")
		}
		calls.Add(1)
		if version != "custom" {
			t.Errorf("unconfigured version %q", version)
		}
		select {
		case <-wait:
		case <-ctx.Done():
			t.Error("shared probe canceled")
		}
		if strings.HasSuffix(addr, ":7778") {
			return serverProbeResult{State: "refused"}
		}
		return serverProbeResult{State: "online"}
	}

	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			if len(b.snapshot(t.Context())) != 8 {
				t.Error("missing shared snapshot")
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if b.snapshot(ctx) != nil {
		t.Error("canceled caller received incomplete results")
	}
	close(wait)
	wg.Wait()
	if calls.Load() != 8 {
		t.Fatalf("unexpected calls %d", calls.Load())
	}

	before := b.snapshot(t.Context())
	b.expires = time.Time{}
	after := b.snapshot(t.Context())
	if calls.Load() != 15 || before[1].CheckedAt != after[1].CheckedAt {
		t.Fatal("failed instance was probed again before retry")
	}
}

func TestFailuresNeverRepeatMatchDetails(t *testing.T) {
	server := communityServers[6]
	now := time.Now()
	n, cap := 5, 16
	sample := serverProbeResult{State: "online", Players: &n, Capacity: &cap, Details: &serverDetails{Mods: []serverMod{{Name: "Duels"}}, Match: &serverMatch{StageID: "playing"}}}
	sample.Details.WorldName = "Düels_42"
	sample.Details.WorldGeneratedAt = now.Add(-time.Hour).UnixMilli()
	row := checkedServer(server, serverRow{}, sample, now)
	for _, state := range []string{"refused", "timeout", "incompatible", "unavailable", "full", "protected", "rejected"} {
		t.Run(state, func(t *testing.T) {
			result := serverProbeResult{State: state}
			failed := checkedServer(server, row, result, now.Add(serverTTL))
			if failed.WorldName != "" || failed.WorldGeneratedAt != 0 {
				t.Fatal("unavailable server repeated stale world data")
			}
			stale := state != "full" && state != "protected" && state != "rejected"
			if failed.Match != nil || failed.RequiredMods != nil || failed.ModeVerified != nil || failed.Stale != stale || (failed.Players != nil) != stale || *failed.LastSuccessAt != now {
				t.Fatalf("bad failure handling: %+v", failed)
			}
			expired := checkedServer(server, failed, result, now.Add(lastCountTTL))
			if expired.Players != nil || expired.Capacity != nil || expired.Stale {
				t.Fatalf("expired population retained: %+v", expired)
			}
			recovered := checkedServer(server, expired, sample, now.Add(3*time.Minute))
			if recovered.Stale || recovered.retryDelay != 0 || recovered.Match == nil {
				t.Fatalf("failed recovery: %+v", recovered)
			}
		})
	}
	wrong := checkedServer(communityServers[0], serverRow{}, sample, now)
	if wrong.ModeVerified == nil || *wrong.ModeVerified || wrong.Match != nil || *wrong.Players != 5 {
		t.Fatalf("mismatched mode details: %+v", wrong)
	}
}

func TestReadinessRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newServerBrowser("", nil)
		var slot, others atomic.Int32
		var online atomic.Bool
		b.probe = func(_ context.Context, address, _ string) serverProbeResult {
			if address == "127.0.0.1:7777" {
				slot.Add(1)
				if !online.Load() {
					return serverProbeResult{State: "refused"}
				}
			} else {
				others.Add(1)
			}
			return serverProbeResult{State: "online", Details: &serverDetails{
				Mods:  []serverMod{{Name: "PvPAdventure", Hash: strings.Repeat("a", 40)}},
				Match: &serverMatch{StageID: "playing"},
			}}
		}
		var stamp atomic.Int64
		go b.monitor(t.Context())
		go b.watchReadiness(t.Context(), func(context.Context) (gamehost.Readiness, error) {
			return gamehost.Readiness{Sockets: map[string]int64{"adventure-1": stamp.Load(), "unknown": 42}}, nil
		})
		synctest.Wait()
		if row := b.snapshot(t.Context())[0]; row.retryDelay == 0 {
			t.Fatal("expected offline backoff")
		}
		tick := func() serverRow {
			time.Sleep(time.Second)
			synctest.Wait()
			return b.snapshot(t.Context())[0]
		}
		online.Store(true)
		stamp.Store(1)
		if row := tick(); row.State != "online" || row.RequiredMods[0].HashDiffers {
			t.Fatalf("missed start or compared full hash to display hash: %+v", row)
		}
		tick()
		stamp.Store(0) // Socket closes before the game finishes saving.
		if row := tick(); row.State != "online" {
			t.Fatal("socket alone marked a reachable game offline")
		}
		online.Store(false)
		if row := tick(); row.State != "refused" {
			t.Fatal("missed stop")
		}
		if slot.Load() != 4 || others.Load() != int32(len(communityServers)-1) || len(b.history) != 1 {
			t.Fatalf("probes %d + %d, samples %d", slot.Load(), others.Load(), len(b.history))
		}
		online.Store(true)
		stamp.Store(2)
		tick()
		time.Sleep(spectatorDelay + serverTTL)
		synctest.Wait()
		old := b.snapshot(t.Context())
		if b.spectatorRows(old, time.Now())[0].Match == nil {
			t.Fatal("delayed scoreboard never filled")
		}
		stamp.Store(3) // A restart between ticks.
		tick()
		rows := b.spectatorRows(b.snapshot(t.Context()), time.Now())
		if !rows[0].MatchPending || rows[0].Match != nil || rows[1].Match == nil {
			t.Fatal("restart mixed matches or evicted an unrelated scoreboard")
		}
	})
}

func TestReadinessDuringProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newServerBrowser("", nil)
		var calls atomic.Int32
		block := make(chan struct{})
		b.probe = func(_ context.Context, address, _ string) serverProbeResult {
			if address == "127.0.0.1:7777" {
				if calls.Add(1) > 1 {
					return serverProbeResult{State: "online"}
				}
				<-block
			}
			return serverProbeResult{State: "refused"}
		}
		go b.snapshot(t.Context())
		synctest.Wait()
		go b.refreshSlots(t.Context(), map[int]int64{0: 42})
		synctest.Wait()
		close(block)
		synctest.Wait()
		if row := b.snapshot(t.Context())[0]; row.State != "online" || row.session != 42 || calls.Load() != 2 {
			t.Fatalf("lost change during refresh: %+v, calls %d", row, calls.Load())
		}
	})
}

func TestReadinessTransitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := newServerBrowser("", nil)
		var online atomic.Bool
		b.probe = func(_ context.Context, address, _ string) serverProbeResult {
			if address == "127.0.0.1:7777" && online.Load() {
				return serverProbeResult{State: "online", Details: &serverDetails{
					Mods:  []serverMod{{Name: "PvPAdventure"}},
					Match: &serverMatch{StageID: "playing"},
				}}
			}
			return serverProbeResult{State: "refused"}
		}
		r := gin.New()
		r.GET("/servers/v1", b.delayed)
		r.GET("/admin/servers/v1", b.handle)
		get := func(admin, detail bool) serverRow {
			t.Helper()
			url := "/servers/v1"
			if admin {
				url = "/admin" + url
			}
			if detail {
				url += "?id=adventure-1"
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
			var row serverRow
			if detail {
				if err := json.Unmarshal(w.Body.Bytes(), &row); err != nil {
					t.Fatal(err)
				}
			} else {
				var list serverList
				if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Servers) != len(communityServers) || list.Servers[1].Transition != "" {
					t.Fatalf("invalid list or leaked hint: %s", w.Body)
				}
				row = list.Servers[0]
			}
			if !admin && (row.Match != nil || row.MatchDelay != 90) {
				t.Fatal("exposed undelayed scoreboard")
			}
			return row
		}
		type signal struct {
			stamp int64
			hint  string
		}
		var current atomic.Pointer[signal]
		set := func(stamp int64, hint string) { current.Store(&signal{stamp, hint}) }
		set(0, "starting")
		go b.watchReadiness(t.Context(), func(context.Context) (gamehost.Readiness, error) {
			s := current.Load()
			if s.hint == "error" {
				return gamehost.Readiness{}, gamehost.ErrUnavailable
			}
			return gamehost.Readiness{Sockets: map[string]int64{"adventure-1": s.stamp},
				Transitions: map[string]string{"adventure-1": s.hint, "adventure-2": "sensitive operation detail"}}, nil
		})
		synctest.Wait()
		check := func(want, state string) {
			t.Helper()
			time.Sleep(time.Second)
			synctest.Wait()
			for _, admin := range []bool{false, true} {
				for _, detail := range []bool{false, true} {
					row := get(admin, detail)
					if row.Transition != want || row.State != state || row.CheckedAt.Location() != time.UTC {
						t.Fatalf("wanted %q, %q, UTC timestamp, got %+v", want, state, row)
					}
				}
			}
			if b.snapshot(t.Context())[0].Transition != "" || b.history[0].rows[0].Transition != "" {
				t.Fatal("transition modified cached probes or spectator history")
			}
		}
		check("starting", "refused")
		set(0, "busy")
		check("starting", "refused")
		online.Store(true)
		set(1, "")
		check("", "online")
		set(1, "restarting")
		check("restarting", "online")
		set(0, "stopping")
		for range 5 {
			check("stopping", "online")
		}
		online.Store(false)
		set(0, "")
		check("", "refused") // Socket retries expired before the save finished.
		set(0, "starting")
		check("starting", "refused")
		set(0, "error")
		time.Sleep(5 * time.Second)
		check("", "refused")
	})
}

func TestModComparisonUsesFullHashAndExactVersion(t *testing.T) {
	rows := make([]serverRow, 4)
	for i, version := range []string{"1.0", "1.0", "1.1", "1.0"} {
		rows[i].RequiredMods = []serverMod{{Name: "Pylon", Version: version, Hash: fmt.Sprintf("%040x", i)}}
	}
	compareMods(rows)
	for i, row := range rows {
		if mod := row.RequiredMods[0]; mod.HashDiffers != (i != 2) || mod.Hash != "000000000000" {
			t.Errorf("mod %d: %+v", i, mod)
		}
	}
}
