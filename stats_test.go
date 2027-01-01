package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestPublicStatsMatchTheRecordedLists(t *testing.T) {
	conn := arenasTestDB(t)
	router := gin.New()
	router.GET("/stats/:v/summary", corsPublic, requireVersionHandler, statsSummaryHandler)
	router.GET("/leaderboard/:v", corsPublic, requireVersionHandler, calcLeaderboardHandler)
	router.GET("/match/:v", corsPublic, requireVersionHandler, getMatchHandler)
	read := func(path string, target any) {
		t.Helper()
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK || w.Header().Get("Access-Control-Allow-Origin") != "https://emyhrberg.github.io" {
			t.Fatalf("GET %s: %d %v %s", path, w.Code, w.Header(), w.Body)
		}
		if err := json.Unmarshal(w.Body.Bytes(), target); err != nil {
			t.Fatal(err)
		}
	}
	var summary struct {
		Modes map[string]modeCounts `json:"modes"`
	}
	read("/stats/v1/summary", &summary)
	if !maps.Equal(summary.Modes, map[string]modeCounts{"pvpa": {}, "arenas": {}, "ctg": {}, "duels": {}}) {
		t.Fatalf("expected all tracked modes with zero totals: %v", summary.Modes)
	}

	// Repeated players can use different names. Multiple players can use the
	// same name. Neither should affect the distinct Steam ID counts.
	arenasTestExec(t, conn, `INSERT INTO match(id, start, end, game_mode, official_identity_subject, official_identity_fingerprint)
		VALUES (1,1,2,'pvpa','a','b'), (2,3,4,'pvpa','a','b'), (3,5,6,'arenas','a','b'), (4,7,8,'ctg','a','b');
		INSERT INTO match_player(match_id, id, name, team, kills, deaths, winner) VALUES
		(1,11,'Bob',1,5,0,1), (1,22,'Bob',2,0,5,0), (2,11,'Changed',1,3,1,1),
		(3,22,'Bob',1,1,0,1), (4,33,'Gem',1,1,0,1), (99,44,'Orphan',1,1,0,1);`)
	read("/stats/v1/summary", &summary)
	if summary.Modes["pvpa"].Matches != 0 {
		t.Fatal("second request reloaded a fresh summary")
	}
	invalidateStatsSummary()
	read("/stats/v1/summary", &summary)
	want := map[string]modeCounts{"pvpa": {2, 2}, "arenas": {1, 1}, "ctg": {1, 1}, "duels": {}}
	if !maps.Equal(summary.Modes, want) {
		t.Fatalf("got %v, want %v", summary.Modes, want)
	}

	old := steamAvatars
	steamAvatars = newAvatarCache("test")
	t.Cleanup(func() { steamAvatars = old })
	const avatar = "https://avatars.steamstatic.com/22_medium.jpg"
	steamAvatars.entries[22] = avatarEntry{avatar, time.Now().Add(time.Hour)}
	checkAvatar := func(id uint64, got string) {
		t.Helper()
		if (id == 22 && got != avatar) || (id != 22 && got != "") {
			t.Errorf("unexpected avatar %q for player %d", got, id)
		}
	}
	for mode, counts := range want {
		var players []LeaderboardEntry
		read("/leaderboard/v1?gameMode="+mode, &players)
		// Read wire JSON directly. Match.UnmarshalJSON deliberately discards
		// avatar URLs submitted by official hosts.
		var matches []struct{ Players map[uint64]Player }
		read("/match/v1?gameMode="+mode, &matches)
		if int64(len(players)) != counts.Players || int64(len(matches)) != counts.Matches {
			t.Errorf("summary mismatch for %s", mode)
		}
		for _, player := range players {
			checkAvatar(player.ID, player.AvatarURL)
		}
		for _, match := range matches {
			for id, player := range match.Players {
				checkAvatar(id, player.AvatarURL)
			}
		}
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/stats/v2/summary", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unsupported version returned %d", w.Code)
	}
}

func TestMatchIgnoresSubmittedAvatar(t *testing.T) {
	body := fmt.Sprintf(`{"gameMode":"duels","players":{"%d":{"avatarUrl":"https://example.com/image"}},"teams":[null,{}]}`, arenasTestPlayer)
	var m Match
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	if m.Players[arenasTestPlayer].AvatarURL != "" {
		t.Fatal("match accepted an externally supplied avatar")
	}
}

func TestLeaderboardItemSelection(t *testing.T) {
	r := publicReadFixture(t)
	get := func(query string) []LeaderboardEntry {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/leaderboard/v1?"+query, nil))
		var entries []LeaderboardEntry
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &entries) != nil || len(entries) != 108 {
			t.Fatalf("leaderboard %q: HTTP %d (%d players)", query, w.Code, len(entries))
		}
		return entries
	}
	for _, scope := range []string{"", "gameMode=pvpa&"} {
		full := get(scope + "compact=false")
		if len(full[0].Stats.ItemStats["damage_dealt"]) == 0 || full[0].Stats.Stats["damage_dealt"] == 0 || full[0].Stats.TeamPointsTotal == 0 {
			t.Fatal("missing damage, team points or item breakdown")
		}
		for _, q := range []string{"compact=true", "itemsFor=18446744073709551615", fmt.Sprintf("itemsFor=%d", full[0].ID)} {
			got := get(scope + q)
			for i, entry := range full {
				if q != fmt.Sprintf("itemsFor=%d", entry.ID) {
					entry.Stats.ItemStats = map[string]map[int32]uint64{}
				}
				if !reflect.DeepEqual(got[i], entry) {
					t.Fatalf("rank %d for %s%s: got %+v, want %+v", i, scope, q, got[i], entry)
				}
			}
		}
	}
	for _, q := range []string{"compact=maybe", "itemsFor=", "itemsFor=0", "itemsFor=-1", "itemsFor=18446744073709551616", "itemsFor=abc", "compact=true&itemsFor=1"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/leaderboard/v1?"+q, nil))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("invalid query %q returned HTTP %d", q, w.Code)
		}
	}

	// A compact read must not even access the item table.
	if _, err := db.Exec("DROP TABLE match_player_item_stat"); err != nil {
		t.Fatal(err)
	}
	get("compact=true")
}

func TestFilteredHistoryPreservesOpponentsAndRounds(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `INSERT INTO match(id, start, end, game_mode, official_identity_subject, official_identity_fingerprint)
   VALUES (1,1,2,'pvpa','a','b'), (2,3,4,'ctg','a','b'), (3,5,6,'ctg','a','b');
   INSERT INTO match_player(match_id, id, name, team, kills, deaths, winner) VALUES
   (1,11,'Bob',1,5,0,1), (1,22,'Alice',3,0,5,0), (2,11,'Bob',1,3,1,1),
   (2,33,'Gem',3,1,0,1), (3,33,'Gem',1,1,0,1), (99,11,'Orphan',1,1,0,1);
   INSERT INTO match_player_stat(match_id,id,key,value) VALUES (2,33,'assists',9);
   INSERT INTO match_team(match_id,team) VALUES (1,1),(1,3),(2,1),(2,3),(3,1);
   INSERT INTO match_team_boss(match_id,team,id,first_blood) VALUES(1,1,2,1),(1,1,4,0);
   INSERT INTO match_team_round(match_id,team,"index",gem_captures) VALUES (2,3,3,2),(2,3,0,1);
   INSERT INTO match_player_round(match_id,id,"index",gem_captures) VALUES (2,33,1,3),(2,33,3,5);`)
	id := uint64(11)
	matches, err := loadMatches(t.Context(), nil, &id)
	if err != nil || len(matches) != 2 || matches[0].ID != 1 || matches[1].ID != 2 {
		t.Fatalf("wrong player history: %+v, %v", matches, err)
	}
	if !reflect.DeepEqual(matches[0].Teams[1].Bosses, []int16{4, 2}) || matches[0].Players[22].Name != "Alice" {
		t.Fatal("missing boss kills or opponents")
	}
	mode := "ctg"
	matches, err = loadMatches(t.Context(), &mode, &id)
	if err != nil || len(matches) != 1 || matches[0].ID != 2 {
		t.Fatalf("wrong mode filter: %+v, %v", matches, err)
	}
	m := matches[0]
	if len(m.Teams) != 4 || m.Teams[2] != nil || !reflect.DeepEqual(m.Teams[3].GemCaptures, []uint32{1, 0, 0, 2}) {
		t.Fatalf("incorrect sparse team rounds: %+v", m.Teams)
	}
	if opponent := m.Players[33]; opponent.Stats["assists"] != 9 || !reflect.DeepEqual(opponent.GemCaptures, []uint32{0, 3, 0, 5}) {
		t.Fatalf("incorrect opponent rounds: %+v", opponent)
	}
}

func TestLeaderboardWideTotalsAndLegacyCounts(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `INSERT INTO match(id, start, end, game_mode, official_identity_subject, official_identity_fingerprint)
		VALUES (1,1,2,'pvpa','a','b'),(2,3,4,'pvpa','a','b'),(3,5,6,'pvpa','a','b');
		INSERT INTO match_player(match_id, id, name, team, kills, deaths, winner) VALUES
		(1,11,'Bob',1,2147483647,2147483647,0),(2,11,'Bob',1,2147483647,2147483647,0),
		(3,11,'Bob',1,2,2,0),(1,22,'Legacy',2,-3,-5,0),(2,22,'Legacy',2,1,0,0);
		INSERT INTO match_team(match_id,team,points) VALUES (1,1,2147483647),(2,1,2147483647),(3,1,2);
		INSERT INTO match_player_stat VALUES (1,11,'damage',4294967295),(2,11,'damage',1);
		INSERT INTO match_player_item_stat VALUES (1,11,'damage',7,4294967295),(2,11,'damage',7,1);`)
	id := uint64(11)
	for _, q := range []leaderboardQuery{{}, {Compact: true}, {ItemsFor: &id}} {
		rows, err := loadLeaderboard(t.Context(), q)
		if err != nil || len(rows) != 2 || rows[0].ID != id {
			t.Fatalf("leaderboard: %v, %v", rows, err)
		}
		const want = 1 << 32
		s := rows[0].Stats
		if s.Kills != want || s.Deaths != want || s.TeamPointsTotal != want || s.Stats["damage"] != want ||
			!q.Compact && s.ItemStats["damage"][7] != want {
			t.Fatalf("incorrect totals: %+v", s)
		}
		if legacy := rows[1].Stats; legacy.Kills != 1 || legacy.Deaths != 0 {
			t.Fatalf("legacy counts: %+v", legacy)
		}
	}
}
