package main

import (
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestGamePurchasesAndRewards(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, `
		CREATE TABLE gem(id TEXT PRIMARY KEY, count INTEGER);
		INSERT INTO gem VALUES ('42',5);
		INSERT INTO achievement_def(name,game_mode,target,reward) VALUES ('first','duels',2,10);
		INSERT INTO product(prototype,name,price,achieve_game_mode,achieve_name,available)
			VALUES ('hat','crown',12,'duels','first',1);
	`)
	if err := prepareStatements(); err != nil {
		t.Fatal(err)
	}
	r := gin.New()
	r.Use(requireVersionHandler, func(c *gin.Context) { c.Set("id", uint64(42)) })
	r.GET("/shop/:v", listProductsHandler)
	r.POST("/buy/:v", purchaseProductHandler)
	r.GET("/inventory/:v", getInventoryHandler)
	r.GET("/profile/:v", getProfileHandler)
	r.POST("/character/:v", putCharacterHandler)
	r.POST("/equip/:v", equipItemHandler)
	r.GET("/achievements/:v", getAchievementsHandler)
	r.POST("/progress/:v", progressAchievementHandler)
	r.POST("/claim/:v", claimAchievementHandler)
	call := func(path, body string, status int, contains string) {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != status || !strings.Contains(w.Body.String(), contains) {
			t.Fatalf("%s returned %d %q, want %d containing %q", path, w.Code, w.Body, status, contains)
		}
	}
	const item = `{"prototype":"hat","name":"crown"}`
	const award = `{"gameMode":"duels","name":"first"}`
	const character = `{"gender":0,"clothingStyle":1,"hairStyle":2,"hairColor":3,"skinColor":4,
		"eyeColor":5,"shirtColor":6,"underShirtColor":7,"pantsColor":8,"shoeColor":9}`
	call("/character/v1", character, 204, "")
	call("/character/v1", character, 204, "")
	call("/profile/v1?id=42", "", 200, `"gems":5`)
	call("/profile/v1?id=42", "", 200, `"shoeColor":9`)
	call("/shop/v2", "", 400, ErrVersion.Error())
	call("/shop/v1?prototype=hat", "", 200, `"achievement":{"name":"first","gameMode":"duels"}`)
	call("/inventory/v1", "", 200, "[]")
	call("/buy/v1", item, 403, ErrProductRequiresAchievement.Error())
	call("/progress/v1", `{"id":"42","achievement":`+award+`}`, 200, `"progress":2`)
	call("/claim/v1", award, 200, `"reward":10`)
	call("/claim/v1", award, 400, "")
	call("/achievements/v1?gameMode=duels", "", 200, `"claimedAt":`)
	call("/buy/v1", item, 201, `"purchasePrice":12`)
	call("/buy/v1", item, 409, ErrProductAlreadyOwned.Error())
	call("/inventory/v1", "", 200, `"name":"crown"`)
	call("/equip/v1", item, 204, "")
	call("/profile/v1?id=42", "", 200, `"equipment":{"hat":"crown"}`)
	arenasTestExec(t, conn, `INSERT INTO item(prototype,name,owner)
		VALUES ('hat','cap','43'), ('badge','star','42')`)
	for _, name := range []string{"cap", "star", "unknown", ""} {
		call("/equip/v1", `{"prototype":"hat","name":"`+name+`"}`, 404, ErrItemNotOwned.Error())
		call("/profile/v1?id=42", "", 200, `"equipment":{"hat":"crown"}`)
	}
	call("/equip/v1", `{"prototype":"hat","name":null}`, 204, "")
	call("/profile/v1?id=42", "", 200, `"equipment":{}`)
	call("/equip/v1", item, 204, "")
	call("/equip/v1", `{"prototype":"hat"}`, 204, "")
	call("/profile/v1?id=42", "", 200, `"equipment":{}`)
	call("/profile/v1?id=42", "", 200, `"gems":3`)
}

func TestGameDatabaseErrors(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, "DROP TABLE profile; DROP TABLE product; DROP TABLE achievement_def; DROP TABLE accolade; DROP TABLE official_host")
	for _, tc := range []struct {
		handler gin.HandlerFunc
		table   string
	}{
		{getProfileHandler, "profile"},
		{listProductsHandler, "product"},
		{getAccoladesHandler, "accolade"},
		{progressAchievementHandler, "achievement_def"},
		{officialAuthHandler, "official_host"},
	} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/?id=42", strings.NewReader(`{"id":"42","achievement":{"name":"first","gameMode":"duels"}}`))
		c.Request.Header.Set("Authorization", "Bearer fixture")
		tc.handler(c)
		if w.Code != 500 || w.Body.String() != `{"errorText":"database issue"}` || !c.IsAborted() ||
			len(c.Errors) != 1 || !errors.Is(c.Errors[0], ErrDatabase) || !strings.Contains(c.Errors.String(), "no such table: "+tc.table) {
			t.Errorf("%s: unexpected response %d %q or logged errors %v", tc.table, w.Code, w.Body, c.Errors)
		}
	}
}

func TestGameAPIVersions(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("TAVERNKEEP_HOST_SOCKET", "")
	history, err := newPopulationHistory(arenasTestDB(t))
	if err != nil {
		t.Fatal(err)
	}
	r := newRouter(t.Context(), &serverBrowser{population: history})
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/shop/invalid", 404},
		{"GET", "/shop/v0", 404},
		{"GET", "/shop/v01", 400},
		{"GET", "/shop/v1junk", 400},
		{"GET", "/match/v2", 400},
		{"POST", "/match/v2junk", 400},
		{"GET", "/achievements/v2", 400},
		{"POST", "/achievements/v2", 400},
		{"POST", "/achievements/claim/v2", 400},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.status || !strings.Contains(w.Body.String(), ErrVersion.Error()) {
			t.Errorf("%s %s returned %d %q, want %d version error", tc.method, tc.path, w.Code, w.Body, tc.status)
		}
	}
}

func TestGameAccoladeOwners(t *testing.T) {
	conn := arenasTestDB(t)
	r := gin.New()
	r.GET("/accolades/:v", requireVersionHandler, getAccoladesHandler)
	check := func(query string, status int, body string) {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/accolades/v1"+query, nil))
		if w.Code != status || w.Body.String() != body {
			t.Errorf("%q returned %d %q, want %d %q", query, w.Code, w.Body, status, body)
		}
	}
	check("", 200, "{}")
	check("?owners=all", 200, "{}")
	arenasTestExec(t, conn, `INSERT INTO accolade(name,owner) VALUES ('gold','17'),('silver','42'),('gold','42')`)
	check("", 200, `{"gold":"17","silver":"42"}`)
	check("?owners=all", 200, `{"gold":["17","42"],"silver":["42"]}`)
	for _, q := range []string{"?owners=", "?owners=no", "?owners=all&owners=all", "?owners=%XX"} {
		check(q, 400, `{"errorText":"malformed query"}`)
	}
}
