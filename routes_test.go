package main

import (
	"context"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestRoutes(t *testing.T) {
	// Use a real database and the production router without local credentials,
	// background probes, or a connection to Sentry.
	t.Chdir(t.TempDir())
	t.Setenv("TAVERNKEEP_HOST_SOCKET", "")
	history, err := newPopulationHistory(arenasTestDB(t))
	if err != nil {
		t.Fatal(err)
	}
	servers := &serverBrowser{population: history, rows: []serverRow{}, expires: time.Now().Add(time.Hour)}
	servers.host.lookup = func(context.Context) []netip.Addr {
		return []netip.Addr{netip.MustParseAddr("192.0.2.2")}
	}
	router := newRouter(t.Context(), servers, func(c *gin.Context) {
		c.Header("X-Test-Game", "true")
	})

	// Send JSON without a session, Steam ticket or official key. A missing
	// server ID also lets us exercise the live routes without opening a stream.
	want := map[string]struct {
		status int
		access string
		game   bool
	}{
		"GET /shop/:v":                {200, "public", true},
		"POST /shop/purchase/:v":      {401, "steam", true},
		"GET /profile/:v":             {400, "open", true},
		"GET /profile/inventory/:v":   {401, "steam", true},
		"POST /profile/equip/:v":      {401, "steam", true},
		"POST /profile/character/:v":  {401, "steam", true},
		"GET /match/:v":               {200, "public", true},
		"POST /match/:v":              {401, "official", true},
		"GET /accolades/:v":           {200, "open", true},
		"GET /achievements/:v":        {401, "steam", true},
		"POST /achievements/:v":       {401, "official", true},
		"POST /achievements/claim/:v": {401, "steam", true},
		"GET /leaderboard/:v":         {200, "public", true},
		"GET /stats/:v/summary":       {200, "public", true},

		"POST /auth/login":    {200, "session", false},
		"POST /auth/callback": {415, "session", false},
		"GET /auth/session":   {200, "session", false},
		"POST /auth/logout":   {204, "session", false},

		"GET /portraits/:v":             {400, "public", false},
		"GET /steam-profile/v1":         {400, "public", false},
		"GET /servers/:v":               {200, "public", false},
		"GET /servers/:v/addresses":     {200, "public", false},
		"GET /population/:v":            {400, "public", false},
		"GET /live/v1":                  {404, "public", false},
		"GET /live/v1/world":            {404, "public", false},
		"PUT /population/v1/activity":   {401, "official", false},
		"PUT /live/v1":                  {401, "official", false},
		"PUT /live/v1/world":            {401, "official", false},
		"PUT /live/v1/log":              {401, "official", false},
		"PUT /match-logs/v2/:id":        {401, "official", false},
		"POST /official/command":        {401, "worker", false},
		"POST /official/command/result": {401, "worker", false},

		"GET /admin/servers/:v":             {403, "admin", false},
		"GET /admin/population/:v/activity": {403, "admin", false},
		"GET /admin/live/v1":                {403, "admin", false},
		"GET /admin/live/v1/world":          {403, "admin", false},
		"GET /admin/match-logs/:id":         {403, "admin", false},
		"GET /admin/server-log":             {403, "log", false},
		"GET /admin/server-log/download":    {403, "log", false},
		"GET /admin/match-diagnostics/:id":  {403, "private", false},
		"GET /admin/map-replays/:id":        {403, "private", false},
		"POST /admin/command":               {403, "private", false},
		"POST /admin/host":                  {403, "private", false},
		"POST /admin/host-preview":          {403, "private", false},
		"GET /admin/deployments":            {403, "private", false},
		"POST /admin/deployments":           {403, "private", false},
		"GET /admin/mod-builds":             {403, "private", false},
		"POST /admin/mod-builds":            {403, "private", false},
		"POST /admin/mod-builds/stage":      {403, "private", false},
		"POST /admin/mod-builds/discard":    {403, "private", false},
		"GET /admin/mod-builds/branches":    {403, "private", false},
		"GET /admin/mod-builds/commits":     {403, "private", false},

		"GET /admin/manage/service":           {403, "private", false},
		"GET /admin/manage/activity":          {403, "private", false},
		"GET /admin/manage/players":           {403, "private", false},
		"GET /admin/manage/players/:id":       {403, "private", false},
		"POST /admin/manage/players/:id/gems": {403, "private", false},
	}
	params := strings.NewReplacer(":v", "v1", ":id", "1")
	for _, route := range router.Routes() {
		key := route.Method + " " + route.Path
		tc, ok := want[key]
		if !ok {
			t.Errorf("unexpected route %s", key)
			continue
		}
		delete(want, key)
		t.Run(key, func(t *testing.T) {
			req := httptest.NewRequest(route.Method, params.Replace(route.Path), nil)
			req.Header.Set("Origin", webOrigin)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Errorf("got %d, want %d: %s", w.Code, tc.status, w.Body)
			}
			check := func(name, value string, enabled bool) {
				t.Helper()
				if !enabled {
					value = ""
				}
				if got := w.Header().Get(name); got != value {
					t.Errorf("%s = %q, want %q", name, got, value)
				}
			}
			check("X-Test-Game", "true", tc.game)
			credentials := tc.access == "session" || strings.HasPrefix(route.Path, "/admin/")
			check("Access-Control-Allow-Origin", webOrigin, credentials || tc.access == "public")
			check("Access-Control-Allow-Credentials", "true", credentials)
			check("Referrer-Policy", "no-referrer", tc.access == "session" || tc.access == "log")
			private := tc.access == "private" || tc.access == "log" || tc.access == "worker"
			check("X-Content-Type-Options", "nosniff", private)
			switch tc.access {
			case "session":
				check("Cache-Control", "no-store", true)
			case "admin", "private", "log", "worker":
				check("Cache-Control", "private, no-store", private)
			case "steam":
				if !strings.Contains(w.Body.String(), ErrNoSteamAuth.Error()) {
					t.Errorf("missing Steam ticket check: %s", w.Body)
				}
			}
			if (tc.access == "official" || tc.access == "worker") && !strings.Contains(w.Body.String(), ErrNoOfficialAuth.Error()) {
				t.Errorf("missing official key check: %s", w.Body)
			}
		})
	}
	for key := range want {
		t.Errorf("missing route %s", key)
	}

	// Both upload formats share a route. After authentication an empty body
	// should reach its version's parser (400) only for the right media type.
	arenasTestExec(t, db, "INSERT INTO official(name, key) VALUES ('Test', 'test-key')")
	for _, tc := range []struct {
		path, contentType string
		status            int
	}{
		{"/match/v1", "application/json", 400},
		{"/match/v1", "multipart/form-data; boundary=test", 415},
		{"/match/v2", "multipart/form-data; boundary=test", 400},
		{"/match/v2", "application/json", 415},
	} {
		req := httptest.NewRequest("POST", tc.path, nil)
		req.Header.Set("Authorization", "Bearer test-key")
		req.Header.Set("Content-Type", tc.contentType)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != tc.status {
			t.Errorf("POST %s as %s: got %d, want %d", tc.path, tc.contentType, w.Code, tc.status)
		}
	}
}
