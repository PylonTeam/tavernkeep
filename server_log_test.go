package main

import (
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	testLogFeed     = "/admin/server-log"
	testLogDownload = "/admin/server-log/download"
	testLogRun      = "1234567890abcdef1234567890abcdef"
	nextLogRun      = "1234567890abcdef1234567890abcdee"
	testLogKey      = "fabricated-test-key"
)

type serverLogFixture struct {
	*webAuthFixture
	admin *http.Cookie
}

func newServerLogFixture(t *testing.T) serverLogFixture {
	t.Helper()
	conn := officialAuthTestDatabase(t)
	if _, err := conn.Exec("INSERT INTO official VALUES ('other host', 'other-test-key')"); err != nil {
		t.Fatal(err)
	}
	f := newWebAuthFixture(t)
	registerServerLogs(f.router, newWebAuth(f.db, f.idsFile))
	return serverLogFixture{f, f.signIn(t, webAdminID)}
}

func (f serverLogFixture) upload(t *testing.T, key, query, data string, want int) {
	t.Helper()
	req := httptest.NewRequest("PUT", apiOrigin+"/live/v1/log?"+query, strings.NewReader(data))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	w := f.send(req, nil, "")
	if w.Code != want {
		t.Fatalf("PUT %s: got %d, want %d", query, w.Code, want)
	}
}

func (f serverLogFixture) put(t *testing.T, port int, run string, offset int, data string) {
	t.Helper()
	q := fmt.Sprintf("port=%d&run=%s&offset=%d&length=%d", port, run, offset, offset+len(data))
	f.upload(t, testLogKey, q, data, http.StatusNoContent)
}

func (f serverLogFixture) get(t *testing.T, target string, want int) *httptest.ResponseRecorder {
	t.Helper()
	w := f.request("GET", target, f.admin, webOrigin)
	if w.Code != want {
		t.Fatalf("%s: got %d, want %d", target, w.Code, want)
	}
	if w.Header().Get("Cache-Control") != "private, no-store" || w.Header().Get("Access-Control-Allow-Origin") != webOrigin || w.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatal("expected a private, uncached response for the credentialed website")
	}
	return w
}

// Keep cursors opaque. A client only ever sends back a value issued by the server.
func (f serverLogFixture) read(t *testing.T, id, cursor, wantText string, wantReset bool) string {
	t.Helper()
	target := testLogFeed + "?id=" + id
	if cursor != "" {
		target += "&cursor=" + url.QueryEscape(cursor)
	}
	w := f.get(t, target, http.StatusOK)
	var page struct {
		Text   *string `json:"text"`
		Cursor string  `json:"cursor"`
		Reset  *bool   `json:"reset"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || page.Text == nil || page.Reset == nil || page.Cursor == "" {
		t.Fatalf("invalid server log page: %v", err)
	}
	if got := strings.ReplaceAll(*page.Text, "\r\n", "\n"); got != wantText || *page.Reset != wantReset {
		t.Fatalf("%s: text=%q reset=%t, want %q reset=%t", id, got, *page.Reset, wantText, wantReset)
	}
	return page.Cursor
}

func TestServerLogRequiresCurrentAdmin(t *testing.T) {
	f := newServerLogFixture(t)
	f.put(t, 7791, testLogRun, 0, "private line\n")
	denied := func(cookie *http.Cookie, origin string) {
		t.Helper()
		for _, route := range []string{testLogFeed, testLogDownload} {
			w := f.request("GET", route+"?id=duels-1", cookie, origin)
			if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "private line") || w.Header().Get("Content-Disposition") != "" {
				t.Fatalf("%s: expected denial without log data, got %d", route, w.Code)
			}
			if origin != webOrigin && w.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Fatal("foreign origin got a CORS grant")
			}
		}
	}
	denied(nil, webOrigin)
	denied(f.signIn(t, webPlayerID), webOrigin)
	denied(f.admin, "https://other.example")
	f.read(t, "duels-1", "", "private line\n", true)
	otherDevice := f.signIn(t, webAdminID)
	if w := f.request("POST", "/auth/logout", otherDevice, webOrigin); w.Code != http.StatusNoContent {
		t.Fatalf("logout: %d", w.Code)
	}
	denied(otherDevice, webOrigin)
	if err := os.WriteFile(f.idsFile, []byte("# removed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	denied(f.admin, webOrigin)
	if err := os.WriteFile(f.idsFile, []byte(webAdminID+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.read(t, "duels-1", "", "private line\n", true)
	if _, err := f.db.Exec("UPDATE web_sessions SET expires_at = unixepoch() - 1"); err != nil {
		t.Fatal(err)
	}
	denied(f.admin, webOrigin)
}

func TestServerLogFollowsCompleteLines(t *testing.T) {
	f := newServerLogFixture(t)
	first := "Ready\r\nCaf\xc3"
	f.put(t, 7791, testLogRun, 0, first)
	cursor := f.read(t, "duels-1", "", "Ready\n", true)
	cursor = f.read(t, "duels-1", cursor, "", false)
	for range 2 { // The first acknowledgement was lost.
		f.put(t, 7791, testLogRun, len(first), "\xa9\r\nNext\n")
	}
	cursor = f.read(t, "duels-1", cursor, "Café\nNext\n", false)
	f.read(t, "duels-1", cursor, "", false)
}

func TestServerLogResetsCursor(t *testing.T) {
	f := newServerLogFixture(t)
	f.put(t, 7791, testLogRun, 0, "First\n")
	f.put(t, 7792, testLogRun, 0, "First\n")
	cursor := f.read(t, "duels-1", "", "First\n", true)
	f.read(t, "duels-2", cursor, "First\n", true)
	f.put(t, 7791, nextLogRun, 0, "Other\n")
	f.read(t, "duels-1", cursor, "Other\n", true)
	f.read(t, "duels-2", "", "First\n", true)
}

func TestServerLogRestart(t *testing.T) {
	f := newServerLogFixture(t)
	q := "port=7791&run=" + testLogRun
	f.upload(t, testLogKey, q+"&offset=4&length=4", "", 409)
	f.upload(t, testLogKey, q+"&offset=0&length=10", "one\n", 204)
	f.get(t, testLogDownload+"?id=duels-1", 404)
	f.upload(t, testLogKey, q+"&offset=5&length=6", "x", 409)
	f.upload(t, testLogKey, q+"&offset=0&length=4", "bad\n", 409)
	f.upload(t, "other-test-key", q+"&offset=4&length=10", "other\n", 403)
	f.put(t, 7791, testLogRun, 4, "three\n")
	f.put(t, 7791, testLogRun, 10, "")
	f.read(t, "duels-1", "", "one\nthree\n", true)
	var log serverLog
	log.run, log.at = testLogRun, time.Now().Add(-logQuiet)
	if log.snapshot().run != "" {
		t.Fatal("inactive log still visible")
	}
	log.expire()
	if log.run != "" {
		t.Fatal("inactive log still retained")
	}
}

func TestServerLogExactDownload(t *testing.T) {
	f := newServerLogFixture(t)
	text := "Café\r\ntoken=example\r\nAuthorization: Bearer example\nParsed launch parameters: -official keyfile -live\n"
	all := text + "partial\xff"
	f.put(t, 7791, testLogRun, 0, all)
	f.read(t, "duels-1", "", strings.ReplaceAll(text, "\r\n", "\n"), true)
	w := f.get(t, testLogDownload+"?id=duels-1", http.StatusOK)
	kind, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
	if err != nil || kind != "attachment" || params["filename"] != "duels-1.log" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatal("expected duels-1.log as a plain text attachment")
	}
	if w.Body.String() != all {
		t.Fatal("download changed the server's bytes")
	}
}

func TestServerLogSnapshotDuringUploads(t *testing.T) {
	var log serverLog
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := int64(0); i < 4096; i += 2 {
			if status := log.append([32]byte{}, testLogRun, i, i+2, false, []byte("x\n")); status != 204 {
				t.Errorf("append returned %d", status)
				return
			}
		}
	}()
	for {
		s := log.snapshot()
		if int64(len(s.data)) != s.length || string(s.data) != strings.Repeat("x\n", len(s.data)/2) {
			t.Fatal("inconsistent read during upload")
		}
		select {
		case <-done:
			return
		default:
		}
	}
}

func TestServerLogLimits(t *testing.T) {
	f := newServerLogFixture(t)
	f.put(t, 7791, testLogRun, 0, "Start\n")
	cursor := f.read(t, "duels-1", "", "Start\n", true)
	// A slow poll should reset to the last complete lines, keeping the line
	// exactly at the start of the window, including long lines and withholding incomplete ones.
	tail := "At boundary\n" + strings.Repeat("x", maxLogPageBytes-len("At boundary\n\nLast\npartial")) + "\nLast\npartial"
	f.put(t, 7791, testLogRun, 6, "New\n")
	f.put(t, 7791, testLogRun, 10, tail)
	want := strings.TrimSuffix(tail, "partial")
	cursor = f.read(t, "duels-1", cursor, want, true)
	f.read(t, "duels-1", cursor, "", false)
	if got := f.get(t, testLogDownload+"?id=duels-1", http.StatusOK).Body.String(); got != "Start\nNew\n"+tail {
		t.Fatal("download must include long lines and the partial last line")
	}
	// With the original file above 64 MiB a restart replays just 4 MiB.
	length := maxLogDownloadBytes + 1
	for offset := length - logTailBytes; offset < length; offset += maxLogPageBytes {
		q := fmt.Sprintf("port=7791&run=%s&offset=%d&length=%d", nextLogRun, offset, length)
		chunk := strings.Repeat("x", maxLogPageBytes)
		if offset == length-logTailBytes {
			q += "&tail=1"
			f.upload(t, testLogKey, q, chunk, 204) // lost acknowledgement
		}
		if offset+len(chunk) == length {
			chunk = chunk[:len(chunk)-6] + "\nSafe\n"
		}
		f.upload(t, testLogKey, q, chunk, 204)
	}
	f.get(t, testLogDownload+"?id=duels-1", http.StatusRequestEntityTooLarge)
	f.read(t, "duels-1", "", "Safe\n", true)
}

func TestServerLogRejectsBadUpload(t *testing.T) {
	f := newServerLogFixture(t)
	query := "port=7791&run=" + testLogRun + "&offset=0&length=1"
	for _, key := range []string{"", "wrong"} {
		f.upload(t, key, query, "x", 401)
	}
	f.upload(t, testLogKey, strings.Replace(query, "7791", "9000", 1), "x", 404)
	f.upload(t, testLogKey, strings.Replace(query, "7791", "07791", 1), "x", 404)
	f.upload(t, testLogKey, strings.Replace(query, testLogRun, "bad", 1), "x", 400)
	for _, extra := range []string{"&tail=1", "&offset=0", "&port=7792", "&length=1", "&run=" + nextLogRun} {
		f.upload(t, testLogKey, query+extra, "x", 400)
	}
	f.upload(t, testLogKey, query, "", 400)
	f.upload(t, testLogKey, query, "xx", 400)
	f.upload(t, testLogKey, query, strings.Repeat("x", maxLogPageBytes+1), 413)
	f.get(t, testLogFeed+"?id=duels-1", 404)
}

func TestServerLogRejectsBadRequests(t *testing.T) {
	f := newServerLogFixture(t)
	f.put(t, 7791, testLogRun, 0, "Ready\n")
	for _, route := range []string{testLogFeed, testLogDownload} {
		for _, query := range []string{"", "?id=", "?id=%zz", "?id=duels-1&id=duels-2", "?id=duels-1&extra=yes"} {
			f.get(t, route+query, http.StatusBadRequest)
		}
		for _, id := range []string{"unknown", "adventure-1", "duels-2"} {
			f.get(t, route+"?id="+id, http.StatusNotFound)
		}
	}
	for _, query := range []string{"&cursor=", "&cursor=invalid", "&cursor=a&cursor=b"} {
		f.get(t, testLogFeed+"?id=duels-1"+query, http.StatusBadRequest)
	}
	cursor := f.read(t, "duels-1", "", "Ready\n", true)
	f.get(t, testLogDownload+"?id=duels-1&cursor="+url.QueryEscape(cursor), http.StatusBadRequest)
}
