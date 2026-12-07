package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"
)

const fixturePublicMatchLog = publicMatchLogHeader + "[00:00:00] Match started\n" +
	"[00:00:10] Player joined\n[00:00:14] Boss defeated\n[00:00:20] World save started\n[00:01:00] Match ended\n"

func TestPublicMatchLogFormat(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		duration int64
		valid    bool
	}{
		{"safe event list", fixturePublicMatchLog, 60, true},
		{"duration rounding", fixturePublicMatchLog, 58, true},
		{"late boundary", fixturePublicMatchLog, 44, false},
		{"wrong match duration", fixturePublicMatchLog, 120, false},
		{"single second", publicMatchLogHeader + "[00:00:00] Match started\n[00:00:01] Match ended\n", 1, true},
		{"spaces after event", strings.Replace(fixturePublicMatchLog, "Player joined", "Player joined ", 1), 60, false},
		{"chat not allowed", strings.Replace(fixturePublicMatchLog, "Player joined", "Private message: hello", 1), 60, false},
		{"address not allowed", strings.Replace(fixturePublicMatchLog, "Player joined", "Player joined from 192.0.2.1", 1), 60, false},
		{"extra marker", strings.Replace(fixturePublicMatchLog, "Player joined", "Match started", 1), 60, false},
		{"event after end", fixturePublicMatchLog + "[00:01:00] Server warning\n", 60, false},
		{"invalid clock", strings.Replace(fixturePublicMatchLog, "00:00:10", "00:00:61", 1), 60, false},
		{"nonmonotonic", strings.Replace(fixturePublicMatchLog, "00:00:10", "00:00:15", 1), 60, false},
		{"CRLF", strings.ReplaceAll(fixturePublicMatchLog, "\n", "\r\n"), 60, false},
		{"extra newline", fixturePublicMatchLog + "\n", 60, false},
		{"no end marker", strings.Replace(fixturePublicMatchLog, "Match ended", "Server warning", 1), 60, false},
		{"wrong header", strings.TrimPrefix(fixturePublicMatchLog, publicMatchLogHeader), 60, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validPublicMatchLog(tt.content, tt.duration); got != tt.valid {
				t.Errorf("validPublicMatchLog() = %v, want %v", got, tt.valid)
			}
		})
	}
}

func TestOfficialPublicMatchLogPublication(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `INSERT INTO official(name, key) VALUES ('Host', 'host-key'), ('Other', 'other-key')`)
	arenasTestExec(t, conn, `INSERT INTO match(id, start, end, game_mode, official_identity_subject, official_identity_fingerprint)
		VALUES (377, 1000, 1060, 'pvpa', 'Host', 'host-key'), (378, 2000, 2060, 'pvpa', 'Host', 'host-key')`)
	arenasTestExec(t, conn, `UPDATE match SET replay_url = 'https://example.invalid/replay/377.reese' WHERE id = 377`)
	arenasTestExec(t, conn, `INSERT INTO match_player (match_id, id, name, team, reward, kills, deaths, winner)
		VALUES (377, '76561198000000011', 'Fixture', 1, 0, 0, 0, 0)`)

	var calls atomic.Int32
	var available atomic.Bool
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		content, err := io.ReadAll(r.Body)
		if r.Method != http.MethodPut || r.URL.Path != "/fixture-bucket/match-logs/377.log" ||
			r.Header.Get("X-Amz-Acl") != "public-read" ||
			r.Header.Get("Content-Type") != "text/plain; charset=utf-8" ||
			r.Header.Get("Content-Disposition") != `attachment; filename="match-377.log"` ||
			err != nil || string(content) != fixturePublicMatchLog {
			t.Errorf("unexpected public log request (read error %v): %s %s", err, r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !available.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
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

	router := gin.New()
	router.PUT("/match-logs/v1/:id", officialAuthHandler, matchLogUploadHandler)
	router.GET("/match/:v", corsPublic, requireVersionHandler, getMatchHandler)
	put := func(path, token, contentType, content string, unknownLength bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/match-logs/v1/"+path, strings.NewReader(content))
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
	expectList := func(query, logURL string) {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/match/v1"+query, nil))
		expectStatus(rec, http.StatusOK)
		var matches []struct {
			ID        int64   `json:"id"`
			ReplayURL *string `json:"replayUrl"`
			LogURL    *string `json:"logUrl"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &matches); err != nil {
			t.Fatal(err)
		}
		var found bool
		for _, match := range matches {
			if match.ID != 377 {
				if match.LogURL != nil {
					t.Errorf("unexpected log URL on match %d", match.ID)
				}
				continue
			}
			found = true
			if match.ReplayURL == nil || *match.ReplayURL != "https://example.invalid/replay/377.reese" {
				t.Error("existing replay URL is missing")
			}
			if logURL == "" {
				if match.LogURL != nil {
					t.Error("unpublished log URL was exposed")
				}
			} else if match.LogURL == nil || *match.LogURL != logURL {
				t.Errorf("match log URL missing or differs from %q", logURL)
			}
		}
		if !found {
			t.Error("fixture match is missing")
		}
	}

	const contentType = "text/plain; charset=utf-8"
	expectList("?gameMode=pvpa", "")
	expectStatus(put("377", "", contentType, fixturePublicMatchLog, false), http.StatusUnauthorized)
	expectStatus(put("377", "other-key", contentType, fixturePublicMatchLog, false), http.StatusForbidden)
	expectStatus(put("0377", "host-key", contentType, fixturePublicMatchLog, false), http.StatusBadRequest)
	expectStatus(put("999", "host-key", contentType, fixturePublicMatchLog, false), http.StatusNotFound)
	expectStatus(put("377", "host-key", "application/json", fixturePublicMatchLog, false), http.StatusUnsupportedMediaType)
	expectStatus(put("377", "host-key", contentType, fixturePublicMatchLog+"extra secret\n", false), http.StatusBadRequest)
	largeBody := strings.Repeat("x", maxPublicMatchLogBytes+1)
	expectStatus(put("377", "host-key", contentType, largeBody, false), http.StatusRequestEntityTooLarge)
	expectStatus(put("377", "host-key", contentType, largeBody, true), http.StatusRequestEntityTooLarge)
	if calls.Load() != 0 {
		t.Fatal("invalid uploads reached storage")
	}

	expectStatus(put("377", "host-key", contentType, fixturePublicMatchLog, false), http.StatusServiceUnavailable)
	expectList("?gameMode=pvpa", "")
	changed := strings.Replace(fixturePublicMatchLog, "Player joined", "Player left", 1)
	expectStatus(put("377", "host-key", contentType, changed, false), http.StatusConflict)
	available.Store(true)
	rec := put("377", "host-key", contentType, fixturePublicMatchLog, false)
	expectStatus(rec, http.StatusCreated)
	const expectedURL = "https://example.invalid/match-logs/377.log"
	var receipt publicMatchLogReceipt
	if err := json.Unmarshal(rec.Body.Bytes(), &receipt); err != nil || receipt.LogURL != expectedURL {
		t.Fatalf("published URL = %q, err = %v", receipt.LogURL, err)
	}
	expectList("?gameMode=pvpa", expectedURL)
	expectList("?id=76561198000000011", expectedURL)
	expectStatus(put("377", "host-key", contentType, fixturePublicMatchLog, false), http.StatusOK)
	expectStatus(put("377", "host-key", contentType, changed, false), http.StatusConflict)
	if got := calls.Load(); got != 2 {
		t.Fatalf("storage calls = %d, want one failed publication and one successful retry", got)
	}
}
