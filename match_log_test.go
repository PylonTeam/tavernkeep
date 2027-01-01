package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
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

const fixtureOriginalMatchLog = "\uFEFF[22:52:30.000] [Main Thread/INFO] [PvPAdventure]: Match stage is now Playing\r\n" +
	"[22:52:45.000] [Main Thread/DEBUG] [Network]: Associated 192.0.2.1:7777 with Björn\r\n" +
	"[22:53:00.000] [Main Thread/INFO] [StatusText]: Saving world data\r\n" +
	"\tat Example.Save() in C:\\Fixture\\世界\\Save.cs:line 42\r\n" +
	"[22:53:30.000] [Main Thread/INFO] [PvPAdventure]: Match stage is now Completed"

func TestOfficialPrivateMatchLog(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `INSERT INTO official(name, key) VALUES ('Host', 'host-key'), ('Other', 'other-key')`)
	arenasTestExec(t, conn, `INSERT INTO match(id, start, end, game_mode, official_identity_subject, official_identity_fingerprint)
		VALUES (377, 1000, 1060, 'pvpa', 'Host', 'host-key'), (378, 2000, 2060, 'pvpa', 'Host', 'host-key')`)
	// Upgrade the original rows before checking owner and foreign uploads.
	if err := migrateMatchOwners(conn); err != nil {
		t.Fatal(err)
	}
	arenasTestExec(t, conn, `UPDATE match SET replay_url = 'https://example.invalid/replay/377.reese' WHERE id = 377`)
	arenasTestExec(t, conn, `INSERT INTO match_player (match_id, id, name, team, reward, kills, deaths, winner)
		VALUES (377, '76561198000000011', 'Fixture', 1, 0, 0, 0, 0)`)

	var calls, downloads atomic.Int32
	var available atomic.Bool
	var objectBytes atomic.Pointer[[]byte]
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			downloads.Add(1)
			if r.Header.Get("Authorization") == "" {
				t.Error("unsigned archive download")
			}
			switch r.URL.Path {
			case "/fixture-bucket/match-logs/v2/377.log":
				io.WriteString(w, fixtureOriginalMatchLog)
			case "/fixture-bucket/match-logs/378.log":
				io.WriteString(w, "legacy transcript")
			default:
				t.Errorf("unexpected object key %s", r.URL.Path)
			}
			return
		}
		calls.Add(1)
		content, err := io.ReadAll(r.Body)
		if r.Method != http.MethodPut || r.URL.Path != "/fixture-bucket/match-logs/v2/377.log" ||
			r.Header.Get("X-Amz-Acl") != "private" ||
			r.Header.Get("Content-Type") != "text/plain; charset=utf-8" ||
			r.Header.Get("Content-Disposition") != `attachment; filename="TPVPA-377-ServerLog.log"` ||
			err != nil || string(content) != fixtureOriginalMatchLog {
			t.Errorf("unexpected private log request (read error %v): %s %s", err, r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !available.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		objectBytes.Store(&content)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(storage.Close)
	oldClient, oldBucket, oldEndpoint := s3Client, s3ReplayBucket, s3Endpoint
	t.Cleanup(func() { s3Client, s3ReplayBucket, s3Endpoint = oldClient, oldBucket, oldEndpoint })
	s3Client = s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(storage.URL),
		Credentials:  credentials.NewStaticCredentialsProvider("access", "secret", ""),
		Retryer:      aws.NopRetryer{},
		UsePathStyle: true,
	})
	s3ReplayBucket, s3Endpoint = "fixture-bucket", "example.invalid"

	// A deployment can also have the original transcript table.
	closeStatements()
	arenasTestExec(t, conn, `CREATE TABLE match_log (match_id INTEGER PRIMARY KEY, published_at INTEGER, log_url TEXT);
	INSERT INTO match_log VALUES (378,1,'https://old.invalid/378.log')`)
	if err := prepareStatements(); err != nil {
		t.Fatal(err)
	}
	auth := newWebAuthFixture(t)
	router := gin.New()
	router.GET("/admin/match-logs/:id", newWebAuth(auth.db, auth.idsFile).requireAdmin, matchLogDownloadHandler)
	router.PUT("/match-logs/v2/:id", officialAuthHandler, matchLogUploadHandler)
	router.GET("/match/:v", corsPublic, requireVersionHandler, getMatchHandler)
	put := func(path, token, contentType, content string, unknownLength bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/match-logs/v2/"+path, strings.NewReader(content))
		if unknownLength {
			req.ContentLength = -1
		}
		req.Header.Set("Content-Type", contentType)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	expectStatus := func(rec *httptest.ResponseRecorder, status int) {
		t.Helper()
		if rec.Code != status {
			t.Fatalf("status = %d, want %d: %s", rec.Code, status, rec.Body.String())
		}
	}
	expectList := func(query string, hasLog bool) {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/match/v1"+query, nil))
		expectStatus(rec, http.StatusOK)
		var matches []struct {
			ID        int64   `json:"id"`
			ReplayURL *string `json:"replayUrl"`
			HasLog    bool    `json:"hasLog"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &matches); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(rec.Body.String(), "logUrl") || strings.Contains(rec.Body.String(), ".log") {
			t.Fatal("object link in public match history")
		}
		var found bool
		for _, match := range matches {
			if match.ID != 377 {
				if match.ID == 378 && !match.HasLog {
					t.Error("legacy transcript missing")
				}
				continue
			}
			found = true
			if match.ReplayURL == nil || *match.ReplayURL != "https://example.invalid/replay/377.reese" {
				t.Error("existing replay URL is missing")
			}
			if match.HasLog != hasLog {
				t.Error("wrong availability")
			}
		}
		if !found {
			t.Error("fixture match is missing")
		}
	}

	const contentType = "text/plain; charset=utf-8"
	expectList("?gameMode=pvpa", false)
	expectStatus(put("377", "", contentType, fixtureOriginalMatchLog, false), http.StatusUnauthorized)
	expectStatus(put("377", officialFingerprint("host-key"), contentType, fixtureOriginalMatchLog, false), http.StatusUnauthorized)
	expectStatus(put("377", "other-key", contentType, fixtureOriginalMatchLog, false), http.StatusForbidden)
	expectStatus(put("0377", "host-key", contentType, fixtureOriginalMatchLog, false), http.StatusBadRequest)
	expectStatus(put("999", "host-key", contentType, fixtureOriginalMatchLog, false), http.StatusNotFound)
	expectStatus(put("377", "host-key", "application/json", fixtureOriginalMatchLog, false), http.StatusUnsupportedMediaType)
	expectStatus(put("377", "host-key", contentType, "# PvP Hub public match log v1\n[00:00:00] Match started\n[00:01:00] Match ended\n", false), http.StatusBadRequest)
	expectStatus(put("377", "host-key", contentType, "", false), http.StatusBadRequest)
	expectStatus(put("377", "host-key", contentType, fixtureOriginalMatchLog+"\xff", false), http.StatusBadRequest)
	largeBody := strings.Repeat("x", maxMatchLogBytes+1)
	expectStatus(put("377", "host-key", contentType, largeBody, false), http.StatusRequestEntityTooLarge)
	expectStatus(put("377", "host-key", contentType, largeBody, true), http.StatusRequestEntityTooLarge)
	if calls.Load() != 0 {
		t.Fatal("invalid uploads reached storage")
	}

	expectStatus(put("377", "host-key", contentType, fixtureOriginalMatchLog, false), http.StatusServiceUnavailable)
	expectList("?gameMode=pvpa", false)
	changed := strings.Replace(fixtureOriginalMatchLog, "Saving world data", "Loading world data", 1)
	expectStatus(put("377", "host-key", contentType, changed, false), http.StatusConflict)
	available.Store(true)
	rec := put("377", "host-key", contentType, fixtureOriginalMatchLog, false)
	expectStatus(rec, http.StatusCreated)
	if strings.Contains(rec.Body.String(), "logUrl") {
		t.Fatal("upload disclosed a public URL")
	}
	expectList("?gameMode=pvpa", true)
	expectList("?id=76561198000000011", true)
	expectStatus(put("377", "host-key", contentType, fixtureOriginalMatchLog, false), http.StatusOK)
	expectStatus(put("377", "host-key", contentType, changed, false), http.StatusConflict)
	published := objectBytes.Load()
	if published == nil {
		t.Fatal("original log was not stored")
	}
	var digest string
	var size int
	if err := conn.QueryRow("SELECT sha256, byte_size FROM match_log_v2 WHERE match_id = 377").Scan(&digest, &size); err != nil {
		t.Fatal(err)
	}
	if digest != fmt.Sprintf("%x", sha256.Sum256(*published)) || size != len(*published) {
		t.Error("stored receipt describes different bytes from the stored object")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("storage calls = %d, want one failed publication and one successful retry", got)
	}

	download := func(id string, cookie *http.Cookie, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("GET", "/admin/match-logs/"+id, nil)
		req.Header.Set("Origin", webOrigin)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		expectStatus(w, want)
		return w
	}
	download("377", nil, 403)
	download("377", auth.signIn(t, webPlayerID), 403)
	admin := auth.signIn(t, webAdminID)
	download("0377", admin, 400)
	download("400", admin, 404)
	if downloads.Load() != 0 {
		t.Fatal("denied or missing log reached storage")
	}
	w := download("377", admin, 200)
	if w.Body.String() != fixtureOriginalMatchLog || w.Header().Get("Cache-Control") != "private, no-store" ||
		w.Header().Get("Content-Disposition") != `attachment; filename="TPVPA-377-ServerLog.log"` {
		t.Fatal("raw attachment differs")
	}
	if download("378", admin, 200).Body.String() != "legacy transcript" {
		t.Fatal("legacy download differs")
	}
	if err := os.WriteFile(auth.idsFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	download("377", admin, 403)
	if downloads.Load() != 2 {
		t.Fatal("revoked admin reached storage")
	}
}
