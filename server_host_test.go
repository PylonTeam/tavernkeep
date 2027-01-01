package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"resin/tavernkeep/internal/gamehost"
)

type testHost struct {
	calls    []gamehost.Request
	err      error
	snapshot *gamehost.Status
}

func (h *testHost) Send(_ context.Context, req gamehost.Request) (gamehost.Status, error) {
	h.calls = append(h.calls, req)
	if h.snapshot != nil {
		return *h.snapshot, h.err
	}
	cpu, memory := 121.5, uint64(4294967296)
	health := &gamehost.Health{CPUPercent: &cpu, MemoryBytes: &memory, MemoryTotalBytes: 64 << 30}
	return gamehost.Status{Revision: "r", State: "stopped", Health: health, Worlds: []gamehost.World{}}, h.err
}

func hostForm(server, action, payload string) *http.Request {
	form := url.Values{"id": {server}, "action": {action}, "payload": {payload}}
	r := httptest.NewRequest("POST", apiOrigin+"/admin/host", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	return r
}

func TestAdminHost(t *testing.T) {
	f := newWebAuthFixture(t)
	h := new(testHost)
	registerServerHost(f.router, newWebAuth(f.db, f.idsFile), h)
	admin, player := f.signIn(t, webAdminID), f.signIn(t, webPlayerID)
	check := func(code int, actor *http.Cookie, origin, server, action, payload string) string {
		t.Helper()
		w := f.send(hostForm(server, action, payload), actor, origin)
		if w.Code != code || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("%s expected private %d, got %d %q", action, code, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	const id = "adventure-1"
	for _, c := range []*http.Cookie{nil, player} {
		check(403, c, webOrigin, id, "host.read", "{}")
		check(403, c, webOrigin, id, "host.start", `{"revision":"revision"}`)
	}
	for _, origin := range []string{"", "https://example.org"} {
		check(403, admin, origin, id, "host.read", "{}")
	}
	for _, x := range []struct{ id, action, payload string }{
		{"unknown", "host.read", "{}"}, {id, "host.console", "{}"}, {id, "host.read", `{"port":1234}`},
		{id, "host.start", "{}"}, {id, "host.stop", `{"world":"w","revision":"r"}`},
		{id, "host.select", `{"revision":"r"}`},
		{id, "host.delete", `{"revision":"r"}`},
		{id, "host.read", "{}{}"}, {id, "host.read", strings.Repeat("x", 8192)},
	} {
		check(400, admin, webOrigin, x.id, x.action, x.payload)
	}
	if len(h.calls) != 0 {
		t.Fatal("untrusted request reached host")
	}
	body := check(200, admin, webOrigin, id, "host.read", "{}")
	if h.calls[0].Port != 7777 {
		t.Fatal(body, h.calls)
	}
	if !strings.Contains(body, `"health":{"cpuPercent":121.5,"memoryBytes":4294967296,"memoryTotalBytes":68719476736}`) {
		t.Fatal(body)
	}
	check(200, admin, webOrigin, id, "host.delete", `{"revision":"r","world":"w"}`)
	h.err = errors.New("changed")
	check(409, admin, webOrigin, id, "host.select", `{"revision":"r","world":"w"}`)
	check(409, admin, webOrigin, id, "host.delete", `{"revision":"r","world":"w"}`)
	h.err = gamehost.ErrUnavailable
	check(503, admin, webOrigin, id, "host.read", "{}")
	if err := os.WriteFile(f.idsFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	check(403, admin, webOrigin, id, "host.start", `{"revision":"r"}`)
	if len(h.calls) != 5 {
		t.Fatal("revoked session reached host")
	}
}

func TestAdminHostInfo(t *testing.T) {
	f := newWebAuthFixture(t)
	h := &testHost{snapshot: &gamehost.Status{Revision: "r", State: "running", Health: &gamehost.Health{MemoryTotalBytes: 64000},
		Specs: []gamehost.SpecGroup{{Title: "System", Help: "System details.", Rows: []gamehost.SpecRow{
			{Label: "Kernel", Value: "6.1", Help: "Linux version."},
		}}}}}
	registerServerHost(f.router, newWebAuth(f.db, f.idsFile), h)
	admin := f.signIn(t, webAdminID)
	for _, c := range []struct {
		cookie          *http.Cookie
		origin, payload string
		code            int
	}{
		{nil, webOrigin, "{}", 403}, {f.signIn(t, webPlayerID), webOrigin, "{}", 403},
		{admin, "https://example.org", "{}", 403}, {admin, webOrigin, `{"world":"x"}`, 400},
		{admin, webOrigin, `{"path":"/etc"}`, 400},
	} {
		w := f.send(hostForm("adventure-1", "host.info", c.payload), c.cookie, c.origin)
		if w.Code != c.code || len(h.calls) > 0 || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("unexpected host.info request: %d %v", w.Code, h.calls)
		}
	}
	w := f.send(hostForm("adventure-1", "host.info", "{}"), admin, webOrigin)
	body := w.Body.String()
	if w.Code != 200 || len(h.calls) != 1 || h.calls[0].Action != "host.info" || h.calls[0].Port != 7777 ||
		w.Header().Get("Cache-Control") != "private, no-store" || !strings.Contains(body, `"health":{"memoryTotalBytes":64000}`) ||
		!strings.Contains(body, `"specs":[{"title":"System","help":"System details.","rows":[{"label":"Kernel","value":"6.1","help":"Linux version."}]}]`) {
		t.Fatal(w.Code, body, h.calls)
	}
}

func TestHostDisabled(t *testing.T) {
	f := newWebAuthFixture(t)
	registerServerHost(f.router, newWebAuth(f.db, f.idsFile), nil)
	w := f.send(hostForm("adventure-1", "host.read", "{}"), f.signIn(t, webAdminID), webOrigin)
	if w.Code != 503 {
		t.Fatal(w.Code)
	}
}
