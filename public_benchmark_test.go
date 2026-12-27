package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
)

// Synthetic fixture sized to the December 2026 public boards. Run with
// go test -run '^$' -bench BenchmarkPublicReads -benchmem -count 5
func publicReadFixture(tb testing.TB) *gin.Engine {
	tb.Helper()
	conn, err := sql.Open("sqlite3", filepath.Join(tb.TempDir(), "read.db")+"?_txlock=immediate")
	if err != nil {
		tb.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	old := db
	db = conn
	tb.Cleanup(func() { conn.Close(); db = old })
	if _, err := db.Exec(dbSchema); err != nil {
		tb.Fatal(err)
	}
	if err := prepareStatements(); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(closeStatements)

	_, err = db.Exec(`BEGIN;
		WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<355)
		INSERT INTO match(id, start, end, recorded, game_mode, official_identity_subject, official_identity_fingerprint)
		SELECT i,i*60,i*60+32,i*60+33,
			CASE WHEN i<=197 THEN 'pvpa' WHEN i<=344 THEN 'arenas' WHEN i<=346 THEN 'duels' ELSE 'ctg' END,'host','fixture' FROM seq;

		WITH slots(n) AS (VALUES (0),(1),(2),(3),(4),(5),(6),(7))
		INSERT INTO match_player(match_id, id, name, team, kills, deaths, winner, boss_damage)
		SELECT m.id, 76561198100000000+(m.id*7+n)%CASE m.game_mode WHEN 'pvpa' THEN 108 WHEN 'arenas' THEN 27 WHEN 'duels' THEN 2 ELSE 25 END,
			'Player '||n, n%2+1, 3+n, 2+n, n%2, CASE WHEN m.game_mode IN ('pvpa','arenas') THEN 100+n END
		FROM match m, slots
		WHERE n < CASE m.game_mode WHEN 'duels' THEN 2 WHEN 'arenas' THEN 4 ELSE 8 END;

		INSERT INTO match_team(match_id,team,points,boss_damage)
		SELECT m.id,n,CASE WHEN game_mode='pvpa' THEN n*7 END, CASE WHEN game_mode IN ('pvpa','arenas') THEN 400+n END
		FROM match m, (SELECT 1 n UNION SELECT 2);

		INSERT INTO match_team_boss(match_id, team, id, first_blood)
		SELECT id,1,n,0 FROM match, (SELECT 1 n UNION SELECT 3) WHERE game_mode='pvpa';
		WITH stats(k) AS (VALUES ('assists'), ('damage_dealt'), ('damage_taken'), ('jumps'), ('distance'))
		INSERT INTO match_player_stat(match_id,id,key,value) SELECT match_id,id,k,kills+1 FROM match_player,stats;
		WITH items(i) AS (VALUES (1),(2),(3))
		INSERT INTO match_player_item_stat(match_id,id,key,item,value)
		SELECT match_id,id,'damage_dealt',match_id%24+i,kills+i FROM match_player,items;

		WITH rounds(n) AS (VALUES (0),(1),(2))
		INSERT INTO match_player_round(match_id,id,"index",gem_captures)
		SELECT p.match_id,p.id,n,n+1 FROM match_player p JOIN match m ON m.id=p.match_id, rounds WHERE game_mode='ctg';
		WITH rounds(n) AS (VALUES (0),(1),(2))
		INSERT INTO match_team_round(match_id,team,"index",gem_captures)
		SELECT t.match_id,t.team,n,n+t.team FROM match_team t JOIN match m ON m.id=t.match_id, rounds WHERE game_mode='ctg';
		COMMIT;`)
	if err != nil {
		tb.Fatal(err)
	}
	r := gin.New()
	r.GET("/stats/:v/summary", corsPublic, requireVersionHandler, statsSummaryHandler)
	r.GET("/match/:v", corsPublic, requireVersionHandler, getMatchHandler)
	r.GET("/leaderboard/:v", corsPublic, requireVersionHandler, calcLeaderboardHandler)
	return r
}

func BenchmarkPublicReads(b *testing.B) {
	r := publicReadFixture(b)
	for _, tc := range []struct{ name, path string }{
		{"Summary", "/stats/v1/summary"},
		{"Leaderboard", "/leaderboard/v1?gameMode=pvpa"},
		{"Compact", "/leaderboard/v1?gameMode=pvpa&compact=true"},
		{"Profile", "/leaderboard/v1?itemsFor=76561198100000000"},
		{"Matches", "/match/v1?gameMode=pvpa"},
		{"PlayerHistory", "/match/v1?id=76561198100000000"},
		{"CaptureTheGem", "/match/v1?gameMode=ctg"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			req := httptest.NewRequestWithContext(b.Context(), http.MethodGet, tc.path, nil)
			b.ReportAllocs()
			var size int
			for b.Loop() {
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					b.Fatalf("GET %s: %d %s", tc.path, w.Code, w.Body)
				}
				size = w.Body.Len()
			}
			b.ReportMetric(float64(size), "body-bytes/op")
		})
	}
}
