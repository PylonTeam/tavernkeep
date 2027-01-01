package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestMatchSubmissionFormats(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, "INSERT INTO official(name, key) VALUES ('Host', 'fixture')")
	router := gin.New()
	router.POST("/match/:v", requireVersionHandler, officialAuthHandler, recordMatchHandler)

	const noMetrics = `{"start":"2026-01-01T10:00:00Z","end":"2026-01-01T10:10:00Z","gameMode":"duels","players":{"1":{}},"teams":[null]}`
	for _, tc := range []struct {
		version   string
		multipart bool
		payload   string
		status    int
		message   string
	}{
		{"v3", false, "{}", 400, "check version"},
		{"v1", true, "{}", 415, ""},
		{"v2", false, "{}", 415, ""},
		{"v1", false, noMetrics, 400, "Metrics"},
		{"v2", true, noMetrics, 400, "must include replay"},
		{"v2", true, "{}", 400, ErrUnsupportedGameMode.Error()},
		{"v2", true, "", 400, "Payload"},
		{"v1", false, strings.Replace(noMetrics, `"1":{}`, `"1":{"kills":-1}`, 1), 400, "kills"},
		{"v2", true, strings.Replace(noMetrics, `"1":{}`, `"1":{"deaths":-1}`, 1), 400, "deaths"},
		{"v2", true, strings.Replace(noMetrics, `"1":{}`, `"1":{"stats":{"hits":0}}`, 1), 400, "stats"},
		{"v2", true, strings.Replace(noMetrics, `"1":{}`, `"1":{"itemStats":{"hits":{"7":0}}}`, 1), 400, "item stats"},
		{"v1", false, strings.Replace(noMetrics, `"1":{}`, `"0":{}`, 1), 400, "player ID"},
		{"v1", false, strings.Replace(noMetrics, `"1":{}`, `"1":{"team":2}`, 1), 400, "team"},
		{"v1", false, strings.Replace(noMetrics, `[null]`, `[null,{"points":-1}]`, 1), 400, "negative team points"},
		{"v1", false, strings.Replace(noMetrics, `[null]`, `[null,{"bosses":[1,1]}]`, 1), 400, "duplicate team boss"},
	} {
		var b bytes.Buffer
		contentType := "application/json"
		if tc.multipart {
			w := multipart.NewWriter(&b)
			if err := w.WriteField("payload", tc.payload); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			contentType = w.FormDataContentType()
		} else {
			b.WriteString(tc.payload)
		}
		req := httptest.NewRequest(http.MethodPost, "/match/"+tc.version, &b)
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.message) || tc.status == 415 && rec.Body.Len() != 0 {
			t.Errorf("%s %s: got %d %q, want %d containing %q", tc.version, contentType, rec.Code, rec.Body.String(), tc.status, tc.message)
		}
	}
}

func TestMatchRoundRollback(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `
        INSERT INTO official(name,key) VALUES ('Host','fixture');
        INSERT INTO profile (id,gems,gender,clothing_style,hair_style,hair_color,skin_color,eye_color,
            shirt_color,under_shirt_color,pants_color,shoe_color) VALUES ('42',5,0,0,0,0,0,0,0,0,0,0);
        CREATE TRIGGER reject_round BEFORE INSERT ON match_team_round BEGIN SELECT RAISE(ABORT, 'fixture'); END;
    `)
	router := gin.New()
	router.POST("/match/:v", requireVersionHandler, officialAuthHandler, recordMatchHandler)
	const payload = `{"start":"2026-01-01T10:00:00Z","end":"2026-01-01T10:10:00Z","gameMode":"ctg",
        "players":{"42":{"name":"Fixture","team":2,"reward":3,"avatarUrl":"spoof","stats":{"kills":1},
        "itemStats":{"hits":{"7":2}},"gemCaptures":[0,1]}},"metrics":{"key":"value"},
        "teams":[null,null,{"gemCaptures":[0,1]}]}`
	post := func(want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/match/v1", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fixture")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want || strings.Contains(rec.Body.String(), "spoof") {
			t.Fatalf("got %d %s, want %d", rec.Code, rec.Body.String(), want)
		}
	}
	check := func(sql string, want int) {
		t.Helper()
		var got int
		if err := conn.QueryRow(sql).Scan(&got); err != nil || got != want {
			t.Fatalf("%s: got %d, want %d, err %v", sql, got, want, err)
		}
	}
	post(500)
	check("SELECT gems FROM profile WHERE id='42'", 5)
	for _, table := range []string{"match", "match_player", "match_player_stat", "match_player_item_stat", "match_player_round", "match_metric", "match_team", "match_team_round"} {
		check("SELECT count(*) FROM "+table, 0)
	}
	arenasTestExec(t, conn, "DROP TRIGGER reject_round")
	post(201)
	check("SELECT gems FROM profile WHERE id='42'", 8)
	check("SELECT value FROM match_player_item_stat WHERE id='42' AND item=7 AND key='hits'", 2)
	check("SELECT gem_captures FROM match_team_round WHERE team=2 AND \"index\"=1", 1)
	check("SELECT count(*) FROM match_player_round WHERE id='42'", 2)
}

func TestMatchRetry(t *testing.T) {
	conn := arenasTestDB(t)
	seedArenasTestDefinitions(t, conn)
	arenasTestExec(t, conn, `INSERT INTO official(name,key) VALUES ('Host','test'),('Other','other');
 INSERT INTO profile VALUES('42',5,0,0,0,0,0,0,0,0,0,0)`)
	r := gin.New()
	r.POST("/match/:v", requireVersionHandler, officialAuthHandler, recordMatchHandler)
	const result = `{"start":"2026-01-01T10:00:00Z","end":"2026-01-01T10:03:00Z","gameMode":"arenas","boss":4,
 "players":{"42":{"name":"A","winner":true,"reward":3,"team":1}},"metrics":{"match_token":"abc"},"teams":[null,{}]}`
	post := func(key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/match/v1", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	replies := make(chan *httptest.ResponseRecorder, 6)
	for i := 0; i < cap(replies); i++ {
		go func() { replies <- post("test", result) }()
	}
	created := 0
	for i := 0; i < cap(replies); i++ {
		w := <-replies
		if w.Code == 201 {
			created++
		} else if w.Code != 200 {
			t.Fatal(w.Code, w.Body)
		}
		var row struct{ ID int64 }
		if json.Unmarshal(w.Body.Bytes(), &row) != nil || row.ID != 1 {
			t.Fatal(w.Body)
		}
	}
	var gems, progress int
	if err := conn.QueryRow("SELECT gems, progress FROM profile JOIN achievement USING(id) WHERE name='win_5'").Scan(&gems, &progress); err != nil || created != 1 || gems != 8 || progress != 1 {
		t.Fatal(err, created, gems, progress)
	}
	if w := post("test", strings.Replace(result, `"reward":3`, `"reward":4`, 1)); w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	if w := post("other", result); w.Code != 201 {
		t.Fatal(w.Code, w.Body)
	}
	legacy := strings.Replace(result, `"match_token":"abc"`, "", 1)
	if w := post("test", legacy); w.Code != 201 {
		t.Fatal(w.Code, w.Body)
	}
	if w := post("test", strings.Replace(legacy, `"team":1`, `"team": 1`, 1)); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	withToken := strings.Replace(legacy, `"metrics":{}`, `"metrics":{},"mapReplayToken":"0123456789abcdef0123456789abcdef"`, 1)
	if w := post("test", withToken); w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	changed := strings.Replace(withToken, `"reward":3`, `"reward":4`, 1)
	if w := post("test", changed); w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	if err := conn.QueryRow("SELECT gems FROM profile WHERE id=42").Scan(&gems); err != nil || gems != 14 {
		t.Fatalf("unexpected credit after conflicting retry: %d %v", gems, err)
	}
}

func TestSlowReplayAndRetry(t *testing.T) {
	t.Setenv("TMP", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, "INSERT INTO official(name,key) VALUES('Host','test')")
	var calls atomic.Int32
	release := make(chan struct{})
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil || string(data) != "fixture" {
			t.Error(err, string(data))
		}
		if calls.Add(1) == 1 {
			select {
			case <-release:
			case <-time.After(5 * time.Second):
				t.Error("response waited for S3")
			}
			w.WriteHeader(503)
		}
	}))
	t.Cleanup(storage.Close)
	old, bucket, endpoint := s3Client, s3ReplayBucket, s3Endpoint
	t.Cleanup(func() { s3Client, s3ReplayBucket, s3Endpoint = old, bucket, endpoint })
	s3ReplayBucket, s3Endpoint = "bucket", "example.invalid"
	s3Client = s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(storage.URL), Credentials: credentials.NewStaticCredentialsProvider("access", "secret", ""), Retryer: aws.NopRetryer{}, UsePathStyle: true})
	startTestReplayQueue(t)
	r := gin.New()
	r.POST("/match/:v", requireVersionHandler, officialAuthHandler, recordMatchHandler)
	post := func(want int, id int) string {
		t.Helper()
		var b bytes.Buffer
		form := multipart.NewWriter(&b)
		form.WriteField("payload", fmt.Sprintf(`{"start":"2026-01-01T10:00:00Z","end":"2026-01-01T10:10:00Z","gameMode":"duels","players":{"1":{"reward":%d}},"teams":[null]}`, id))
		f, err := form.CreateFormFile("replay", "game.reese")
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(f, "fixture")
		form.Close()
		req := httptest.NewRequest("POST", "/match/v2", &b)
		req.Header.Set("Authorization", "Bearer test")
		req.Header.Set("Content-Type", form.FormDataContentType())
		if err := req.ParseMultipartForm(1); err != nil {
			t.Fatal(err)
		}
		defer req.MultipartForm.RemoveAll()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != want || !strings.Contains(w.Body.String(), fmt.Sprintf(`"id":%d`, id)) {
			t.Fatal(w.Code, w.Body)
		}
		return w.Body.String()
	}
	post(201, 1)
	post(200, 1)
	close(release)
	// Storage recovers without the game server submitting another report.
	waitForReplay(t, 1)
	if !strings.Contains(post(200, 1), "Duels-1.reese") || calls.Load() != 2 {
		t.Fatal("replay retry count", calls.Load())
	}

	// Simulate unavailable local storage after committing the game.
	running := replays
	replays = &replayQueue{dir: t.TempDir() + "/missing"}
	if body := post(503, 2); !strings.Contains(body, "Match saved") {
		t.Fatalf("silent staging failure: %s", body)
	}
	replays = running
	post(200, 2)
	waitForReplay(t, 2)
	var gems int
	if err := conn.QueryRow("SELECT gems FROM pending_gems WHERE id='1'").Scan(&gems); err != nil || gems != 3 {
		t.Fatalf("unexpected rewards after storage failure: %d %v", gems, err)
	}
}
