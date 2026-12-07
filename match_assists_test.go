package main

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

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
