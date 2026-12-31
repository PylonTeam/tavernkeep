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
)

type testDeploymentHost struct {
	testHost
	actor, uploaded string
	writes          int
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
		mode = "adventure"
	}
	return gamehost.Deployment{Mode: mode, Revision: "r", Servers: []gamehost.Assignment{{ID: "adventure-1"}, {ID: "adventure-2"}}}, 200, nil
}

func TestDeploymentAccess(t *testing.T) {
	f := newWebAuthFixture(t)
	auth := newWebAuth(f.db, f.idsFile)
	h := new(testDeploymentHost)
	allow := filepath.Join(t.TempDir(), "deploy.txt")
	browser := &serverBrowser{}
	for i := range 2 {
		browser.rows = append(browser.rows, serverRow{communityServer: communityServer{ID: fmt.Sprintf("adventure-%d", i+1)}, State: "online", Stale: i > 0, CheckedAt: time.Now(), RequiredMods: []serverMod{{Name: "Pylon", Version: "1.4.9", Hash: "f378504e05ec"}}})
	}
	registerDeployments(f.router, auth, h, browser, allow)
	registerServerHost(f.router, auth, h)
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
	if view := call(200, "GET", webOrigin, admin); view.CanDeploy || len(view.Servers[0].Running) != 1 || len(view.Servers[1].Running) != 0 {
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
