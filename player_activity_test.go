package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPlayerActivity(t *testing.T) {
	officialAuthTestDatabase(t)
	f := newWebAuthFixture(t)
	history, err := newPopulationHistory(f.db)
	if err != nil {
		t.Fatal(err)
	}
	history.register(f.router, newWebAuth(f.db, f.idsFile))
	admin := f.signIn(t, webAdminID)
	player := f.signIn(t, webPlayerID)
	const upload = "/population/v1/activity?port="
	const read = "/admin/population/v1/activity?id=duels-1"

	send := func(port, key string, event playerEvent, want int) {
		t.Helper()
		body, _ := json.Marshal(event)
		req := httptest.NewRequest("PUT", apiOrigin+upload+port, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if w := f.send(req, nil, ""); w.Code != want {
			t.Fatalf("PUT %s got %d want %d", port, w.Code, want)
		}
	}
	now := time.Now().Add(-time.Minute)
	join := playerEvent{ID: strings.Repeat("a", 32), At: now.Add(-time.Hour).UnixMilli(),
		Action: "joined", Name: "Kite <3", SteamID: webPlayerID}
	left := playerEvent{ID: strings.Repeat("b", 32), At: now.UnixMilli(),
		Action: "left", Name: join.Name, SteamID: join.SteamID}
	send("7791", "", join, 401)
	send("7791", "unknown", join, 401)
	send("9999", "fabricated-test-key", join, 404)
	send("7791&port=7777", "fabricated-test-key", join, 400)
	for _, change := range []func(*playerEvent){
		func(e *playerEvent) { e.Action = "spawned" },
		func(e *playerEvent) { e.ID = "bad-id" },
		func(e *playerEvent) { e.Name = "line\nbreak" },
		func(e *playerEvent) { e.SteamID = "0" },
		func(e *playerEvent) { e.At = now.Add(time.Hour).UnixMilli() },
		func(e *playerEvent) { e.At = now.Add(-8 * 24 * time.Hour).UnixMilli() },
	} {
		e := join
		change(&e)
		send("7791", "fabricated-test-key", e, 400)
	}
	send("7791", "fabricated-test-key", left, 204)
	send("7791", "fabricated-test-key", join, 204)
	send("7791", "fabricated-test-key", join, 204) // Lost response retried.
	send("7777", "fabricated-test-key", join, 204)
	old := join
	old.ID = strings.Repeat("c", 32)
	old.At = now.Add(-25 * time.Hour).UnixMilli()
	send("7791", "fabricated-test-key", old, 204)

	check := func(target string, want ...playerEvent) {
		t.Helper()
		w := f.request("GET", target, admin, webOrigin)
		var data struct{ Events []playerEvent }
		if w.Code != 200 || w.Header().Get("Cache-Control") != "private, no-store" ||
			w.Header().Get("Access-Control-Allow-Credentials") != "true" || json.Unmarshal(w.Body.Bytes(), &data) != nil ||
			data.Events == nil || !slices.Equal(data.Events, want) {
			t.Fatalf("%s: %d %s", target, w.Code, w.Body)
		}
	}
	check(read, left, join)
	check(read+"&hours=168", left, join, old)
	check(read+"&hours=24", left, join)
	check("/admin/population/v1/activity?id=adventure-1", join)
	check("/admin/population/v1/activity?id=arenas-1")
	public := f.request("GET", "/population/v1?id=duels-1", nil, webOrigin)
	if public.Code != 200 || strings.Contains(public.Body.String(), "events") || strings.Contains(public.Body.String(), webPlayerID) {
		t.Fatal("unexpected public population response")
	}
	for _, cookie := range []*http.Cookie{nil, player} {
		if w := f.request("GET", read, cookie, webOrigin); w.Code != 403 || w.Body.Len() > 0 {
			t.Fatal("exposed activity to a non-admin")
		}
	}
	if w := f.request("GET", read, admin, "https://example.test"); w.Code != 403 {
		t.Fatal("allowed a different browser origin")
	}
	for i := 1; i <= 105; i++ {
		join.ID = fmt.Sprintf("%032x", i)
		join.At = now.Add(time.Duration(i) * time.Millisecond).UnixMilli()
		send("7791", "fabricated-test-key", join, 204)
	}
	var page struct{ Events []playerEvent }
	w := f.request("GET", read, admin, webOrigin)
	if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Events) != 100 || page.Events[0] != join {
		t.Fatal("expected the latest 100 events")
	}
	if err := history.save(t.Context(), nil, now.Add(8*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	check(read + "&hours=168")
	if err := os.WriteFile(f.idsFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if w := f.request("GET", read, admin, webOrigin); w.Code != 403 {
		t.Fatal("retained access after admin removal")
	}
}
