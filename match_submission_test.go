package main

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
