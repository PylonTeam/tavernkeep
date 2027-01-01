package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestManagePlayers(t *testing.T) {
	f := newManageFixture(t)
	// Verify both production schema variants without adding any game tables at startup.
	var normal managedPlayer
	f.read(t, "/players/"+webPlayerID, 200, &normal)
	if normal.ID != webPlayerID || normal.Gems == nil || *normal.Gems != 1250 || normal.PendingGems != 0 {
		t.Fatal(normal)
	}
	var list struct{ Players []managedPlayer }
	f.read(t, "/players", 200, &list)
	if len(list.Players) != 1 || list.Players[0].ID != webPlayerID {
		t.Fatal(list)
	}
	arenasTestExec(t, f.db, `CREATE TABLE pending_gems(id TEXT PRIMARY KEY, gems INTEGER NOT NULL);
		CREATE TRIGGER credit_pending_gems AFTER INSERT ON profile
		WHEN EXISTS (SELECT 1 FROM pending_gems WHERE id = NEW.id)
		BEGIN
			UPDATE profile SET gems = gems + (SELECT gems FROM pending_gems WHERE id = NEW.id) WHERE id = NEW.id;
			DELETE FROM pending_gems WHERE id = NEW.id;
		END`)
	const pending = "76561198000000003"
	const matchesOnly = "76561202255233023"
	arenasTestExec(t, f.db, `INSERT INTO pending_gems VALUES(?, 80)`, pending)
	arenasTestExec(t, f.db, `INSERT INTO match_player(match_id,id,name,team,kills,deaths,winner) VALUES
		(0,?1,?2,0,0,0,0), (1,?1,'Old %Name',0,0,0,0), (2,?1,'Aster',0,0,0,0),
		(2,?2,'Aster',0,0,0,0), (2,'0','Unknown',0,0,0,0)`, webPlayerID, matchesOnly)
	type playerPage struct {
		Players    []managedPlayer
		NextCursor string
	}
	page := func(q string) playerPage {
		t.Helper()
		var result playerPage
		f.read(t, "/players?"+q, 200, &result)
		if result.Players == nil {
			t.Fatal("expected a JSON array")
		}
		return result
	}
	first := page("limit=2")
	if len(first.Players) != 2 || first.NextCursor != pending || first.Players[0].ID != webPlayerID || first.Players[0].Name != "Aster" ||
		first.Players[0].Gems == nil || *first.Players[0].Gems != 1250 || first.Players[1].ID != pending || first.Players[1].Name != "" ||
		first.Players[1].Gems != nil || first.Players[1].PendingGems != 80 {
		t.Fatalf("%+v", first)
	}
	last := page("limit=2&cursor=" + first.NextCursor)
	if len(last.Players) != 1 || last.NextCursor != "" || last.Players[0].ID != matchesOnly || last.Players[0].Gems != nil || last.Players[0].PendingGems != 0 {
		t.Fatalf("%+v", last)
	}
	for search, want := range map[string]int{"aSTeR": 2, "old": 1, "%25": 1, webPlayerID: 1, matchesOnly: 1, pending: 1, pending[:16]: 0, "missing": 0} {
		if got := page("q=" + search); len(got.Players) != want {
			t.Fatalf("search %s: %+v", search, got)
		}
	}
	if got := page("q=" + matchesOnly); got.Players[0].ID != matchesOnly {
		t.Fatal("an alias shadowed the exact account")
	}
	for _, query := range []string{"limit=0", "limit=abc", "cursor=42", "q=x&q=y", "target=x", "q=%ff"} {
		f.read(t, "/players?"+query, 400, nil)
	}
	for _, id := range []string{pending, matchesOnly} {
		var player managedPlayer
		f.read(t, "/players/"+id, 200, &player)
		if player.ID != id || player.Gems != nil {
			t.Fatalf("%+v", player)
		}
		if w := f.post(id, gemPayload(1, 0, "set", 10), f.admin, webOrigin); w.Code != 404 {
			t.Fatal(w.Code, w.Body)
		}
	}
	f.read(t, "/players/123", 400, nil)
	f.read(t, "/players/"+webAdminID, 404, nil)
	f.check(t, 1250, 0)
	// A refused edit must not consume the pending balance or invent a profile.
	arenasTestExec(t, f.db, `INSERT INTO profile VALUES(?,0,0,0,1,0,0,0,0,0,0,0)`, pending)
	var player managedPlayer
	f.read(t, "/players/"+pending, 200, &player)
	if player.Gems == nil || *player.Gems != 80 || player.PendingGems != 0 {
		t.Fatalf("%+v", player)
	}
}

func TestManageGemLimits(t *testing.T) {
	f := newManageFixture(t)
	for _, payload := range []string{
		gemPayload(1, -1, "set", 0), gemPayload(1, 1250, "set", -1), gemPayload(1, 1250, "remove", 1251),
		gemPayload(1, 1250, "add", 0), gemPayload(1, 1250, "set", 1250), gemPayload(1, 1250, "give", 10),
		gemPayload(1, 1250, "set", maxManagedGems+1), gemPayload(1, 1250, "add", maxManagedGems),
	} {
		f.apply(t, payload, 400)
	}
	f.check(t, 1250, 0)
	f.apply(t, gemPayload(1, 1250, "remove", 1250), 200)
	f.check(t, 0, 1)
	f.apply(t, gemPayload(2, 0, "set", maxManagedGems), 200)
	f.check(t, maxManagedGems, 2)
	f.apply(t, gemPayload(3, maxManagedGems, "set", 0), 200)
	f.check(t, 0, 3)
}

// Use real game handlers between review and save. Both writes use the same
// single-connection pool as the manager, and a normal profile read verifies it.
func TestManageGemsAlongsideGameWrites(t *testing.T) {
	f := newManageFixture(t)
	old := db
	db = f.db
	t.Cleanup(func() { closeStatements(); db = old })
	if err := prepareStatements(); err != nil {
		t.Fatal(err)
	}
	arenasTestExec(t, db, `INSERT INTO product(prototype,name,price,available) VALUES('hat','Blue',100,1);
		INSERT INTO achievement_def(name,game_mode,target,reward) VALUES('win','arenas',1,20)`)
	arenasTestExec(t, db, `INSERT INTO achievement(name,game_mode,id,progress) VALUES('win','arenas',?,1)`, webPlayerID)
	auth := func(c *gin.Context) { c.Set("id", uint64(76561198000000002)) }
	f.router.POST("/shop/purchase/:v", requireVersionHandler, auth, purchaseProductHandler)
	f.router.POST("/achievements/claim/:v", requireVersionHandler, auth, claimAchievementHandler)
	f.router.GET("/profile/:v", requireVersionHandler, getProfileHandler)
	game := func(path, payload string, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		if w := f.send(req, nil, ""); w.Code != want {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	game("/shop/purchase/v1", `{"prototype":"hat","name":"Blue"}`, 201)
	if body := f.apply(t, gemPayload(1, 1250, "add", 250), 409); !strings.Contains(body, `"current":{"gems":1150}`) {
		t.Fatal(body)
	}
	f.check(t, 1150, 0)
	arenasTestExec(t, db, "UPDATE profile SET hair_style=42")
	f.apply(t, gemPayload(2, 1150, "add", 250), 200)
	f.check(t, 1400, 1)
	game("/achievements/claim/v1", `{"gameMode":"arenas","name":"win"}`, 200)
	if body := f.apply(t, gemPayload(3, 1400, "set", 750), 409); !strings.Contains(body, `"current":{"gems":1420}`) {
		t.Fatal(body)
	}
	f.check(t, 1420, 1)
	f.apply(t, gemPayload(4, 1420, "remove", 20), 200)
	w := f.request("GET", "/profile/v1?id="+webPlayerID, nil, "")
	var profile struct {
		ID        string
		Gems      int
		Character struct{ HairStyle int }
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &profile) != nil || profile.ID != webPlayerID || profile.Gems != 1400 || profile.Character.HairStyle != 42 {
		t.Fatal(w.Code, w.Body)
	}
}
