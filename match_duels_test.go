package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestDuelsMatchRejectsBossData(t *testing.T) {
	cases := []struct {
		name         string
		matchFields  string
		playerFields string
		teamFields   string
	}{
		{name: "match boss", matchFields: `,"boss":4`},
		{name: "player boss damage", playerFields: `"bossDamage":0`},
		{name: "player boss damage stat", playerFields: `"stats":{"boss_damage_dealt":10}`},
		{name: "player boss damage item stat", playerFields: `"itemStats":{"boss_damage_dealt":{"1":10}}`},
		{name: "team boss damage", teamFields: `"bossDamage":0`},
		{name: "team bosses", teamFields: `"bosses":[4]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"gameMode":"duels","players":{"%d":{%s}},"teams":[null,{%s}]%s}`,
				arenasTestPlayer, tc.playerFields, tc.teamFields, tc.matchFields)
			var decoded Match
			if err := json.Unmarshal([]byte(body), &decoded); !errors.Is(err, ErrMalformedMatch) || errors.Is(err, ErrUnsupportedGameMode) {
				t.Fatalf("expected malformed match for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestOfficialDuelsMatchModeIsolation(t *testing.T) {
	conn := arenasTestDB(t)
	seedArenasTestDefinitions(t, conn)
	arenasTestExec(t, conn, "INSERT INTO official(name, key) VALUES ('Fixture host', 'fixture-official-key')")

	router := gin.New()
	router.POST("/match/:v", requireVersionHandler, officialAuthHandler, recordMatchHandler)
	router.GET("/match/:v", requireVersionHandler, getMatchHandler)
	router.GET("/leaderboard/:v", requireVersionHandler, calcLeaderboardHandler)

	postMatch := func(mode string, kills int, winner bool, bossField string, authorized bool, status int) {
		t.Helper()
		body := fmt.Sprintf(`{"start":"2026-12-05T20:00:00Z","end":"2026-12-05T20:03:00Z",
			"gameMode":%q,"players":{"%d":{"name":"Fixture","team":1,"kills":%d,"deaths":0,"winner":%t}},
			"metrics":{"match_token":"fixture"},"teams":[null,{}]%s}`, mode, arenasTestPlayer, kills, winner, bossField)
		req := httptest.NewRequest(http.MethodPost, "/match/v1", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if authorized {
			req.Header.Set("Authorization", "Bearer fixture-official-key")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("POST %s returned %d, want %d: %s", mode, rec.Code, status, rec.Body.String())
		}
	}
	postMatch("duels", 2, true, "", false, http.StatusUnauthorized)
	postMatch("duels", 2, true, `,"boss":4`, true, http.StatusBadRequest)
	if modes, _, err := statsSummary(t.Context()); err != nil || modes["duels"].Matches != 0 {
		t.Fatalf("unexpected summary before upload: %v, %v", modes, err)
	}
	postMatch("duels", 2, true, "", true, http.StatusCreated)
	if modes, _, err := statsSummary(t.Context()); err != nil || modes["duels"] != (modeCounts{1, 1}) {
		t.Fatalf("summary stale after upload: %v, %v", modes, err)
	}
	if got := arenasTestProgress(t, conn); len(got) != 0 {
		t.Errorf("Duels match advanced achievements from other modes: %v", got)
	}
	postMatch("arenas", 7, false, `,"boss":4`, true, http.StatusCreated)

	get := func(t *testing.T, path string, target any) {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d: %s", path, rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), target); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		mode  string
		kills uint32
		wins  uint32
	}{{"duels", 2, 1}, {"arenas", 7, 0}} {
		t.Run(tc.mode, func(t *testing.T) {
			for _, query := range []string{"?gameMode=" + tc.mode, fmt.Sprintf("?gameMode=%s&id=%d", tc.mode, arenasTestPlayer)} {
				var history []Match
				get(t, "/match/v1"+query, &history)
				if len(history) != 1 || history[0].GameMode != tc.mode || history[0].Players[arenasTestPlayer].Kills != int32(tc.kills) {
					t.Fatalf("unexpected history for %s: %+v", query, history)
				}
			}
			var leaderboard []LeaderboardEntry
			get(t, "/leaderboard/v1?gameMode="+tc.mode, &leaderboard)
			if len(leaderboard) != 1 || leaderboard[0].ID != arenasTestPlayer ||
				leaderboard[0].Stats.Kills != tc.kills || leaderboard[0].Stats.Wins != tc.wins || leaderboard[0].Stats.Games != 1 {
				t.Fatalf("unexpected leaderboard for %s: %+v", tc.mode, leaderboard)
			}
		})
	}
}
