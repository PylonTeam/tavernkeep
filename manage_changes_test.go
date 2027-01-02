package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/synctest"

	"resin/tavernkeep/internal/gamehost"
)

type manageFixture struct {
	*webAuthFixture
	admin *http.Cookie
}

func newManageFixture(t *testing.T) manageFixture {
	t.Helper()
	f := newWebAuthFixture(t)
	registerManage(f.adminRoutes.Group("/manage"), f.auth, "")
	arenasTestExec(t, f.db, `INSERT INTO profile VALUES(?,1250,0,0,1,0,0,0,0,0,0,0)`, webPlayerID)
	return manageFixture{f, f.signIn(t, webAdminID)}
}

func (f manageFixture) read(t *testing.T, path string, status int, dest any) {
	t.Helper()
	w := f.request("GET", "/admin/manage"+path, f.admin, webOrigin)
	if w.Code != status || w.Header().Get("Cache-Control") != "private, no-store" ||
		(dest != nil && json.Unmarshal(w.Body.Bytes(), dest) != nil) {
		t.Fatalf("%s: %d %s", path, w.Code, w.Body)
	}
}

func gemPayload(request, expected int, method string, amount int) string {
	return fmt.Sprintf(`{"actor":"%s","requestId":"c7172d99-9ff4-458c-890b-%012d","expected":%d,"method":"%s","amount":%d,"reason":"Reward correction"}`, webAdminID, request, expected, method, amount)
}

func (f manageFixture) post(id, payload string, cookie *http.Cookie, origin string) *httptest.ResponseRecorder {
	form := url.Values{"payload": {payload}}
	r := httptest.NewRequest("POST", apiOrigin+"/admin/manage/players/"+id+"/gems", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	return f.send(r, cookie, origin)
}

func (f manageFixture) apply(t *testing.T, payload string, status int) string {
	t.Helper()
	w := f.post(webPlayerID, payload, f.admin, webOrigin)
	if w.Code != status || w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("got %d, want %d: %s", w.Code, status, w.Body)
	}
	return w.Body.String()
}

func (f manageFixture) check(t *testing.T, balance, changes int) {
	t.Helper()
	var got, count int
	err := f.db.QueryRow("SELECT gems, (SELECT count(*) FROM admin_change) FROM profile WHERE id=?", webPlayerID).Scan(&got, &count)
	if err != nil || got != balance || count != changes {
		t.Fatalf("balance %d, changes %d (want %d, %d), error %v", got, count, balance, changes, err)
	}
}

func TestManageWriteAccessAndValidation(t *testing.T) {
	f := newManageFixture(t)
	player := f.signIn(t, webPlayerID)
	valid := gemPayload(1, 1250, "add", 250)
	for _, tc := range []struct {
		cookie *http.Cookie
		origin string
	}{
		{nil, webOrigin}, {player, webOrigin}, {f.admin, ""}, {f.admin, "https://example.test"},
	} {
		if w := f.post(webPlayerID, valid, tc.cookie, tc.origin); w.Code != 403 {
			t.Fatalf("origin %q: %d", tc.origin, w.Code)
		}
	}
	// The same tab can still hold the old admin's draft after switching accounts.
	if err := os.WriteFile(f.idsFile, []byte(webAdminID+"\n"+webPlayerID), 0600); err != nil {
		t.Fatal(err)
	}
	if w := f.post(webPlayerID, valid, player, webOrigin); w.Code != 403 {
		t.Fatal(w.Code)
	}
	f.apply(t, strings.Replace(valid, webAdminID, webPlayerID, 1), 403)
	for _, payload := range []string{
		`null`, `[]`, valid + `{}`, valid[:len(valid)-1] + `,"extra":1}`,
		valid[:len(valid)-1] + `,"amount":250}`,
		strings.Replace(valid, `"expected":1250,`, "", 1),
		strings.Replace(valid, "expected", "Expected", 1),
		strings.Replace(valid, "1250", "null", 1),
		strings.Replace(valid, "1250", `"1250"`, 1),
		strings.Replace(valid, "1250", "1250.5", 1),
		strings.Replace(valid, "1250", "9223372036854775808", 1),
		strings.Replace(valid, "c7172d99", "invalid", 1),
		strings.Replace(valid, "Reward correction", "  ", 1),
		strings.Replace(valid, "Reward correction", `abc\u0000`, 1),
		strings.Replace(valid, "Reward correction", strings.Repeat("x", 161), 1),
		strings.Replace(valid, "Reward correction", strings.Repeat("x", 17000), 1),
	} {
		f.apply(t, payload, 400)
	}
	for _, form := range []url.Values{{"payload": {valid, valid}}, {"payload": {valid}, "x": {"1"}}} {
		r := httptest.NewRequest("POST", apiOrigin+"/admin/manage/players/"+webPlayerID+"/gems", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if w := f.send(r, f.admin, webOrigin); w.Code != 400 {
			t.Fatal(w.Code)
		}
	}
	if w := f.request("POST", "/admin/manage/players/"+webPlayerID+"/gems", f.admin, webOrigin); w.Code != 415 {
		t.Fatal(w.Code)
	}
	if err := os.WriteFile(f.idsFile, []byte(webPlayerID), 0600); err != nil {
		t.Fatal(err)
	}
	f.apply(t, valid, 403)
	f.check(t, 1250, 0)
}

func TestManageConcurrentDuplicateAndLostResponse(t *testing.T) {
	f := newManageFixture(t)
	valid := gemPayload(1, 1250, "add", 250)
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { responses <- f.post(webPlayerID, valid, f.admin, webOrigin) }()
	}
	first, second := <-responses, <-responses
	if first.Code != 200 || second.Code != 200 || first.Body.String() != second.Body.String() {
		t.Fatalf("first %d %s, second %d %s", first.Code, first.Body, second.Code, second.Body)
	}
	var event manageEvent
	if err := json.Unmarshal(first.Body.Bytes(), &event); err != nil || event.Actor != webAdminID || event.Target != webPlayerID || event.Action != "Gems" || event.At <= 0 ||
		event.Reason != "Reward correction" || string(event.Before) != `{"gems":1250}` || string(event.After) != `{"gems":1500}` {
		t.Fatal(first.Body)
	}
	f.check(t, 1500, 1)
	// A later purchase must not cause a retry to reapply or return a stale error.
	arenasTestExec(t, f.db, "UPDATE profile SET gems=1400")
	if got := f.apply(t, " "+valid, 200); got != first.Body.String() {
		t.Fatal(got)
	}
	f.apply(t, gemPayload(1, 1250, "add", 249), 409)
	f.apply(t, strings.Replace(valid, "Reward correction", "Another reason", 1), 409)
	if w := f.post(webAdminID, valid, f.admin, webOrigin); w.Code != 409 {
		t.Fatal(w.Code)
	}
	f.check(t, 1400, 1)
}

func TestManageFailedAuditAndCancellation(t *testing.T) {
	f := newManageFixture(t)
	arenasTestExec(t, f.db, `CREATE TRIGGER reject_change BEFORE INSERT ON admin_change BEGIN SELECT raise(ABORT,'private audit failure'); END`)
	body := f.apply(t, gemPayload(1, 1250, "add", 250), 500)
	if strings.Contains(body, "private audit") {
		t.Fatal(body)
	}
	f.check(t, 1250, 0)
	arenasTestExec(t, f.db, "DROP TRIGGER reject_change")
	m := manager{db: f.db}
	req := changeRequest{actor: webAdminID, requestID: "cancel"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := m.commitChange(ctx, &req, "Gems", webPlayerID, func(tx *sql.Tx) (any, any, error) {
		_, err := tx.Exec("UPDATE profile SET gems=0")
		cancel()
		return 1250, 0, err
	})
	if err == nil {
		t.Fatal("canceled change committed")
	}
	f.check(t, 1250, 0)
	f.apply(t, gemPayload(1, 1250, "add", 250), 200)
	f.check(t, 1500, 1)
}

func TestManageActivityTimedOutGrant(t *testing.T) {
	f := newManageFixture(t)
	officialAuthTestDatabase(t)
	const action = "player.admin.grant"
	const target = "adventure-1/" + webPlayerID
	synctest.Test(t, func(t *testing.T) {
		registerServerCommands(f.router, f.adminRoutes, f.auth, &communityHost{lookup: localGameAddresses})
		form := url.Values{
			"id": {"adventure-1"}, "action": {action},
			"payload": {`{"steamId":"` + webPlayerID + `","connection":"0123456789ABCDEF0123456789ABCDEF"}`},
		}
		req := httptest.NewRequest("POST", apiOrigin+"/admin/command", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		reply := make(chan *httptest.ResponseRecorder, 1)
		go func() { reply <- f.send(req, f.admin, webOrigin) }()

		// Take the grant but omit the worker's reply. The game could have
		// applied the change before the browser received its timeout.
		poll := httptest.NewRequest("POST", apiOrigin+"/official/command?port=7777", nil)
		poll.RemoteAddr = "127.0.0.1:8123"
		poll.Header.Set("Authorization", "Bearer "+testLogKey)
		var cmd serverCommand
		if w := f.send(poll, nil, ""); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &cmd) != nil || cmd.Action != action {
			t.Fatalf("worker received %d %s", w.Code, w.Body)
		}
		if w := <-reply; w.Code != http.StatusGatewayTimeout {
			t.Fatalf("grant returned %d %s", w.Code, w.Body)
		}
	})
	var page struct{ Events []manageEvent }
	f.read(t, "/activity?action="+action+"&target="+url.QueryEscape(target), 200, &page)
	if len(page.Events) != 1 || page.Events[0].Target != target || page.Events[0].Result != "unconfirmed" {
		t.Fatalf("timed-out grant: %+v", page.Events)
	}
}

func TestManageActivityRedactsUnknownResults(t *testing.T) {
	f := newManageFixture(t)
	arenasTestExec(t, f.db, `INSERT INTO admin_events(at,actor,action,target,result)
		VALUES(1000,'alice','inventory.edit','server-1','private worker error')`)
	var page struct{ Events []manageEvent }
	f.read(t, "/activity", 200, &page)
	if len(page.Events) != 1 || page.Events[0].Result != "failed" {
		t.Fatalf("unexpected result: %+v", page.Events)
	}
}

func TestManageActivity(t *testing.T) {
	f := newManageFixture(t)
	arenasTestExec(t, f.db, `INSERT INTO match_player(match_id,id,name,team,kills,deaths,winner) VALUES(1,?,'Aster',0,0,0,0)`, webPlayerID)
	f.apply(t, gemPayload(1, 1250, "add", 250), 200)
	f.apply(t, gemPayload(2, 1500, "remove", 10), 200)
	arenasTestExec(t, f.db, `UPDATE admin_change SET at=1000;
		INSERT INTO admin_events(at,actor,action,target,result) VALUES(1000,'alice','inventory.edit','server-1','accepted'),(999,'bob','stop','server-2','failed')`)
	type activityPage struct {
		Events     []manageEvent
		NextCursor string
	}
	var all activityPage
	f.read(t, "/activity", 200, &all)
	if len(all.Events) != 4 || all.NextCursor != "" || all.Events[0].ID != "change-2" || all.Events[0].TargetName != "Aster" ||
		string(all.Events[0].After) != `{"gems":1490}` || all.Events[2].Result != "accepted" || all.Events[3].Result != "failed" ||
		all.Events[2].Before != nil || all.Events[2].After != nil || all.Events[2].Reason != "" {
		t.Fatalf("%+v", all)
	}
	cursor := ""
	for i, want := range all.Events {
		var page activityPage
		f.read(t, "/activity?limit=1&cursor="+url.QueryEscape(cursor), 200, &page)
		if len(page.Events) != 1 || page.Events[0].ID != want.ID || (page.NextCursor == "") != (i == 3) {
			t.Fatalf("page %d: %+v", i, page)
		}
		cursor = page.NextCursor
	}
	for query, want := range map[string]int{"q=aSTer": 2, "q=Gems": 2, "action=Gems&target=" + webPlayerID: 2, "actor=alice": 1, "target=server-1": 1, "q=stOP": 1, "q=Reward": 0, "target=server-1&actor=bob": 0} {
		var page activityPage
		f.read(t, "/activity?"+query, 200, &page)
		if page.Events == nil || len(page.Events) != want {
			t.Fatalf("%s: %+v", query, page)
		}
	}
	for _, q := range []string{"cursor=0:2:1", "cursor=1:1:0", "cursor=1000:1:1junk", "limit=101", "target=a&target=b"} {
		f.read(t, "/activity?"+q, 400, nil)
	}
	var deployment gamehost.Deployment
	if err := f.auth.history(t.Context(), &deployment); err != nil || len(deployment.History) != 2 {
		t.Fatalf("%v: %+v", err, deployment.History)
	}
}
