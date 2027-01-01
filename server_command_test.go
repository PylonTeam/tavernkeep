package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestServerCommandBridge(t *testing.T) {
	f := newServerLogFixture(t)
	registerServerCommands(f.router, newWebAuth(f.db, f.idsFile))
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
	check(send("adventure-1", "game.control", `{"event":"duels"}`, webOrigin, f.admin), 400)
	check(send("7777", "game.read", "{}", webOrigin, f.admin), 400)
	check(send("adventure-1", "inventory.edit", "[]", webOrigin, f.admin), 400)
	check(send("adventure-1", "message.send", strings.Repeat("x", 17000), webOrigin, f.admin), 400)
	check(worker("", "7777", "bad", publicGameHost, ""), 401)
	check(worker("", "7777", "bad", publicGameHostV6, ""), 401)
	check(worker("", "7777", testLogKey, "2a01:4f8:13b:2cdc::3", ""), 403)
	check(worker("", "9999", testLogKey, publicGameHostV6, ""), 403)
	check(worker("", "7777", testLogKey, "192.0.2.1", ""), 403)
	check(worker("", "9999", testLogKey, publicGameHost, ""), 403)

	request := func(action string) chan *httptest.ResponseRecorder {
		out := make(chan *httptest.ResponseRecorder, 1)
		go func() { out <- send("adventure-1", action, `{"slot":4}`, webOrigin, f.admin) }()
		return out
	}
	poll := func(action, ip string) string {
		w := worker("", "7777", testLogKey, ip, "")
		check(w, 200)
		var cmd serverCommand
		if json.Unmarshal(w.Body.Bytes(), &cmd) != nil || cmd.ID == "" || cmd.Action != action || string(cmd.Payload) != `{"slot":4}` || cmd.Expires <= time.Now().UnixMilli() {
			t.Fatal("bad command", w.Body.String())
		}
		return cmd.ID
	}
	browser := request("inventory.edit")
	id := poll("inventory.edit", publicGameHost)
	// A simultaneous browser refresh must not cause the pending edit to be lost.
	refresh := request("game.read")
	reply := `{"id":"` + id + `","data":{"slots":[]}}`
	check(worker("/result", "7777", "other-test-key", publicGameHost, reply), 403)
	check(worker("/result", "7778", testLogKey, publicGameHost, reply), 409)
	check(worker("/result", "7777", testLogKey, publicGameHost, `{"id":"wrong","data":{}}`), 409)
	check(worker("/result", "7777", testLogKey, publicGameHost, reply), 204)
	check(worker("/result", "7777", testLogKey, publicGameHost, reply), 409)
	got := <-browser
	check(got, 200)
	if got.Body.String() != `{"slots":[]}` {
		t.Fatal(got.Body.String())
	}
	id = poll("game.read", publicGameHostV6)
	check(worker("/result", "7777", testLogKey, publicGameHostV6, `{"id":"`+id+`","error":"Game unavailable."}`), 204)
	got = <-refresh
	check(got, 409)
	if !strings.Contains(got.Body.String(), "Game unavailable.") {
		t.Fatal("missing error")
	}

	// No worker: discard, and never apply the write when a new one connects.
	check(send("adventure-1", "message.send", "{}", webOrigin, f.admin), 503)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "POST", apiOrigin+"/official/command?port=7777", nil)
	req.RemoteAddr = publicGameHost + ":8123"
	req.Header.Set("Authorization", "Bearer "+testLogKey)
	if w := f.send(req, nil, ""); w.Body.Len() != 0 {
		t.Fatal("expired command delivered")
	}
	if err := os.WriteFile(f.idsFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	check(send("adventure-1", "game.control", "{}", webOrigin, f.admin), 403)
}
