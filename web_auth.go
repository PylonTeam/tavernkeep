package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	webOrigin           = "https://emyhrberg.github.io"
	webHome             = webOrigin + "/PylonWebsite/"
	apiOrigin           = "https://api.tpvpa.terraria.sh"
	steamOpenIDEndpoint = "https://steamcommunity.com/openid/login"
	openIDNamespace     = "http://specs.openid.net/auth/2.0"
	loginCookie         = "__Host-tavernkeep-login"
	sessionCookie       = "__Host-tavernkeep-session"
	loginTTL            = 10 * time.Minute
	sessionTTL          = 30 * 24 * time.Hour
)

var steamClaimedID = regexp.MustCompile(`^https://steamcommunity\.com/openid/id/(\d{17})$`)

type webAuth struct {
	db       *sql.DB
	idsFile  string
	endpoint string
	pending  sync.Map // One-use challenges for sign-ins still at Steam.
}

func newWebAuth(database *sql.DB, idsFile string) *webAuth {
	return &webAuth{db: database, idsFile: idsFile, endpoint: steamOpenIDEndpoint}
}

func (a *webAuth) register(r *gin.Engine) {
	auth := r.Group("/auth", webCredentials, func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Header("Referrer-Policy", "no-referrer")
	})
	auth.POST("/login", a.login)
	auth.POST("/callback", a.callback)
	auth.GET("/session", a.session)
	auth.POST("/logout", a.logout)
}

// Only the website may make credentialed cross-origin requests. Require an
// explicit matching Origin for writes, including a plain form POST.
func webCredentials(c *gin.Context) {
	origin := c.GetHeader("Origin")
	if origin != webOrigin && (origin != "" || c.Request.Method != http.MethodGet) {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	c.Header("Access-Control-Allow-Origin", webOrigin)
	c.Header("Access-Control-Allow-Credentials", "true")
}

func setWebCookie(c *gin.Context, name, value string, maxAge int) {
	// Every auth request starts on Pages, so the browser uses the same
	// top-level site partition before and after the trip to Steam.
	http.SetCookie(c.Writer, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: maxAge,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteNoneMode, Partitioned: true,
	})
}

func webReturnTo(state string) string {
	return webHome + "?state=" + state
}

func (a *webAuth) login(c *gin.Context) {
	// Only the challenge goes into the redirect URL. The secret stays in the browser.
	secret := rand.Text()
	state := fmt.Sprintf("%x", sha256.Sum256([]byte(secret)))
	a.pending.Store(state, true)
	time.AfterFunc(loginTTL, func() { a.pending.Delete(state) })
	setWebCookie(c, loginCookie, secret, int(loginTTL.Seconds()))

	const identifierSelect = openIDNamespace + "/identifier_select"
	q := url.Values{
		"openid.ns":         {openIDNamespace},
		"openid.mode":       {"checkid_setup"},
		"openid.return_to":  {webReturnTo(state)},
		"openid.realm":      {webHome},
		"openid.identity":   {identifierSelect},
		"openid.claimed_id": {identifierSelect},
	}
	c.JSON(http.StatusOK, gin.H{"url": steamOpenIDEndpoint + "?" + q.Encode()})
}

func (a *webAuth) callback(c *gin.Context) {
	if c.ContentType() != "application/x-www-form-urlencoded" {
		c.AbortWithStatus(http.StatusUnsupportedMediaType)
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10)
	if err := c.Request.ParseForm(); err != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	q := c.Request.PostForm
	secret, _ := c.Cookie(loginCookie)
	state := fmt.Sprintf("%x", sha256.Sum256([]byte(secret)))
	if secret == "" || len(q["state"]) != 1 || q.Get("state") != state {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	setWebCookie(c, loginCookie, "", -1)
	if _, ok := a.pending.LoadAndDelete(state); !ok {
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}
	if q.Get("openid.mode") == "cancel" {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	id, err := a.verify(c.Request.Context(), q, state)
	if err != nil {
		log.Printf("Steam sign-in failed: %v", err)
		c.AbortWithStatus(http.StatusUnauthorized)
		return
	}

	token := rand.Text()
	old, _ := c.Cookie(sessionCookie)
	if err := a.createSession(c.Request.Context(), id, token, old); err != nil {
		log.Printf("Failed to save web session: %v", err)
		abortStatusError(c, http.StatusServiceUnavailable, ErrDatabase)
		return
	}
	setWebCookie(c, sessionCookie, token, int(sessionTTL.Seconds()))
	c.Status(http.StatusNoContent)
}

// Steam confirms the assertion directly. Never take a claimed ID from the website.
func (a *webAuth) verify(ctx context.Context, q url.Values, state string) (string, error) {
	form := url.Values{}
	for key, values := range q {
		if !strings.HasPrefix(key, "openid.") {
			continue
		}
		if len(values) != 1 {
			return "", errors.New("repeated OpenID parameter")
		}
		form.Set(key, values[0])
	}
	claimed := steamClaimedID.FindStringSubmatch(form.Get("openid.claimed_id"))
	if claimed == nil || form.Get("openid.mode") != "id_res" ||
		form.Get("openid.ns") != openIDNamespace ||
		form.Get("openid.identity") != form.Get("openid.claimed_id") ||
		form.Get("openid.op_endpoint") != steamOpenIDEndpoint ||
		form.Get("openid.return_to") != webReturnTo(state) {
		return "", errors.New("unexpected OpenID response")
	}
	signed := strings.Split(form.Get("openid.signed"), ",")
	for _, field := range []string{"op_endpoint", "claimed_id", "identity", "return_to", "response_nonce", "assoc_handle"} {
		if form.Get("openid."+field) == "" || !slices.Contains(signed, field) {
			return "", fmt.Errorf("missing or unsigned %s", field)
		}
	}
	form.Set("openid.mode", "check_authentication")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 4096))
	if err != nil {
		return "", err
	}
	if res.StatusCode != http.StatusOK || !slices.Contains(strings.Split(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n"), "is_valid:true") {
		return "", errors.New("rejected by Steam")
	}
	return claimed[1], nil
}

func tokenHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// Replace only this browser's session. Other devices keep their original expiry.
func (a *webAuth) createSession(ctx context.Context, id, token, old string) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM web_sessions WHERE expires_at <= unixepoch() OR token_hash = ?", tokenHash(old)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO web_sessions (token_hash, steam_id, expires_at)
		VALUES (?, ?, unixepoch() + ?)`, tokenHash(token), id, int(sessionTTL.Seconds())); err != nil {
		return err
	}
	return tx.Commit()
}

// Read the file on each check so edits take effect even for existing sessions.
func (a *webAuth) isAdmin(id string) bool {
	return listedSteamID(a.idsFile, id)
}

func listedSteamID(path, id string) bool {
	if id == "" {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("Failed to read Steam ID list: %v", err)
		}
		return false
	}
	for line := range strings.Lines(strings.TrimPrefix(string(data), "\uFEFF")) {
		entry, _, _ := strings.Cut(line, "#")
		if strings.TrimSpace(entry) == id {
			return true
		}
	}
	return false
}

type webSession struct {
	SteamID *string `json:"steamId"`
	Role    string  `json:"role"`
}

func (a *webAuth) current(c *gin.Context) webSession {
	s := webSession{Role: "player"}
	token, _ := c.Cookie(sessionCookie)
	if token == "" {
		return s
	}
	var id string
	err := a.db.QueryRowContext(c.Request.Context(), `SELECT steam_id FROM web_sessions
		WHERE token_hash = ? AND expires_at > unixepoch()`, tokenHash(token)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		if !c.Writer.Written() {
			setWebCookie(c, sessionCookie, "", -1)
		}
		return s
	}
	if err != nil {
		if !c.Writer.Written() {
			abortStatusError(c, http.StatusServiceUnavailable, ErrDatabase)
		}
		return s
	}
	s.SteamID = &id
	if a.isAdmin(id) {
		s.Role = "admin"
	}
	return s
}

func (a *webAuth) session(c *gin.Context) {
	s := a.current(c)
	if !c.IsAborted() {
		c.JSON(http.StatusOK, s)
	}
}

func privateHeaders(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	c.Header("X-Content-Type-Options", "nosniff")
}

// Set the headers before checking the session so refusals are private too.
func (a *webAuth) privateAdmin(r *gin.Engine) *gin.RouterGroup {
	return r.Group("/admin", privateHeaders, a.requireAdmin)
}

func (a *webAuth) requireAdmin(c *gin.Context) {
	webCredentials(c)
	if c.IsAborted() {
		return
	}
	s := a.current(c)
	if c.IsAborted() {
		return
	}
	if s.Role != "admin" || s.SteamID == nil {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	c.Set("webAdmin", *s.SteamID)
}

func (a *webAuth) logout(c *gin.Context) {
	if token, _ := c.Cookie(sessionCookie); token != "" {
		if _, err := a.db.ExecContext(c.Request.Context(), "DELETE FROM web_sessions WHERE token_hash = ?", tokenHash(token)); err != nil {
			abortStatusError(c, http.StatusServiceUnavailable, ErrDatabase)
			return
		}
	}
	setWebCookie(c, sessionCookie, "", -1)
	setWebCookie(c, loginCookie, "", -1)
	c.Status(http.StatusNoContent)
}
