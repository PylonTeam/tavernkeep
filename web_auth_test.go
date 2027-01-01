package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	webAdminID  = "76561198000000001"
	webPlayerID = "76561198000000002"
)

type webAuthFixture struct {
	db          *sql.DB
	router      *gin.Engine
	auth        *webAuth
	adminRoutes *gin.RouterGroup
	idsFile     string
	endpoint    string
	asked       atomic.Int32
}

func newWebAuthFixture(t *testing.T) *webAuthFixture {
	t.Helper()
	f := &webAuthFixture{idsFile: filepath.Join(t.TempDir(), "admins.txt")}
	if err := os.WriteFile(f.idsFile, []byte("# Admins\r\n"+webAdminID+" # owner\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	steam := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.asked.Add(1)
		if r.Method != "POST" || r.PostFormValue("openid.mode") != "check_authentication" || r.PostFormValue("openid.claimed_id") == "" {
			t.Error("expected a Steam verification POST with the claimed identity")
		}
		if r.PostFormValue("openid.sig") == "signature" {
			io.WriteString(w, "ns:http://specs.openid.net/auth/2.0\nis_valid:true\n")
		} else {
			io.WriteString(w, "ns:http://specs.openid.net/auth/2.0\nis_valid:false\n")
		}
	}))
	t.Cleanup(steam.Close)
	f.endpoint = steam.URL
	f.open(t)
	t.Cleanup(func() { f.db.Close() })
	return f
}

func (f *webAuthFixture) open(t *testing.T) {
	t.Helper()
	conn, err := sql.Open("sqlite3", filepath.Join(filepath.Dir(f.idsFile), "web.db"))
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	if _, err := conn.Exec(dbSchema); err != nil {
		conn.Close()
		t.Fatal(err)
	}
	f.db = conn
	auth := newWebAuth(conn, f.idsFile)
	auth.endpoint = f.endpoint
	f.router = gin.New()
	auth.register(f.router)
	f.auth = auth
	f.adminRoutes = auth.privateAdmin(f.router)
	f.router.GET("/protected", auth.requireAdmin, func(c *gin.Context) { c.Status(http.StatusNoContent) })
}

func (f *webAuthFixture) request(method, path string, cookie *http.Cookie, origin string) *httptest.ResponseRecorder {
	return f.send(httptest.NewRequest(method, apiOrigin+path, nil), cookie, origin)
}

func (f *webAuthFixture) callback(cookie *http.Cookie, form url.Values, origin string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", apiOrigin+"/auth/callback", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	return f.send(r, cookie, origin)
}

func (f *webAuthFixture) send(r *http.Request, cookie *http.Cookie, origin string) *httptest.ResponseRecorder {
	if cookie != nil {
		r.AddCookie(cookie)
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	return w
}

func webCookie(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name && c.MaxAge >= 0 && c.Value != "" {
			return c
		}
	}
	return nil
}

func checkWebHeaders(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Access-Control-Allow-Origin") != "https://emyhrberg.github.io" || w.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatal("expected an uncached credentialed response for PylonWebsite on GitHub Pages")
	}
}

func checkWebCookie(t *testing.T, w *httptest.ResponseRecorder, name string, maxAge int) *http.Cookie {
	t.Helper()
	c := webCookie(w, name)
	if c == nil || !c.Secure || !c.HttpOnly || !c.Partitioned || c.SameSite != http.SameSiteNoneMode || c.Path != "/" || c.Domain != "" || c.MaxAge != maxAge {
		t.Fatalf("expected a secure partitioned %s cookie with Max-Age=%d", name, maxAge)
	}
	return c
}

// Use the login response's actual cookie and return URL, just as a browser would.
func (f *webAuthFixture) start(t *testing.T, id string) (*http.Cookie, url.Values) {
	t.Helper()
	w := f.request("POST", "/auth/login", nil, webOrigin)
	checkWebHeaders(t, w)
	cookie := checkWebCookie(t, w, loginCookie, 600)
	var login map[string]string
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &login) != nil || len(login) != 1 || strings.Contains(w.Body.String(), cookie.Value) {
		t.Fatalf("login must return only the Steam URL, got status %d", w.Code)
	}
	const pagesHome = "https://emyhrberg.github.io/PylonWebsite/"
	location, err := url.Parse(login["url"])
	if err != nil || location.Scheme+"://"+location.Host+location.Path != steamOpenIDEndpoint || location.Query().Get("openid.realm") != pagesHome {
		t.Fatal("expected Steam OpenID with the PylonWebsite realm")
	}
	callback, err := url.Parse(location.Query().Get("openid.return_to"))
	if err != nil || callback.Scheme+"://"+callback.Host+callback.Path != pagesHome || callback.Query().Get("state") == "" {
		t.Fatal("missing or incorrect Steam return URL")
	}
	identity := "https://steamcommunity.com/openid/id/" + id
	return cookie, url.Values{
		"state":                 {callback.Query().Get("state")},
		"openid.ns":             {"http://specs.openid.net/auth/2.0"},
		"openid.mode":           {"id_res"},
		"openid.op_endpoint":    {steamOpenIDEndpoint},
		"openid.claimed_id":     {identity},
		"openid.identity":       {identity},
		"openid.return_to":      {callback.String()},
		"openid.response_nonce": {time.Now().UTC().Format("2006-01-02T15:04:05Z") + rand.Text()},
		"openid.assoc_handle":   {"handle"},
		"openid.signed":         {"signed,op_endpoint,claimed_id,identity,return_to,response_nonce,assoc_handle"},
		"openid.sig":            {"signature"},
	}
}

func (f *webAuthFixture) signIn(t *testing.T, id string) *http.Cookie {
	t.Helper()
	login, q := f.start(t, id)
	before := f.asked.Load()
	w := f.callback(login, q, webOrigin)
	checkWebHeaders(t, w)
	if w.Code != http.StatusNoContent || w.Body.Len() != 0 || f.asked.Load() != before+1 {
		t.Fatalf("sign-in: %d, expected an empty 204 after one Steam verification", w.Code)
	}
	return checkWebCookie(t, w, sessionCookie, 30*86400)
}

// Check what the website displays and what a protected handler actually permits.
func (f *webAuthFixture) check(t *testing.T, cookie *http.Cookie, id any, role string) {
	t.Helper()
	w := f.request("GET", "/auth/session", cookie, webOrigin)
	var session map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &session) != nil {
		t.Fatalf("session: %d %s", w.Code, w.Body)
	}
	if got, ok := session["steamId"]; !ok || got != id || session["role"] != role || len(session) != 2 {
		t.Fatalf("session = %v, want steamId=%v role=%s", session, id, role)
	}
	checkWebHeaders(t, w)
	want := http.StatusForbidden
	if role == "admin" {
		want = http.StatusNoContent
	}
	if got := f.request("GET", "/protected", cookie, webOrigin).Code; got != want {
		t.Fatalf("protected route returned %d for %s, want %d", got, role, want)
	}
}

func TestWebAuthRoles(t *testing.T) {
	f := newWebAuthFixture(t)
	f.check(t, nil, nil, "player")
	f.check(t, &http.Cookie{Name: sessionCookie, Value: webAdminID}, nil, "player")
	player := f.signIn(t, webPlayerID)
	admin := f.signIn(t, webAdminID)
	f.check(t, player, webPlayerID, "player")
	f.check(t, admin, webAdminID, "admin")
	if err := os.WriteFile(f.idsFile, []byte("# "+webAdminID+"\n"+webPlayerID+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.check(t, admin, webAdminID, "player")
	f.check(t, player, webPlayerID, "admin")
	if err := os.Remove(f.idsFile); err != nil {
		t.Fatal(err)
	}
	f.check(t, player, webPlayerID, "player")
}

func TestWebAuthRestartAndExpiry(t *testing.T) {
	f := newWebAuthFixture(t)
	admin := f.signIn(t, webAdminID)
	var stored []byte
	var remaining int
	if err := f.db.QueryRow("SELECT token_hash, expires_at - unixepoch() FROM web_sessions").Scan(&stored, &remaining); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(admin.Value))
	if !bytes.Equal(stored, digest[:]) || remaining < 30*86400-10 || remaining > 30*86400 {
		t.Fatal("expected a token hash and a 30-day server-side expiry")
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	f.open(t)
	f.check(t, admin, webAdminID, "admin")
	if _, err := f.db.Exec("UPDATE web_sessions SET expires_at = unixepoch() - 1"); err != nil {
		t.Fatal(err)
	}
	f.check(t, admin, nil, "player")
	f.signIn(t, webPlayerID)
	var count int
	if err := f.db.QueryRow("SELECT count(*) FROM web_sessions").Scan(&count); err != nil || count != 1 {
		t.Fatalf("expired session left over after sign-in: count=%d, err=%v", count, err)
	}
}

func TestWebAuthOrigins(t *testing.T) {
	f := newWebAuthFixture(t)
	admin := f.signIn(t, webAdminID)
	login, q := f.start(t, webPlayerID)
	for _, origin := range []string{"", "https://other.example", "https://pylon.tpvpa.terraria.sh"} {
		forbidden := func(action string, w *httptest.ResponseRecorder) {
			t.Helper()
			if w.Code != http.StatusForbidden || w.Header().Get("Access-Control-Allow-Origin") != "" || w.Header().Get("Set-Cookie") != "" {
				t.Fatalf("%s from %q: expected 403 without CORS or cookie changes, got %d", action, origin, w.Code)
			}
		}
		forbidden("login", f.request("POST", "/auth/login", nil, origin))
		forbidden("callback", f.callback(login, q, origin))
		forbidden("logout", f.request("POST", "/auth/logout", admin, origin))
		if origin != "" {
			forbidden("session", f.request("GET", "/auth/session", admin, origin))
			forbidden("protected route", f.request("GET", "/protected", admin, origin))
		}
	}
	f.check(t, admin, webAdminID, "admin")
	if w := f.callback(login, q, webOrigin); w.Code != http.StatusNoContent {
		t.Fatal("a foreign request consumed the legitimate login")
	}
}

func TestManageServiceAccess(t *testing.T) {
	f := newWebAuthFixture(t)
	deployers := filepath.Join(t.TempDir(), "deployers.txt")
	registerManage(f.adminRoutes.Group("/manage"), f.auth, deployers)
	admin, player := f.signIn(t, webAdminID), f.signIn(t, webPlayerID)
	read := func(cookie *http.Cookie, origin string, status int, ready, deploy bool) {
		t.Helper()
		w := f.request("GET", "/admin/manage/service", cookie, origin)
		if w.Code != status || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		var data struct {
			Revision                 *string
			DatabaseReady, CanDeploy bool
		}
		if status == 200 && (json.Unmarshal(w.Body.Bytes(), &data) != nil || data.Revision == nil ||
			*data.Revision != runningRevision() || data.DatabaseReady != ready || data.CanDeploy != deploy) {
			t.Fatalf("service response: %s", w.Body)
		}
	}
	t.Setenv("TAVERNKEEP_SERVICE_RELEASES", "")
	read(nil, webOrigin, 403, false, false)
	read(player, webOrigin, 403, false, false)
	read(admin, "https://example.test", 403, false, false)
	read(admin, webOrigin, 200, true, false)
	if err := os.WriteFile(deployers, []byte(webAdminID), 0600); err != nil {
		t.Fatal(err)
	}
	read(admin, webOrigin, 200, true, false)
	t.Setenv("TAVERNKEEP_SERVICE_RELEASES", "1")
	read(admin, webOrigin, 200, true, true)
	if err := os.Remove(deployers); err != nil {
		t.Fatal(err)
	}
	read(admin, webOrigin, 200, true, false)
	arenasTestExec(t, f.db, "DROP TABLE admin_change")
	read(admin, webOrigin, 200, false, false)
	arenasTestExec(t, f.db, "UPDATE web_sessions SET expires_at=0")
	read(admin, webOrigin, 403, false, false)
}

func TestWebAuthLogout(t *testing.T) {
	f := newWebAuthFixture(t)
	admin := f.signIn(t, webAdminID)
	otherDevice := f.signIn(t, webAdminID)
	for _, cookie := range []*http.Cookie{admin, nil} {
		w := f.request("POST", "/auth/logout", cookie, webOrigin)
		checkWebHeaders(t, w)
		if w.Code != http.StatusNoContent {
			t.Fatalf("logout: %d", w.Code)
		}
	}
	f.check(t, admin, nil, "player")
	f.check(t, otherDevice, webAdminID, "admin")
}

func TestWebAuthRejectsInvalidCallbacks(t *testing.T) {
	f := newWebAuthFixture(t)
	reject := func(t *testing.T, login *http.Cookie, q url.Values, want int) {
		t.Helper()
		w := f.callback(login, q, webOrigin)
		checkWebHeaders(t, w)
		if w.Code != want || webCookie(w, sessionCookie) != nil {
			t.Fatalf("callback: %d, want %d without a session cookie", w.Code, want)
		}
	}
	for name, edit := range map[string]func(url.Values){
		"no state":          func(q url.Values) { q.Del("state") },
		"wrong state":       func(q url.Values) { q.Set("state", "other") },
		"wrong endpoint":    func(q url.Values) { q.Set("openid.op_endpoint", "https://other.example/login") },
		"wrong return":      func(q url.Values) { q.Set("openid.return_to", "https://other.example/") },
		"identity mismatch": func(q url.Values) { q.Set("openid.identity", "https://steamcommunity.com/openid/id/"+webPlayerID) },
		"unsigned ID":       func(q url.Values) { q.Set("openid.signed", "op_endpoint,identity,return_to,response_nonce") },
		"repeated ID":       func(q url.Values) { q.Add("openid.claimed_id", q.Get("openid.identity")) },
	} {
		t.Run(name, func(t *testing.T) {
			login, q := f.start(t, webAdminID)
			edit(q)
			before := f.asked.Load()
			reject(t, login, q, http.StatusUnauthorized)
			if f.asked.Load() != before {
				t.Fatal("invalid callback should be rejected before contacting Steam")
			}
		})
	}
	t.Run("Steam rejected", func(t *testing.T) {
		login, q := f.start(t, webAdminID)
		q.Set("openid.sig", "invalid")
		reject(t, login, q, http.StatusUnauthorized)
	})
	t.Run("cancelled", func(t *testing.T) {
		login, q := f.start(t, webAdminID)
		reject(t, login, url.Values{"state": q["state"], "openid.mode": {"cancel"}}, http.StatusBadRequest)
	})
	t.Run("missing cookie", func(t *testing.T) {
		_, q := f.start(t, webAdminID)
		reject(t, nil, q, http.StatusUnauthorized)
	})
	t.Run("wrong content type", func(t *testing.T) {
		login, q := f.start(t, webAdminID)
		r := httptest.NewRequest("POST", apiOrigin+"/auth/callback", strings.NewReader(q.Encode()))
		r.Header.Set("Content-Type", "application/json")
		before := f.asked.Load()
		w := f.send(r, login, webOrigin)
		if w.Code != http.StatusUnsupportedMediaType || webCookie(w, sessionCookie) != nil || f.asked.Load() != before {
			t.Fatalf("callback must only accept form data: %d", w.Code)
		}
	})
	t.Run("query instead of form body", func(t *testing.T) {
		login, q := f.start(t, webAdminID)
		r := httptest.NewRequest("POST", apiOrigin+"/auth/callback?"+q.Encode(), nil)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := f.send(r, login, webOrigin)
		if w.Code != http.StatusUnauthorized || webCookie(w, sessionCookie) != nil {
			t.Fatalf("unexpected callback from query parameters: %d", w.Code)
		}
	})
	t.Run("replayed callback with original cookie", func(t *testing.T) {
		login, q := f.start(t, webAdminID)
		if webCookie(f.callback(login, q, webOrigin), sessionCookie) == nil {
			t.Fatal("first callback must succeed")
		}
		reject(t, login, q, http.StatusUnauthorized)
	})
}
