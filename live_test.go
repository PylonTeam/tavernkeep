package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
)

type liveTest struct {
	*testing.T
	router *gin.Engine
}

func newLiveTest(t *testing.T) liveTest {
	r, live := gin.New(), newLiveFeed()
	r.PUT("/live/v1", live.putState)
	r.PUT("/live/v1/world", live.putWorld)
	r.GET("/live/v1", corsPublic, live.watch)
	r.GET("/live/v1/world", corsPublic, live.getWorld)
	return liveTest{t, r}
}

func (t liveTest) call(method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	t.router.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w
}

func (t liveTest) expect(code int, method, path, body string) {
	t.Helper()
	if w := t.call(method, path, body); w.Code != code {
		t.Errorf("%s %s = %d, want %d", method, path, w.Code, code)
	}
}

func gzipTiles(tiles string) string {
	var body bytes.Buffer
	zip := gzip.NewWriter(&body)
	zip.Write([]byte(tiles))
	zip.Close()
	return body.String()
}

func (t liveTest) sendWorld(tiles string) {
	t.Helper()
	t.expect(204, "PUT", "/live/v1/world?port=7777", gzipTiles(tiles))
}

func (t liveTest) world() string {
	t.Helper()
	zip, err := gzip.NewReader(t.call("GET", "/live/v1/world?id=adventure-1", "").Body)
	if err != nil {
		t.Fatal(err)
	}
	tiles, _ := io.ReadAll(zip)
	return string(tiles)
}

// A keepalive may write again after the test has drained the previous events.
type liveRecorder struct {
	*httptest.ResponseRecorder
	mu sync.Mutex
}

func (w *liveRecorder) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ResponseRecorder.Write(p)
}

// Opens a viewer and returns what it received since the last read.
func (t liveTest) watch() (read func() string, header http.Header) {
	ctx, cancel := context.WithCancel(t.Context())
	w := &liveRecorder{ResponseRecorder: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		t.router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", "/live/v1?id=adventure-1", nil))
	}()
	t.Cleanup(func() { cancel(); <-done })
	synctest.Wait()
	return func() string {
		synctest.Wait()
		w.mu.Lock()
		defer w.mu.Unlock()
		events := strings.ReplaceAll(w.Body.String(), ":\n\n", "")
		w.Body.Reset()
		return strings.ReplaceAll(events, "\n", "|")
	}, w.Header().Clone()
}

func TestLiveUpdatesReachViewersAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		live := newLiveTest(t)
		expect := func(got, want string) {
			t.Helper()
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		}
		early, header := live.watch()
		expect(early(), "")
		if header.Get("Content-Type") != "text/event-stream" || header.Get("X-Accel-Buffering") != "no" ||
			header.Get("Access-Control-Allow-Origin") != "https://emyhrberg.github.io" {
			t.Fatalf("unexpected headers %v", header)
		}
		live.sendWorld("aabbcc")
		live.expect(204, "PUT", "/live/v1?port=7777", `{"state":{"n":1},"tiles":[]}`)
		expect(early(), `data: {"n":1}||event: world|data: load||`)
		live.expect(204, "PUT", "/live/v1?port=7777", `{"state":{"n":2},"tiles":[1,25186]}`)
		expect(early(), `data: {"n":2}||event: tiles|data: [1,25186]||`)

		// Someone who arrives later gets the changes the compressed world can lack.
		late, _ := live.watch()
		expect(late(), `data: {"n":2}||event: world|data: load||event: tiles|data: [1,25186]||`)

		// A replaced world goes to everyone.
		live.sendWorld("ddeeff")
		live.expect(204, "PUT", "/live/v1?port=7777", `{"state":{"n":3},"tiles":[]}`)
		expect(early(), `data: {"n":3}||event: world|data: load||`)
		expect(late(), `data: {"n":3}||event: world|data: load||`)

		time.Sleep(liveQuiet)
		stopped, _ := live.watch()
		expect(stopped(), "")
	})
}

func TestLiveWorldKeepsUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		live := newLiveTest(t)
		live.expect(404, "GET", "/live/v1/world?id=adventure-1", "")
		live.sendWorld("aabbcc")
		if live.world() != "aabbcc" {
			t.Fatal("wrong world")
		}
		slow, _ := live.watch()
		// 'x' is 120, so 120*257 is "xx".
		for range liveChanges + 1 {
			live.expect(204, "PUT", "/live/v1?port=7777", `{"state":{},"tiles":[1,30840]}`)
		}
		if live.world() != "aabbcc" {
			t.Fatal("compressed the world again right away")
		}
		time.Sleep(liveZipAge)
		if live.world() != "aaxxcc" {
			t.Fatal("lost a changed tile")
		}
		if events := slow(); strings.Count(events, "event: world") == 0 {
			t.Fatalf("no world for a new viewer: %q", events)
		}
		live.sendWorld("ddeeff")
		if live.world() != "ddeeff" {
			t.Fatal("kept the old world")
		}
	})
}

func TestLiveSlowViewerResumesAfterQuiet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newLiveFeed()["adventure-1"]
		s.replaceWorld([]byte("aa"), nil)
		send := func(n int) {
			t.Helper()
			if status := s.apply(liveUpdate{State: []byte("{}"), Tiles: []int{0, n}}); status != 204 {
				t.Fatal(status)
			}
		}
		send(0)
		_, next, _ := s.events(-1)
		for i := range liveChanges + 1 {
			send(i + 1)
		}
		time.Sleep(liveQuiet)
		quiet, cursor, _ := s.events(next)
		if quiet.String() != ":\n\n" || cursor != next {
			t.Fatal("keepalive advanced a quiet viewer")
		}
		send(999)
		events, cursor, _ := s.events(cursor)
		if strings.Count(events.String(), "event: world") != 1 || strings.Count(events.String(), "event: tiles") != liveChanges ||
			!strings.HasSuffix(events.String(), "data: [0,999]\n\n") {
			t.Fatal("lagging viewer missed a world reload or retained change")
		}
		if repeated, _, _ := s.events(cursor); repeated.String() != ":\n\ndata: {}\n\n" {
			t.Fatal("sent tile updates twice")
		}
	})
}

func TestLiveUploadsAreChecked(t *testing.T) {
	live := newLiveTest(t)
	live.expect(204, "PUT", "/live/v1/world?port=07777", gzipTiles("aabb"))
	if live.world() != "aabb" {
		t.Fatal("numeric port did not resolve to adventure-1")
	}
	live.expect(409, "PUT", "/live/v1?port=7791", `{"state":{},"tiles":[]}`) // No world yet.
	live.expect(404, "PUT", "/live/v1?port=1", `{}`)
	live.expect(404, "PUT", "/live/v1/world", "")
	live.expect(400, "PUT", "/live/v1/world?port=7791", "not gzip")
	live.expect(400, "PUT", "/live/v1?port=7791", strings.Repeat("a", maxLiveState+1))
	live.expect(404, "GET", "/live/v1?id=unknown", "")
	live.expect(404, "GET", "/live/v1/world?id=unknown", "")
}

func TestLiveRejectsIncompleteWorld(t *testing.T) {
	live := newLiveTest(t)
	live.sendWorld("aabb")
	for _, tiles := range []string{"", "abc"} {
		live.expect(400, "PUT", "/live/v1/world?port=7777", gzipTiles(tiles))
	}
	if live.world() != "aabb" {
		t.Fatal("invalid world replaced the current one")
	}
}

func TestLiveWorldDecodedSizeLimit(t *testing.T) {
	if _, err := readLiveTiles(strings.NewReader(gzipTiles("aabb")), 4); err != nil {
		t.Fatal(err)
	}
	if _, err := readLiveTiles(strings.NewReader(gzipTiles("aabbcc")), 4); err == nil {
		t.Fatal("accepted a world over the decoded size limit")
	}
}

func TestLiveRejectsInvalidTileBatch(t *testing.T) {
	live := newLiveTest(t)
	live.sendWorld("aabb")
	for _, tiles := range []string{"[0,1,1]", "[0,1,-1,2]", "[0,1,2,2]", "[0,1,1,-1]", "[0,1,1,65536]"} {
		live.expect(400, "PUT", "/live/v1?port=7777", `{"state":{},"tiles":`+tiles+`}`)
	}
	if live.world() != "aabb" {
		t.Fatal("part of an invalid tile batch was applied")
	}
}
