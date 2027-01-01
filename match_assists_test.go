package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestMatchTrackedAssistsRoundTrip(t *testing.T) {
	conn := arenasTestDB(t)
	seedArenasTestDefinitions(t, conn)
	arenasTestExec(t, conn, "INSERT INTO official(name, key) VALUES ('Fixture host', 'fixture-official-key')")
	router := gin.New()
	router.POST("/match/:v", requireVersionHandler, officialAuthHandler, recordMatchHandler)
	router.GET("/match/:v", requireVersionHandler, getMatchHandler)

	const opponent = arenasTestPlayer + 1
	duel := Match{
		GameMode: "duels",
		Players: map[uint64]Player{
			arenasTestPlayer: {Name: "Red", Team: 1, Winner: true, Kills: 1},
			opponent:         {Name: "Blue", Team: 3, Deaths: 1},
		},
		Teams: []*Team{nil, {}, nil, {}},
	}
	arena := Match{
		GameMode: "arenas", Boss: arenasTestPointer(int16(262)),
		Players: map[uint64]Player{
			arenasTestPlayer: {Name: "Red", Team: 1, Winner: true, BossDamage: arenasTestPointer(uint32(525))},
			opponent:         {Name: "Blue", Team: 3, Stats: map[string]uint32{"assists": 2}},
		},
		Teams: []*Team{nil, {BossDamage: arenasTestPointer(uint32(525))}, nil, {}},
	}
	for _, tc := range []struct {
		match Match
		flag  string
		red   map[string]uint32
		blue  map[string]uint32
	}{
		{duel, "", nil, nil},
		{duel, "false", nil, nil},
		{duel, "true", map[string]uint32{"assists": 0}, map[string]uint32{"assists": 0}},
		{arena, "true", map[string]uint32{"assists": 0}, map[string]uint32{"assists": 2}},
	} {
		m := tc.match
		m.Start, m.End = time.Unix(100, 0), time.Unix(160, 0)
		m.Metrics = map[string]string{"match_token": "fixture-" + tc.flag}
		if tc.flag != "" {
			m.Metrics["assists_tracked"] = tc.flag
		}
		body, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/match/v1", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer fixture-official-key")
		post := httptest.NewRecorder()
		router.ServeHTTP(post, request)
		if post.Code != http.StatusCreated {
			t.Fatalf("POST %s returned %d: %s", m.GameMode, post.Code, post.Body.String())
		}

		get := httptest.NewRecorder()
		router.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/match/v1?gameMode="+m.GameMode, nil))
		var matches []Match
		if get.Code != http.StatusOK || json.Unmarshal(get.Body.Bytes(), &matches) != nil || len(matches) == 0 {
			t.Fatalf("GET %s returned %d: %s", m.GameMode, get.Code, get.Body.String())
		}
		last := matches[len(matches)-1]
		red, blue := last.Players[arenasTestPlayer], last.Players[opponent]
		if len(last.Players) != 2 || !maps.Equal(red.Stats, tc.red) || !maps.Equal(blue.Stats, tc.blue) {
			t.Errorf("%s flag %q: got %+v and %+v, want %+v and %+v", m.GameMode, tc.flag, red.Stats, blue.Stats, tc.red, tc.blue)
		}
		if m.GameMode == "arenas" && (red.BossDamage == nil || *red.BossDamage != 525) {
			t.Errorf("missing arena boss damage: %+v", red)
		}
	}
}

func TestMatchSummaryReturnsRecordedAssists(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `
		INSERT INTO match(id, start, end, game_mode, official_identity_subject, official_identity_fingerprint)
		VALUES (1, 1, 2, 'pvpa', 'fixture', 'fixture'),
			(2, 3, 4, 'pvpa', 'fixture', 'fixture'),
			(3, 5, 6, 'pvpa', 'fixture', 'fixture');
		INSERT INTO match_player(match_id, id, name, team, kills, deaths, winner)
		VALUES (1, '76561198000000011', 'First', 1, 0, 0, 0),
			(1, '76561198000000022', 'Second', 1, 0, 0, 0),
			(2, '76561198000000011', 'First', 1, 0, 0, 0),
			(3, '76561198000000011', 'First', 1, 0, 0, 0);
		INSERT INTO match_player_stat(match_id, id, "key", value)
		VALUES (1, '76561198000000011', 'assists', 2),
			(1, '76561198000000011', 'damage_dealt', 100),
			(1, '76561198000000022', 'damage_dealt', 300),
			(2, '76561198000000011', 'assists', 5);`)

	router := gin.New()
	router.GET("/match/:v", requireVersionHandler, getMatchHandler)
	expected := map[int64]map[string]uint32{
		1: {"assists": 2},
		2: {"assists": 5},
		3: nil,
	}
	for _, query := range []string{"?gameMode=pvpa", "?id=76561198000000011"} {
		t.Run(query, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/match/v1"+query, nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET returned %d: %s", rec.Code, rec.Body.String())
			}

			var matches []struct {
				ID      int64             `json:"id"`
				Players map[string]Player `json:"players"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &matches); err != nil {
				t.Fatal(err)
			}
			if len(matches) != len(expected) {
				t.Fatalf("received %d matches, want %d", len(matches), len(expected))
			}
			for _, match := range matches {
				want, known := expected[match.ID]
				first, exists := match.Players["76561198000000011"]
				if !known || !exists || !maps.Equal(first.Stats, want) ||
					(want == nil && first.Stats != nil) {
					t.Errorf("match %d player stats = %v, want %v", match.ID, first.Stats, want)
				}
				if match.ID == 1 {
					second, exists := match.Players["76561198000000022"]
					if !exists || second.Stats != nil {
						t.Errorf("player with no recorded assists should have no stats, got %+v", second)
					}
				}
			}
		})
	}
}
