package main

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRewardsBeforeCharacterSync(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `INSERT INTO achievement_def(name,game_mode,target,reward) VALUES ('first','duels',3,10);
 INSERT INTO achievement(name,game_mode,id,progress) VALUES ('first','duels','42',2);
 INSERT INTO official(name,key) VALUES ('host','fixture');
 CREATE TABLE gem(id TEXT PRIMARY KEY, count INTEGER);
 INSERT INTO gem VALUES ('42',5)`)
	if err := prepareStatements(); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Use(requireVersionHandler, func(c *gin.Context) { c.Set("id", uint64(42)) })
	r.POST("/match/:v", officialAuthHandler, recordMatchHandler)
	r.POST("/character/:v", putCharacterHandler)
	r.POST("/progress/:v", progressAchievementHandler)
	r.POST("/claim/:v", claimAchievementHandler)
	post := func(path, body string, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", path+"/v1", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s returned %d %s", path, rec.Code, rec.Body)
		}
	}
	check := func(sql string, want int) {
		t.Helper()
		var got int
		if err := conn.QueryRow(sql).Scan(&got); err != nil || got != want {
			t.Fatalf("%s got %d want %d: %v", sql, got, want, err)
		}
	}
	const report = `{"start":"2026-01-01T10:00:00Z","end":"2026-01-01T10:03:00Z","gameMode":"duels",
 "players":{"42":{"team":1,"reward":3}},"metrics":{},"teams":[null,{}]}`
	const award = `{"gameMode":"duels","name":"first"}`
	const character = `{"gender":0,"clothingStyle":1,"hairStyle":2,"hairColor":3,"skinColor":4,
 "eyeColor":5,"shirtColor":6,"underShirtColor":7,"pantsColor":8,"shoeColor":9}`
	post("/match", report, 201)
	post("/match", report, 200)
	check("SELECT gems FROM pending_gems WHERE id='42'", 3)
	post("/progress", `{"id":"42","achievement":`+award+`,"delta":4294967295}`, 200)
	arenasTestExec(t, conn, `CREATE TRIGGER stop_credit BEFORE UPDATE ON pending_gems BEGIN SELECT raise(ABORT,'busy'); END`)
	post("/claim", award, 500)
	check("SELECT count(claimed) FROM achievement", 0)
	arenasTestExec(t, conn, "DROP TRIGGER stop_credit")
	post("/claim", award, 200)
	post("/claim", award, 400)
	check("SELECT count(*) FROM profile", 0)
	check("SELECT gems FROM pending_gems WHERE id='42'", 13)
	arenasTestExec(t, conn, `CREATE TRIGGER stop_transfer BEFORE DELETE ON pending_gems BEGIN SELECT raise(ABORT,'busy'); END`)
	post("/character", character, 500)
	check("SELECT count(*) FROM profile", 0)
	check("SELECT gems FROM pending_gems WHERE id='42'", 13)
	arenasTestExec(t, conn, "DROP TRIGGER stop_transfer")
	post("/character", character, 204)
	post("/character", character, 204)
	post("/match", report, 200)
	check("SELECT count(*) FROM pending_gems", 0)
	check("SELECT count(*) FROM gem", 0)
	check("SELECT gems FROM profile WHERE id='42'", 18)
}
