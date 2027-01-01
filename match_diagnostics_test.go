package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"
)

const diagnosticsFixturePlayer = "76561198000000011"
const diagnosticsOtherPlayer = "76561198000000022"
const diagnosticsFixtureSummary = `{
	"matchToken":"private-token",
	"hostSummary":"private-host",
	"server":{"sampleCount":4096,"peakUpdateMs":12.5,"averageUpdatesPerSecond":60,"peakCpuPercent":4.3,"peakWorkingSetBytes":2048},
	"players":{
		"76561198000000011":{"sampleCount":4096,"medianRttMs":12.5,"p95RttMs":30,"peakRttMs":45,"participantKey":"private-character"},
		"76561198000000022":{"sampleCount":10,"medianRttMs":5,"p95RttMs":6,"peakRttMs":7}
	},
	"hardware":{
		"76561198000000011":{"cpu":"Fixture CPU","gpu":"Fixture GPU","ramMiB":16384,"serial":"private-serial"},
		"76561198000000022":{"cpu":"Other CPU"}
	}
}`

func TestOfficialMatchDiagnostics(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, "INSERT INTO official(name, key) VALUES ('Fixture host', 'fixture-official-key')")

	const fixtureReplay = "fixture replay data"
	var replayUploads atomic.Int32
	var rejectReplay atomic.Bool
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/fixture-replays/replay/TPVPA-") ||
			err != nil || string(body) != fixtureReplay {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		replayUploads.Add(1)
		// Other requests share the one connection, so it must be free during an upload.
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		var saved bool
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/fixture-replays/replay/TPVPA-"), ".reese")
		if err := conn.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM match WHERE id = ?)", id).Scan(&saved); err != nil || !saved {
			t.Errorf("match %s during its replay upload: saved = %t, %v", id, saved, err)
		}
		if rejectReplay.Load() {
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
		Credentials:  credentials.NewStaticCredentialsProvider("fixture-access", "fixture-secret", ""),
		Retryer:      aws.NopRetryer{},
		UsePathStyle: true,
	})
	s3ReplayBucket = "fixture-replays"
	s3Endpoint = "example.invalid"
	startTestReplayQueue(t)

	router := gin.New()
	router.POST("/match/:v", requireVersionHandler, officialAuthHandler, recordMatchHandler)
	router.GET("/match/:v", corsPublic, requireVersionHandler, getMatchHandler)
	router.GET("/admin/match-diagnostics/:id", adminMatchDiagnosticsHandler)
	request := func(method, url, contentType string, body io.Reader, authorized bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, url, body)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if authorized {
			req.Header.Set("Authorization", "Bearer fixture-official-key")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	var sequence int
	post := func(version string, summary string, authorized bool) *httptest.ResponseRecorder {
		t.Helper()
		payload := `{"start":"2026-12-05T20:00:00Z","end":"2026-12-05T22:00:00Z",
			"gameMode":"pvpa","players":{"` + diagnosticsFixturePlayer + `":{"name":"Fixture","team":1,"kills":0,"deaths":0}},
			"metrics":{"fixtureMetric":"kept","diagnostics":"private-spoof"},"teams":[null,{}]`
		if summary != "" {
			payload += `,"diagnostics":` + summary
		}
		sequence++
		payload = strings.Replace(payload, `"fixtureMetric"`, fmt.Sprintf(`"match_token":"test-%d","fixtureMetric"`, sequence), 1) + "}"
		if version == "v1" {
			return request(http.MethodPost, "/match/v1", "application/json", strings.NewReader(payload), authorized)
		}
		var buffer bytes.Buffer
		writer := multipart.NewWriter(&buffer)
		if err := writer.WriteField("payload", payload); err != nil {
			t.Fatal(err)
		}
		replay, err := writer.CreateFormFile("replay", "fixture.reese")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := replay.Write([]byte(fixtureReplay)); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		rec := request(http.MethodPost, "/match/v2", writer.FormDataContentType(), &buffer, authorized)
		var reply struct{ ID int64 }
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		if !rejectReplay.Load() {
			waitForReplay(t, reply.ID)
		}
		return rec
	}
	read := func(query string) *httptest.ResponseRecorder {
		return request(http.MethodGet, "/match/v1"+query, "", nil, false)
	}
	readDiagnostics := func(id int64) *httptest.ResponseRecorder {
		return request(http.MethodGet, fmt.Sprintf("/admin/match-diagnostics/%d", id), "", nil, false)
	}

	if rec := post("v1", diagnosticsFixtureSummary, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized submission status = %d", rec.Code)
	}
	timelineSummary := strings.TrimSuffix(diagnosticsFixtureSummary, "}") + `,"timeline":` + diagnosticsFixtureTimeline + "}"
	var postedIDs []int64
	for _, version := range []string{"v1", "v2"} {
		rec := post(version, timelineSummary, true)
		if rec.Code != http.StatusCreated {
			t.Fatalf("%s POST status = %d, body = %s", version, rec.Code, rec.Body.String())
		}
		postResponse := rec.Body.String()
		if strings.Contains(postResponse, "diagnostics") || strings.Contains(postResponse, "private-") ||
			!strings.Contains(postResponse, `"fixtureMetric":"kept"`) {
			t.Fatalf("%s ordinary POST response changed: %s", version, postResponse)
		}
		var reply struct {
			ID        int64   `json:"id"`
			ReplayURL *string `json:"replayUrl"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil || reply.ID <= 0 ||
			reply.ReplayURL != nil {
			t.Fatalf("%s unexpected initial response: %s (%v)", version, postResponse, err)
		}
		if err := conn.QueryRow("SELECT replay_url FROM match WHERE id=?", reply.ID).Scan(&reply.ReplayURL); err != nil {
			t.Fatal(err)
		}
		if (version == "v2") != (reply.ReplayURL != nil) || reply.ReplayURL != nil && *reply.ReplayURL != fmt.Sprintf("https://example.invalid/replay/TPVPA-%d.reese", reply.ID) {
			t.Fatalf("%s: wrong stored replay URL for match %d", version, reply.ID)
		}
		postedIDs = append(postedIDs, reply.ID)
		get := readDiagnostics(reply.ID)
		if get.Code != http.StatusOK {
			t.Fatalf("diagnostics GET status = %d, headers = %v", get.Code, get.Header())
		}
		assertDiagnosticsFixtureSummary(t, get.Body.String())
		assertDiagnosticsFixtureTimeline(t, get.Body.Bytes())
		if stored := diagnosticsMetricFromDB(t, conn, reply.ID); stored != get.Body.String() {
			t.Fatal("the response differs from the canonical diagnostics stored with the match")
		}
	}
	if replayUploads.Load() != 1 {
		t.Fatalf("replay uploads = %d, want 1", replayUploads.Load())
	}

	for _, version := range []string{"v1", "v2"} {
		for _, invalid := range []string{"", `"invalid summary"`, `{"players":{"76561198000000011":{"sampleCount":0}}}`} {
			rec := post(version, invalid, true)
			var posted struct{ ID int64 }
			if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &posted) != nil || posted.ID <= 0 {
				t.Fatalf("%s invalid optional diagnostics disrupted the ordinary POST: %d %s", version, rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "private-") || len(diagnosticsMetricFromDB(t, conn, posted.ID)) != 0 ||
				readDiagnostics(posted.ID).Code != http.StatusNotFound {
				t.Fatal("absent or invalid diagnostics exposed a legacy metrics value")
			}
		}
	}

	arenasTestExec(t, conn, "UPDATE match_metric SET value = ? WHERE match_id = ? AND key = ?",
		timelineSummary, postedIDs[0], matchDiagnosticsMetric)
	unfiltered := readDiagnostics(postedIDs[0])
	if unfiltered.Code != http.StatusOK {
		t.Fatalf("stored timeline lookup got %d", unfiltered.Code)
	}
	assertDiagnosticsFixtureTimeline(t, unfiltered.Body.Bytes())

	arenasTestExec(t, conn, "UPDATE match_metric SET value = ? WHERE match_id = ? AND key = ?",
		diagnosticsFixtureSummary, postedIDs[0], matchDiagnosticsMetric)
	legacy := readDiagnostics(postedIDs[0])
	if legacy.Code != http.StatusOK {
		t.Fatalf("legacy lookup got %d", legacy.Code)
	}
	assertDiagnosticsFixtureSummary(t, legacy.Body.String())
	if strings.Contains(legacy.Body.String(), `"timeline"`) {
		t.Fatal("legacy diagnostics returned an empty timeline")
	}

	public := fmt.Sprintf("?diagnosticsFor=%d", postedIDs[1])
	for _, query := range []string{public, public + "&id=" + diagnosticsFixturePlayer, "?diagnostics%46or=1", "?diagnosticsFor"} {
		if rec := read(query); rec.Code != http.StatusGone || rec.Body.Len() != 0 {
			t.Errorf("public %s: %d with %d bytes, want an empty 410", query, rec.Code, rec.Body.Len())
		}
	}
	for _, query := range []string{"", "?id=" + diagnosticsFixturePlayer, "?gameMode=pvpa"} {
		rec := read(query)
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "[") || strings.Contains(rec.Body.String(), "diagnostics") {
			t.Errorf("ordinary match GET %s changed: %d %s", query, rec.Code, rec.Body.String())
		}
	}

	rejectReplay.Store(true)
	if failed := post("v2", diagnosticsFixtureSummary, true); failed.Code != http.StatusCreated || strings.Contains(failed.Body.String(), "replayUrl") {
		t.Fatalf("match with a failed replay upload: %d %s", failed.Code, failed.Body.String())
	}
	var savedMatches, savedDiagnostics, replays int
	if err := conn.QueryRow("SELECT COUNT(replay_url) FROM match").Scan(&replays); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow("SELECT COUNT(*) FROM match").Scan(&savedMatches); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow("SELECT COUNT(*) FROM match_metric WHERE key = ?", matchDiagnosticsMetric).Scan(&savedDiagnostics); err != nil {
		t.Fatal(err)
	}
	if savedMatches != 9 || savedDiagnostics != 3 || replays != 4 {
		t.Fatalf("a failed replay upload must only cost the replay (matches=%d, diagnostics=%d, replays=%d)", savedMatches, savedDiagnostics, replays)
	}
}

func diagnosticsMetricFromDB(t *testing.T, conn *sql.DB, matchID int64) string {
	t.Helper()
	value, err := readMatchDiagnosticsMetric(context.Background(), conn, matchID)
	if err != nil {
		t.Fatal(err)
	}
	return value.String
}

func assertDiagnosticsFixtureSummary(t *testing.T, summary string) {
	t.Helper()
	if strings.Contains(summary, "private-") || strings.Contains(summary, diagnosticsOtherPlayer) {
		t.Fatalf("diagnostics leaked private or off-roster data: %s", summary)
	}
	var actual matchDiagnosticsSummary
	if err := json.Unmarshal([]byte(summary), &actual); err != nil {
		t.Fatal(err)
	}
	if actual.Server == nil || actual.Server.SampleCount != 4096 ||
		len(actual.Players) != 1 || len(actual.Hardware) != 1 ||
		!strings.Contains(summary, `"cpu":"Fixture CPU"`) || !strings.Contains(summary, `"ramMiB":16384`) ||
		!strings.Contains(summary, `"p95RttMs":30`) {
		t.Fatalf("diagnostics did not retain the allowlisted data: %s", summary)
	}
}
