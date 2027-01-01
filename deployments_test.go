package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"resin/tavernkeep/internal/gamehost"
	"resin/tavernkeep/internal/packs"
)

type testDeploymentHost struct {
	testHost
	actor, uploaded string
	writes          int
	reject          bool
}

func (h *testDeploymentHost) Deploy(ctx context.Context, mode, actor, contentType string, r io.Reader) (gamehost.Deployment, int, error) {
	h.actor = actor
	if r != nil {
		h.writes++
		data, err := io.ReadAll(r)
		if err != nil {
			return gamehost.Deployment{}, 400, err
		}
		h.uploaded = string(data)
		if h.reject {
			return gamehost.Deployment{}, 409, fmt.Errorf("stale revision")
		}
		mode = "adventure"
	}
	return gamehost.Deployment{Mode: mode, Revision: "r", Servers: []gamehost.ServerPack{{ID: "adventure-1"}, {ID: "adventure-2"}}}, 200, nil
}

func TestDeploymentCommitHistory(t *testing.T) {
	f := newWebAuthFixture(t)
	first, second := strings.Repeat("a", 40), strings.Repeat("b", 40)
	if _, err := f.db.Exec("INSERT INTO mod_builds VALUES ('h1', ?), ('h2', ?), ('bad', 'not a commit')", first, second); err != nil {
		t.Fatal(err)
	}
	mod := func(hash string) packs.Mod {
		return packs.Mod{Name: "Pylon", Version: "1.0", Hash: hash}
	}
	view := gamehost.Deployment{
		Active: packs.Manifest{Mods: []packs.Mod{mod("h1")}},
		Staged: &packs.Manifest{Disabled: []packs.Mod{mod("h2")}},
		Releases: []gamehost.Release{
			{Number: 3, Pack: packs.Manifest{Mods: []packs.Mod{mod("h1")}}},
			{Number: 2, Pack: packs.Manifest{Mods: []packs.Mod{mod("upload")}}},
			{Number: 1, Pack: packs.Manifest{Disabled: []packs.Mod{mod("bad")}}},
		},
	}
	if err := f.auth.deploymentCommits(t.Context(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Active.Mods[0].Commit != first || view.Staged.Disabled[0].Commit != second ||
		view.Releases[0].Pack.Mods[0].Commit != first || view.Releases[1].Pack.Mods[0].Commit != "" ||
		view.Releases[2].Pack.Disabled[0].Commit != "" {
		t.Fatalf("unexpected source labels: %+v", view)
	}
}

func TestDeploymentAccess(t *testing.T) {
	f := newWebAuthFixture(t)
	h := new(testDeploymentHost)
	allow := filepath.Join(t.TempDir(), "deploy.txt")
	browser := &serverBrowser{}
	for i := range 2 {
		browser.rows = append(browser.rows, serverRow{communityServer: communityServer{ID: fmt.Sprintf("adventure-%d", i+1)}, State: "online", Stale: i > 0, CheckedAt: time.Now(), RequiredMods: []serverMod{{Name: "Pylon", Version: "1.4.9", Hash: "f378504e05ec"}}})
	}
	registerDeployments(f.adminRoutes, f.auth, h, browser, allow)
	registerServerHost(f.adminRoutes, f.auth, h)
	admin, player := f.signIn(t, webAdminID), f.signIn(t, webPlayerID)
	call := func(want int, method, origin string, cookie *http.Cookie) gamehost.Deployment {
		t.Helper()
		req := httptest.NewRequest(method, apiOrigin+"/admin/deployments?mode=adventure", strings.NewReader("private-contents"))
		req.Header.Set("X-Pylon-Actor", "spoof")
		req.Header.Set("Content-Type", "multipart/form-data; boundary=a")
		res := f.send(req, cookie, origin)
		if res.Code != want || res.Header().Get("Cache-Control") != "private, no-store" || strings.Contains(res.Body.String(), "private-contents") {
			t.Fatal(res.Code, res.Body.String())
		}
		var view gamehost.Deployment
		if want == 200 && json.Unmarshal(res.Body.Bytes(), &view) != nil {
			t.Fatal(res.Body.String())
		}
		return view
	}
	for _, cookie := range []*http.Cookie{nil, player} {
		call(403, "GET", webOrigin, cookie)
		call(403, "POST", webOrigin, cookie)
	}
	if view := call(200, "GET", webOrigin, admin); !view.BuildOnly || view.CanDeploy || len(view.Servers[0].Running) != 1 || len(view.Servers[1].Running) != 0 {
		t.Fatal(view)
	}
	call(403, "POST", webOrigin, admin)
	if err := os.WriteFile(allow, []byte(webAdminID+" # operator\n"+webPlayerID+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	call(403, "POST", webOrigin, player)
	for _, origin := range []string{"", "https://example.test"} {
		call(403, "POST", origin, admin)
	}
	if h.writes != 0 {
		t.Fatal("untrusted request reached host")
	}
	r := f.send(hostForm("adventure-1", "host.stop", `{"revision":"r"}`), admin, webOrigin)
	if r.Code != 200 {
		t.Fatal(r.Body.String())
	}
	view := call(200, "POST", webOrigin, admin)
	if h.writes != 1 || h.actor != webAdminID || h.uploaded != "private-contents" || !view.CanDeploy || len(view.History) != 1 || view.History[0].Action != "host.stop" || view.History[0].Actor != webAdminID {
		t.Fatal(h, view)
	}
	if err := os.WriteFile(allow, nil, 0600); err != nil {
		t.Fatal(err)
	}
	call(403, "POST", webOrigin, admin)
	if err := os.WriteFile(f.idsFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	call(403, "GET", webOrigin, admin)
	if h.writes != 1 {
		t.Fatal("revoked session uploaded files")
	}
}

func TestDeploymentRejections(t *testing.T) {
	f := newWebAuthFixture(t)
	h := &testDeploymentHost{reject: true}
	registerDeployments(f.adminRoutes, f.auth, h, nil, f.idsFile)
	admin := f.signIn(t, webAdminID)
	for _, tc := range []struct {
		method, content string
		size            int64
		status          int
	}{
		{"GET", "", 0, 400},
		{"POST", "application/json", 7, 400},
		{"POST", "multipart/form-data", (129 << 20) + 1, 400},
		{"POST", "multipart/form-data; boundary=a", -1, 409},
	} {
		req := httptest.NewRequest(tc.method, apiOrigin+"/admin/deployments?mode=unknown", strings.NewReader("private"))
		req.Header.Set("Content-Type", tc.content)
		req.ContentLength = tc.size
		if res := f.send(req, admin, webOrigin); res.Code != tc.status || strings.Contains(res.Body.String(), "private") {
			t.Fatalf("%s %s: %d %s", tc.method, tc.content, res.Code, res.Body)
		}
	}
	var count int
	err := f.db.QueryRow("SELECT count(*) FROM admin_events WHERE actor=? AND action='deployment.request' AND target='deployment' AND result='failed'", webAdminID).Scan(&count)
	if err != nil || count != 1 || h.writes != 1 || h.uploaded != "private" {
		t.Fatalf("failed uploads: %d forwarded, %d audited, %v", h.writes, count, err)
	}
}

func TestAdventureNumbers(t *testing.T) {
	f := newWebAuthFixture(t)
	ctx := context.Background()
	if name, err := adventureName(ctx, f.db, 205, false); err != nil || name != "Adventure_205" {
		t.Fatal(name, err)
	}
	results := make(chan string, 8)
	for range 8 {
		go func() {
			name, err := adventureName(ctx, f.db, 205, true)
			if err != nil {
				t.Error(err)
			}
			results <- name
		}()
	}
	seen := map[string]bool{}
	for range 8 {
		seen[<-results] = true
	}
	for i := 205; i < 213; i++ {
		if !seen[fmt.Sprintf("Adventure_%d", i)] {
			t.Fatal(seen)
		}
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	f.open(t)
	if name, err := adventureName(ctx, f.db, 0, false); err != nil || name != "Adventure_213" {
		t.Fatal(name, err)
	}
}
