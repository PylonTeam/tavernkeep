package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"resin/tavernkeep/internal/gamehost"
	"resin/tavernkeep/internal/worldgen"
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
	return gamehost.Status{Revision: "r", State: "stopped", CanGenerate: true, Health: health, Worlds: []gamehost.World{}}, h.err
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
	registerServerHost(f.adminRoutes, f.auth, h)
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
		{id, "host.console", `{"revision":"r"}`}, {id, "host.console", `{"revision":"r","command":"admin Player"}`},
		{id, "host.read", `{"command":"admin Player"}`},
		{id, "host.start", "{}"}, {id, "host.stop", `{"world":"w","revision":"r"}`},
		{id, "host.select", `{"revision":"r"}`}, {id, "host.generate", `{"revision":"r"}`},
		{id, "host.delete", `{"revision":"r"}`},
		{id, "host.read", "{}{}"}, {id, "host.read", strings.Repeat("x", 8192)},
	} {
		check(400, admin, webOrigin, x.id, x.action, x.payload)
	}
	if len(h.calls) != 0 {
		t.Fatal("untrusted request reached host")
	}
	body := check(200, admin, webOrigin, id, "host.read", "{}")
	if !strings.Contains(body, `"nextName":"Adventure_1"`) || h.calls[0].Port != 7777 {
		t.Fatal(body, h.calls)
	}
	if !strings.Contains(body, `"health":{"cpuPercent":121.5,"memoryBytes":4294967296,"memoryTotalBytes":68719476736}`) {
		t.Fatal(body)
	}
	// A match is recorded while the form is open. Only an untouched suggestion advances.
	_, err := f.db.Exec(`INSERT INTO match(start,end,game_mode,official_identity_subject,official_identity_fingerprint)
    VALUES(1,2,'pvpa','local','test'),(2,3,'arenas','local','test')`)
	if err != nil {
		t.Fatal(err)
	}
	const gen = `{"revision":"r","options":{"name":"Adventure_1","seed":"a","size":"small","difficulty":"classic","evil":"random"}}`
	for _, name := range []string{"Winter Run", "Adventure_1"} {
		check(200, admin, webOrigin, id, "host.generate", strings.Replace(gen, "Adventure_1", name, 1))
		if got := h.calls[len(h.calls)-1].Options.Name; got != name {
			t.Fatalf("submitted %q, got %q", name, got)
		}
	}
	check(200, admin, webOrigin, id, "host.generate", strings.Replace(gen, `"name":"Adventure_1",`, "", 1))
	if h.calls[3].Action != "host.read" || h.calls[4].Options.Name != "Adventure_2" || h.calls[4].Options.Seed != "a" {
		t.Fatal(h.calls)
	}
	check(200, admin, webOrigin, "duels-1", "host.generate", gen)
	if h.calls[5].Options.Name != "Adventure_1" || h.calls[5].Port != 7791 {
		t.Fatal(h.calls[5])
	}
	if body = check(200, admin, webOrigin, id, "host.delete", `{"revision":"r","world":"w"}`); !strings.Contains(body, `"nextName":"Adventure_3"`) {
		t.Fatal(body)
	}
	h.err = errors.New("changed")
	check(409, admin, webOrigin, id, "host.select", `{"revision":"r","world":"w"}`)
	check(409, admin, webOrigin, id, "host.delete", `{"revision":"r","world":"w"}`)
	h.err = gamehost.ErrUnavailable
	check(503, admin, webOrigin, id, "host.read", "{}")
	if err := os.WriteFile(f.idsFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	check(403, admin, webOrigin, id, "host.generate", gen)
	if len(h.calls) != 10 {
		t.Fatal("revoked session reached host")
	}
}

func TestHostEditPolicy(t *testing.T) {
	f := newWebAuthFixture(t)
	h := new(testHost)
	registerServerHost(f.adminRoutes, f.auth, h)
	admin := f.signIn(t, webAdminID)
	for _, tc := range []struct {
		action, payload string
		status          int
	}{
		{"read", `{"revision":"old","world":"unused"}`, 200},
		{"info", `{"revision":"old"}`, 400},
		{"start", `{"revision":"r","options":{}}`, 400},
		{"restart", `{"revision":"r","world":"w"}`, 400},
		{"select", `{"revision":"r","world":"w","options":{}}`, 400},
		{"generate", `{"revision":"r","world":"w","options":{}}`, 400},
		{"delete", `{"world":"w"}`, 400},
	} {
		w := f.send(hostForm("duels-1", "host."+tc.action, tc.payload), admin, webOrigin)
		if w.Code != tc.status {
			t.Errorf("%s returned %d, want %d", tc.action, w.Code, tc.status)
		}
	}
	var audits int
	if err := f.db.QueryRow("SELECT count(*) FROM admin_events").Scan(&audits); err != nil || audits != 0 || len(h.calls) != 1 {
		t.Fatalf("reads and rejected edits: %d audits, %d calls, %v", audits, len(h.calls), err)
	}
}

func TestAdventurePreflight(t *testing.T) {
	f := newWebAuthFixture(t)
	st := gamehost.Status{Revision: "r", CanGenerate: true, Atlas: &gamehost.Dimensions{}}
	h := &testHost{snapshot: &st}
	registerServerHost(f.adminRoutes, f.auth, h)
	admin := f.signIn(t, webAdminID)
	const payload = `{"revision":"r","options":{"size":"atlas","difficulty":"classic","evil":"random"}}`
	for _, tc := range []struct {
		state, body string
		code        int
	}{
		{"running", payload, 409},
		{"stopped", strings.Replace(payload, `"r"`, `"stale"`, 1), 409},
		{"stopped", strings.Replace(payload, "atlas", "small", 1), 400},
		{"stopped", strings.Replace(payload, "random", "invalid", 1), 400},
		{"crashed", payload, 200},
	} {
		st.State, h.calls = tc.state, nil
		w := f.send(hostForm("adventure-1", "host.generate", tc.body), admin, webOrigin)
		if w.Code != tc.code || len(h.calls) == 0 || h.calls[0].Action != "host.read" {
			t.Fatalf("preflight %s: %d %v", tc.state, w.Code, h.calls)
		}
		if tc.code != 200 && len(h.calls) != 1 {
			t.Fatal("sent a write after a failed preflight")
		}
	}
	if len(h.calls) != 2 || h.calls[1].Options.Name != "Adventure_1" {
		t.Fatalf("failed preflights consumed a number: %v", h.calls)
	}
	var failed int
	if err := f.db.QueryRow("SELECT count(*) FROM admin_events WHERE action='host.generate' AND result='failed'").Scan(&failed); err != nil || failed != 4 {
		t.Fatalf("failed attempts audited: %d, %v", failed, err)
	}
}

func TestAdminHostProgress(t *testing.T) {
	f := newWebAuthFixture(t)
	h := &testHost{snapshot: &gamehost.Status{Revision: "r", State: "generating", Worlds: []gamehost.World{},
		Operation: &gamehost.Operation{ID: "op", Kind: "generate", State: "running", StartedAt: 100, ServerNow: 500,
			Steps: []gamehost.OperationStep{{ID: "pass-2", Label: "Passes 2–3", State: "running", StartedAt: 210, Estimated: true}}},
		Generation: &worldgen.Progress{Overall: 47.8, Current: 52.9, Message: "Making the world bloody", Evil: "crimson"}}}
	registerServerHost(f.adminRoutes, f.auth, h)
	admin := f.signIn(t, webAdminID)
	read := func() string {
		w := f.send(hostForm("adventure-1", "host.read", "{}"), admin, webOrigin)
		if w.Code != 200 || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("private host read: %d", w.Code)
		}
		return w.Body.String()
	}
	if body := read(); !strings.Contains(body, `"generation":{"message":"Making the world bloody","overall":47.8,"current":52.9,"evil":"crimson"}`) || strings.Contains(body, "nextName") {
		t.Fatal(body)
	}
	var view gamehost.Status
	if err := json.Unmarshal([]byte(read()), &view); err != nil || view.Operation == nil || view.Operation.ID != "op" ||
		view.Operation.ServerNow != 500 || len(view.Operation.Steps) != 1 || !view.Operation.Steps[0].Estimated ||
		view.Operation.Steps[0].StartedAt != 210 {
		t.Fatalf("lost host operation: %+v, %v", view.Operation, err)
	}
	h.snapshot.State, h.snapshot.Stage, h.snapshot.Generation, h.snapshot.Operation = "running", "mods", nil, nil
	if body := read(); !strings.Contains(body, `"stage":"mods"`) || strings.Contains(body, "generation") {
		t.Fatal(body)
	}
}

func TestAdminHostInfo(t *testing.T) {
	f := newWebAuthFixture(t)
	h := &testHost{snapshot: &gamehost.Status{Revision: "r", State: "running", Health: &gamehost.Health{MemoryTotalBytes: 64000},
		Specs: []gamehost.SpecGroup{{Title: "System", Help: "System details.", Rows: []gamehost.SpecRow{
			{Label: "Kernel", Value: "6.1", Help: "Linux version."},
		}}}}}
	registerServerHost(f.adminRoutes, f.auth, h)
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
		!strings.Contains(body, `"specs":[{"title":"System","help":"System details.","rows":[{"label":"Kernel","value":"6.1","help":"Linux version."}]}]`) ||
		strings.Contains(body, "nextName") {
		t.Fatal(w.Code, body, h.calls)
	}
}

func TestHostDisabled(t *testing.T) {
	f := newWebAuthFixture(t)
	registerServerHost(f.adminRoutes, f.auth, nil)
	w := f.send(hostForm("adventure-1", "host.read", "{}"), f.signIn(t, webAdminID), webOrigin)
	if w.Code != 503 {
		t.Fatal(w.Code)
	}
}
