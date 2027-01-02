package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
)

func TestCommandConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name             string
		dispatch, cancel bool
		status           int
		result           string
	}{
		{"cancel before dispatch", false, true, 499, "failed"},
		{"timeout before dispatch", false, false, 503, "failed"},
		{"cancel after dispatch", true, true, 499, "unconfirmed"},
		{"timeout after dispatch", true, false, 504, "unconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequestWithContext(ctx, "POST", "/admin/command", nil)
				ch := serverCommands{inbox: make(chan *serverCommand), pending: make(map[string]chan commandReply)}
				if tc.dispatch {
					go func() {
						<-ch.inbox
						if tc.cancel {
							cancel()
						}
					}()
				} else if tc.cancel {
					// The sender could hand off immediately, even though
					// the browser has already gone away.
					ch.inbox = make(chan *serverCommand, 1)
					cancel()
				}
				got := ch.submit(c, &serverCommand{ID: "one"})
				if got != tc.result || c.Writer.Status() != tc.status || len(ch.pending) != 0 || len(ch.inbox) != 0 {
					t.Fatalf("got %s, HTTP %d, pending %d", got, c.Writer.Status(), len(ch.pending))
				}
			})
		})
	}
}

func TestServerCommandBridge(t *testing.T) {
	f := newServerLogFixture(t)
	const testHostV4, testHostV6 = "192.0.2.2", "2001:db8::2"
	host := &communityHost{lookup: func(context.Context) []netip.Addr {
		return []netip.Addr{netip.MustParseAddr(testHostV4), netip.MustParseAddr(testHostV6)}
	}}
	registerServerCommands(f.router, f.adminRoutes, f.auth, host)
	player := f.signIn(t, webPlayerID)

	send := func(id, action, payload, origin string, cookie *http.Cookie) *httptest.ResponseRecorder {
		params := url.Values{"id": {id}, "action": {action}, "payload": {payload}}
		req := httptest.NewRequest("POST", apiOrigin+"/admin/command", strings.NewReader(params.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
		return f.send(req, cookie, origin)
	}
	worker := func(path, port, key, ip, data string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", apiOrigin+"/official/command"+path+"?port="+port, strings.NewReader(data))
		req.RemoteAddr = net.JoinHostPort(ip, "8123")
		req.Header.Set("Authorization", "Bearer "+key)
		return f.send(req, nil, "")
	}
	check := func(w *httptest.ResponseRecorder, code int) {
		t.Helper()
		if w.Code != code || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("got %d %q expected uncached HTTP %d", w.Code, w.Body.String(), code)
		}
	}

	for _, c := range []*http.Cookie{nil, player} {
		check(send("adventure-1", "inventory.read", "{}", webOrigin, c), 403)
	}
	for _, origin := range []string{"", "https://example.net"} {
		check(send("adventure-1", "message.send", "{}", origin, f.admin), 403)
	}
	check(send("adventure-1", "console", "{}", webOrigin, f.admin), 400)
	const adminPlayer = `{"steamId":"76561198000000001","connection":"0123456789ABCDEF0123456789ABCDEF"}`
	for _, action := range []string{"player.admin.grant", "player.admin.revoke"} {
		check(send("adventure-1", action, adminPlayer, webOrigin, player), 403)
		check(send("adventure-1", action, adminPlayer, "https://example.net", f.admin), 403)
		for _, invalid := range []string{
			`{}`, `{"steamId":"76561198000000001"}`,
			strings.Replace(adminPlayer, "76561198000000001", "Aster", 1),
			strings.Replace(adminPlayer, "0123456789", "123", 1),
			strings.Replace(adminPlayer, "}", `,"auto":true}`, 1),
			strings.Replace(adminPlayer, "}", `,"steamId":"76561198000000002"}`, 1),
		} {
			check(send("adventure-1", action, invalid, webOrigin, f.admin), 400)
		}
	}
	for _, action := range []string{"player.admin.toggle", "player.admin.auto", "player.kick", "player.ban", "player.freeze"} {
		check(send("adventure-1", action, adminPlayer, webOrigin, f.admin), 400)
	}
	check(send("adventure-1", "game.control", `{"event":"duels"}`, webOrigin, f.admin), 400)
	check(send("adventure-1", "game.control", `{"event":"adventure"}`, webOrigin, f.admin), 400)
	check(send("7777", "game.read", "{}", webOrigin, f.admin), 400)
	check(send("adventure-1", "inventory.edit", "[]", webOrigin, f.admin), 400)
	check(send("adventure-1", "message.send", strings.Repeat("x", 17000), webOrigin, f.admin), 400)
	check(worker("", "7777", "bad", testHostV4, ""), 401)
	check(worker("", "7777", "bad", testHostV6, ""), 401)
	check(worker("", "7777", testLogKey, "2001:db8::3", ""), 403)
	check(worker("", "9999", testLogKey, testHostV6, ""), 403)
	check(worker("", "7777", testLogKey, "192.0.2.1", ""), 403)
	check(worker("", "9999", testLogKey, testHostV4, ""), 403)
	check(worker("/result", "07777", testLogKey, testHostV4, "{}"), 403)

	request := func(action, payload string) chan *httptest.ResponseRecorder {
		out := make(chan *httptest.ResponseRecorder, 1)
		go func() { out <- send("adventure-1", action, payload, webOrigin, f.admin) }()
		return out
	}
	poll := func(action, payload, ip string) string {
		w := worker("", "7777", testLogKey, ip, "")
		check(w, 200)
		var cmd serverCommand
		if json.Unmarshal(w.Body.Bytes(), &cmd) != nil || cmd.ID == "" || cmd.Action != action || string(cmd.Payload) != payload || cmd.Expires <= time.Now().UnixMilli() {
			t.Fatal("bad command", w.Body.String())
		}
		return cmd.ID
	}
	const control = `{"event":"pvpa"}`
	game := request("game.control", control)
	id := poll("game.control", control, testHostV4)
	check(worker("/result", "7777", testLogKey, testHostV4, `{"id":"`+id+`","data":{}}`), 204)
	check(<-game, 200)

	for _, action := range []string{"player.admin.grant", "player.admin.revoke"} {
		change := request(action, adminPlayer)
		commandID := poll(action, adminPlayer, testHostV4)
		reply := `{"id":"` + commandID + `","data":{"admin":{"auto":false,"world":true}}}`
		want := 200
		if action == "player.admin.revoke" {
			reply = `{"id":"` + commandID + `","error":"Player disconnected."}`
			want = 409
		}
		check(worker("/result", "7777", testLogKey, testHostV4, reply), 204)
		check(<-change, want)
	}
	var changes string
	if err := f.db.QueryRow(`SELECT group_concat(action || '=' || result, ',' ORDER BY id)
		FROM admin_events WHERE actor=? AND target='adventure-1/76561198000000001'`, webAdminID).Scan(&changes); err != nil ||
		changes != "player.admin.grant=accepted,player.admin.revoke=failed" {
		t.Fatal("missing world admin audit", changes, err)
	}

	const prefix = `{"steamId":"76561198000000001","connection":"0123456789ABCDEF0123456789ABCDEF",`
	const rev = `"revision":"FEDCBA9876543210FEDCBA9876543210"`
	for _, tc := range []struct{ action, body string }{
		{"player.bans", "{}"},
		{"player.team", prefix + `"team":0}`},
		{"player.freeze", prefix + `"frozen":false}`},
		{"player.kick", prefix + `"reason":"testing"}`},
		{"player.ban", prefix + `"reason":"testing"}`},
		{"player.unban", `{"steamId":"76561198000000001","world":"0123456789ABCDEF0123456789ABCDEF",` + rev + "}"},
		{"player.abilities.read", adminPlayer},
		{"player.abilities.edit", prefix + rev + `,"key":"god","value":false}`},
		{"player.abilities.edit", prefix + rev + `,"key":"speedBoost","value":0.15}`},
	} {
		check(send("adventure-1", tc.action, tc.body, webOrigin, player), 403)
		check(send("adventure-1", tc.action, tc.body, "https://example.net", f.admin), 403)
		change := request(tc.action, tc.body)
		key := poll(tc.action, tc.body, testHostV4)
		check(worker("/result", "7777", testLogKey, testHostV4, `{"id":"`+key+`","data":{}}`), 204)
		check(<-change, 200)
	}
	for _, tc := range []struct{ action, body string }{
		{"player.team", prefix + `"team":6}`},
		{"player.team", prefix + `"team":1,"team":2}`},
		{"player.freeze", prefix + `"frozen":1}`},
		{"player.freeze", prefix + `"frozen":null}`},
		{"player.kick", prefix + `"reason":"\nhello"}`},
		{"player.ban", prefix + `"reason":" "}`},
		{"player.ban", prefix + `"reason":"[i:50]"}`},
		{"player.bans", adminPlayer},
		{"player.unban", prefix + rev + "}"},
		{"player.abilities.read", prefix + rev + "}"},
		{"player.abilities.edit", prefix + rev + `,"key":"speedBoost","value":0.03}`},
		{"player.abilities.edit", prefix + rev + `,"key":"mineAura","value":1}`},
		{"player.abilities.edit", prefix + rev + `,"key":"maxMana","value":null}`},
		{"player.abilities.edit", prefix + rev + `,"key":"admin","value":true}`},
		{"inventory.edit", `{"slot":4}`},
	} {
		check(send("adventure-1", tc.action, tc.body, webOrigin, f.admin), 400)
	}
	const slot = prefix + `"slot":4,"expected":null,"type":1,"stack":1,"prefix":0,"loadout":0}`
	browser := request("inventory.edit", slot)
	id = poll("inventory.edit", slot, testHostV4)
	// A simultaneous browser refresh must not cause the pending edit to be lost.
	refresh := request("game.read", "{}")
	reply := `{"id":"` + id + `","data":{"slots":[]}}`
	check(worker("/result", "7777", "other-test-key", testHostV4, reply), 403)
	check(worker("/result", "7778", testLogKey, testHostV4, reply), 409)
	check(worker("/result", "7777", testLogKey, testHostV4, `{"id":"wrong","data":{}}`), 409)
	check(worker("/result", "7777", testLogKey, testHostV4, reply), 204)
	check(worker("/result", "7777", testLogKey, testHostV4, reply), 409)
	got := <-browser
	check(got, 200)
	if got.Body.String() != `{"slots":[]}` {
		t.Fatal(got.Body.String())
	}
	id = poll("game.read", "{}", testHostV6)
	check(worker("/result", "7777", testLogKey, testHostV6, `{"id":"`+id+`","error":"Game unavailable."}`), 204)
	got = <-refresh
	check(got, 409)
	if !strings.Contains(got.Body.String(), "Game unavailable.") {
		t.Fatal("missing error")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	params := url.Values{"id": {"adventure-1"}, "action": {"inventory.edit"}, "payload": {slot}}
	req := httptest.NewRequestWithContext(ctx, "POST", apiOrigin+"/admin/command", strings.NewReader(params.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	canceled := make(chan *httptest.ResponseRecorder, 1)
	go func() { canceled <- f.send(req, f.admin, webOrigin) }()
	id = poll("inventory.edit", slot, testHostV4)
	cancel()
	check(<-canceled, 499)
	check(worker("/result", "7777", testLogKey, testHostV4, `{"id":"`+id+`","data":{}}`), 409)

	// No worker: discard, and never apply the write when a new one connects.
	check(send("adventure-1", "message.send", "{}", webOrigin, f.admin), 503)
	var events string
	err := f.db.QueryRow(`SELECT group_concat(action || '=' || result, ',' ORDER BY id)
		FROM admin_events WHERE actor=? AND target='adventure-1'`, webAdminID).Scan(&events)
	if err != nil || events != "game.control=accepted,message.send=failed" {
		t.Fatal("unexpected command history", events, err)
	}
	err = f.db.QueryRow(`SELECT group_concat(action || '=' || result, ',' ORDER BY id)
		FROM admin_events WHERE actor=? AND target='adventure-1/76561198000000001'`, webAdminID).Scan(&events)
	if err != nil || events != changes+",player.team=accepted,player.freeze=accepted,player.kick=accepted,player.ban=accepted,player.unban=accepted,player.abilities.edit=accepted,player.abilities.edit=accepted,inventory.edit=accepted,inventory.edit=unconfirmed" {
		t.Fatal("unexpected audited actions or reads", events, err)
	}
	// Let the worker complete its poll. A short request deadline can
	// cancel the official key lookup before the worker reaches the inbox.
	empty := worker("", "7777", testLogKey, testHostV4, "")
	check(empty, http.StatusNoContent)
	if empty.Body.Len() != 0 {
		t.Fatalf("expired command delivered: %s", empty.Body)
	}
	if err := os.WriteFile(f.idsFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	check(send("adventure-1", "game.control", "{}", webOrigin, f.admin), 403)
}
