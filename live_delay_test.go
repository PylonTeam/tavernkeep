package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
)

func TestSpectatorDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now, public := newLiveFeed(), newLiveFeed()
		const id = "adventure-1"
		now[id].delay = &liveDelay{target: public[id]}
		api := liveTest{t, gin.New()}
		api.router.PUT("/live/v1/world", now.putWorld)
		api.router.PUT("/live/v1", now.putState)
		api.router.GET("/live/v1/world", public.getWorld)
		api.router.GET("/live/v1", public.watch)
		events, _ := api.watch()
		api.sendWorld("aabbcc")
		api.expect(204, "PUT", "/live/v1?port=7777", `{"state":{"at":1,"chat":["one"]},"tiles":[]}`)
		time.Sleep(2 * time.Second)
		api.expect(204, "PUT", "/live/v1?port=7777", `{"state":{"at":2,"chat":["two"]},"tiles":[1,30840]}`)
		time.Sleep(2 * time.Second)
		api.sendWorld("ddee")
		api.expect(204, "PUT", "/live/v1?port=7777", `{"state":{"at":3},"tiles":[]}`)
		if string(now[id].tiles) != "ddee" {
			t.Fatal("admin world should already have changed")
		}
		time.Sleep(86*time.Second - time.Millisecond)
		api.expect(404, "GET", "/live/v1/world?id=adventure-1", "")
		if events() != "" {
			t.Fatal("early public event")
		}
		time.Sleep(time.Millisecond)
		first := events()
		if !strings.Contains(first, "one") || strings.Contains(first, "two") || api.world() != "aabbcc" {
			t.Fatalf("incorrect initial delayed state %s", first)
		}
		time.Sleep(2 * time.Second)
		second := events()
		public[id].mu.Lock()
		delayedTiles := string(public[id].tiles)
		public[id].mu.Unlock()
		if !strings.Contains(second, "two") || !strings.Contains(second, "[1,30840]") || delayedTiles != "aaxxcc" {
			t.Fatalf("delayed tiles or chat missing %s", second)
		}
		time.Sleep(2 * time.Second)
		if !strings.Contains(events(), "event: world") || api.world() != "ddee" {
			t.Fatal("world replacement did not respect delay")
		}
	})
}

func TestSpectatorQueueRejectsWholeUpdates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now, public := newLiveFeed(), newLiveFeed()
		s, viewer := now["adventure-1"], public["adventure-1"]
		s.delay = &liveDelay{target: viewer}
		api := liveTest{t, gin.New()}
		api.router.PUT("/live/v1/world", now.putWorld)
		api.router.PUT("/live/v1", now.putState)
		api.router.GET("/live/v1/world", public.getWorld)
		api.sendWorld("aabb")
		const path = "/live/v1?port=7777"
		api.expect(400, "PUT", path, `{"state":0,"tiles":[1,0,2,1]}`)
		for range 511 {
			api.expect(204, "PUT", path, `{"state":1}`)
		}
		api.expect(503, "PUT", path, `{"state":2,"tiles":[0,1]}`)
		api.expect(503, "PUT", "/live/v1/world?port=7777", gzipTiles("ccdd"))
		api.expect(404, "GET", "/live/v1/world?id=adventure-1", "")
		if string(s.state) != "1" || string(s.tiles) != "aabb" {
			t.Fatal("rejected upload changed the live world")
		}
		time.Sleep(spectatorDelay)
		synctest.Wait()
		if string(viewer.state) != "1" || string(viewer.tiles) != "aabb" || s.delay.bytes != 0 {
			t.Fatal("delayed queue lost a change or retained a rejected upload")
		}
		api.sendWorld("eeff")
		time.Sleep(spectatorDelay)
		synctest.Wait()
		if string(viewer.tiles) != "eeff" || viewer.state != nil {
			t.Fatal("a drained queue did not resume with a clean world")
		}
	})
}

func TestSpectatorMatchDelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		browser := newServerBrowser("", nil)
		start := time.Now()
		browser.probe = func(_ context.Context, address, version string) serverProbeResult {
			if address != "127.0.0.1:7777" {
				return serverProbeResult{State: "refused"}
			}
			n, capacity := int(time.Since(start)/time.Second)+1, 255
			return serverProbeResult{State: "online", Players: &n, Capacity: &capacity, Details: &serverDetails{
				WorldName: "Adventure_42", Mods: []serverMod{{Name: "PvPAdventure"}},
				Match: &serverMatch{StageID: "playing", Seconds: n, RedBossDamage: n, Players: []serverPlayer{{Name: "Kite", Kills: n}}},
			}}
		}
		go browser.monitor(t.Context())
		synctest.Wait()
		r := gin.New()
		r.GET("/servers/:v", requireVersionHandler, browser.delayed)
		r.GET("/admin/servers/:v", requireVersionHandler, browser.handle)
		get := func(path string) serverRow {
			t.Helper()
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
			var row serverRow
			if !strings.Contains(path, "?") {
				var list serverList
				if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
					t.Fatal(err)
				}
				return list.Servers[0]
			}
			if err := json.Unmarshal(w.Body.Bytes(), &row); err != nil {
				t.Fatal(err)
			}
			return row
		}
		time.Sleep(89 * time.Second)
		for _, path := range []string{"/servers/v1", "/servers/v1?id=adventure-1"} {
			row := get(path)
			if row.Match != nil || !row.MatchPending || row.WorldName != "Adventure_42" || *row.Players != 76 {
				t.Fatalf("unexpected warmup row %+v", row)
			}
		}
		time.Sleep(2 * time.Second)
		row := get("/servers/v1?id=adventure-1")
		if *row.Players != 91 || row.MatchDelay != 90 || row.MatchPending || row.Match.Seconds != 1 || row.Match.Players[0].Kills != 1 || row.Match.RedBossDamage != 1 || !row.MatchCheckedAt.Equal(start) {
			t.Fatalf("wrong delayed detail %+v", row)
		}
		if list := get("/servers/v1"); list.Match.Seconds != 1 || len(list.Match.Players) > 0 {
			t.Fatal("list leaked roster or clock")
		}
		if admin := get("/admin/servers/v1?id=adventure-1"); admin.Match.Seconds != 91 || admin.MatchDelay != 0 {
			t.Fatal("admin did not receive current match")
		}
	})
}

func TestImmediateStreamsRequireAdmin(t *testing.T) {
	f := newWebAuthFixture(t)
	a := newWebAuth(f.db, f.idsFile)
	registerLive(f.router, a)
	b := newServerBrowser("", nil)
	f.router.GET("/admin/servers/:v", a.requireAdmin, requireVersionHandler, b.handle)
	for _, cookie := range []*http.Cookie{nil, f.signIn(t, webPlayerID)} {
		for _, path := range []string{"/admin/live/v1?id=duels-1", "/admin/live/v1/world?id=duels-1", "/admin/servers/v1", "/admin/servers/v1?id=duels-1"} {
			w := f.request("GET", path, cookie, webOrigin)
			if w.Code != 403 || w.Body.Len() != 0 {
				t.Fatalf("%s: expected denial, got %d", path, w.Code)
			}
		}
	}
}
