package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"
)

func TestPrivateMatchReads(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `INSERT INTO match(id, start, end, game_mode, official_identity_subject, official_identity_fingerprint)
		VALUES (7, 1000, 1060, 'pvpa', 'Host', 'host-key'), (8, 2000, 2060, 'pvpa', 'Host', 'host-key')`)
	arenasTestExec(t, conn, `INSERT INTO match_player (match_id, id, name, team, reward, kills, deaths, winner)
		VALUES (7, ?, 'Fixture', 1, 0, 0, 0, 0)`, diagnosticsFixturePlayer)
	arenasTestExec(t, conn, "INSERT INTO match_metric(match_id, key, value) VALUES (7, ?, ?)", matchDiagnosticsMetric, diagnosticsFixtureSummary)
	// Match 8 is still inside the spectator delay.
	arenasTestExec(t, conn, "INSERT INTO match_map_replay(match_id, part_count, available_at) VALUES (7, 2, 0), (8, 1, unixepoch() + 600)")

	var reads atomic.Int32
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		io.WriteString(w, r.URL.Path)
	}))
	t.Cleanup(storage.Close)
	oldClient, oldBucket := s3Client, s3ReplayBucket
	t.Cleanup(func() { s3Client, s3ReplayBucket = oldClient, oldBucket })
	s3ReplayBucket = "test"
	s3Client = s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(storage.URL),
		Credentials:  credentials.NewStaticCredentialsProvider("access", "secret", ""),
		Retryer:      aws.NopRetryer{},
		UsePathStyle: true,
	})

	auth := newWebAuthFixture(t)
	router := gin.New()
	registerPrivateMatchReads(router, newWebAuth(auth.db, auth.idsFile))
	get := func(path, origin string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("GET %s: %d, want %d", path, w.Code, want)
		}
		if !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("GET %s: cacheable %d response", path, w.Code)
		}
		if origin == webOrigin && (w.Header().Get("Access-Control-Allow-Origin") != webOrigin ||
			w.Header().Get("Access-Control-Allow-Credentials") != "true") {
			t.Fatalf("GET %s: the website cannot read the %d response", path, w.Code)
		}
		if want == http.StatusForbidden && w.Body.Len() != 0 {
			t.Fatalf("GET %s: refusal has a body", path)
		}
		return w
	}

	const diagnostics, replay = "/admin/match-diagnostics/7", "/admin/map-replays/7"
	player, admin := auth.signIn(t, webPlayerID), auth.signIn(t, webAdminID)
	for _, path := range []string{diagnostics, replay, replay + "?part=1"} {
		get(path, webOrigin, nil, 403)
		get(path, webOrigin, player, 403)
		get(path, "https://elsewhere.example", admin, 403)
	}
	get("/admin/match-diagnostics/8", webOrigin, admin, 404)
	get("/admin/match-diagnostics/99", webOrigin, admin, 404)
	get("/admin/map-replays/8", webOrigin, admin, 404)
	get(replay+"?part=2", webOrigin, admin, 404)
	for _, path := range []string{"/admin/match-diagnostics/07", "/admin/match-diagnostics/x", "/admin/map-replays/0",
		"/admin/map-replays/x", replay + "?part=-1", replay + "?part=x"} {
		get(path, webOrigin, admin, 400)
	}
	if reads.Load() != 0 {
		t.Fatal("a refused or missing replay reached storage")
	}

	assertDiagnosticsFixtureSummary(t, get(diagnostics, webOrigin, admin, 200).Body.String())
	for path, key := range map[string]string{replay: "/test/map-replays/v1/7.json.gz", replay + "?part=1": "/test/map-replays/v1/7-1.json.gz"} {
		w := get(path, webOrigin, admin, 200)
		if w.Body.String() != key || w.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("GET %s returned the wrong part", path)
		}
	}

	// Access ends with the admin list, not with the session.
	if err := os.WriteFile(auth.idsFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	get(diagnostics, webOrigin, admin, 403)
	get(replay, webOrigin, admin, 403)
	if reads.Load() != 2 {
		t.Fatal("a removed admin reached storage")
	}
}
