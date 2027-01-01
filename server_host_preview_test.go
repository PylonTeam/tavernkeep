package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"resin/tavernkeep/internal/gamehost"
)

type testPreviewHost struct {
	testHost
	frames []gamehost.PreviewRequest
	data   []byte
}

func (h *testPreviewHost) Preview(_ context.Context, r gamehost.PreviewRequest) ([]byte, error) {
	h.frames = append(h.frames, r)
	return h.data, h.err
}

func TestAdminHostPreview(t *testing.T) {
	f := newWebAuthFixture(t)
	var compressed bytes.Buffer
	z := gzip.NewWriter(&compressed)
	z.Write([]byte{12, 0, 5, 0})
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	h := &testPreviewHost{data: compressed.Bytes()}
	registerServerHost(f.router, newWebAuth(f.db, f.idsFile), h)
	admin, player := f.signIn(t, webAdminID), f.signIn(t, webPlayerID)
	read := func(code int, actor *http.Cookie, origin, form string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, apiOrigin+"/admin/host-preview", strings.NewReader(form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
		w := f.send(r, actor, origin)
		if w.Code != code || w.Header().Get("Cache-Control") != "private, no-store" ||
			w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("expected private %d, received %d %v", code, w.Code, w.Header())
		}
		if code == 200 {
			if w.Header().Get("Content-Type") != "application/octet-stream" || w.Header().Get("Content-Encoding") != "gzip" ||
				!bytes.Equal(w.Body.Bytes(), h.data) {
				t.Fatal("expected the original compressed tile codes")
			}
		} else if w.Body.Len() != 0 || w.Header().Get("Content-Encoding") != "" {
			t.Fatal("returned content on a failed preview request")
		}
	}
	const form = "id=adventure-1&revision=rev&sequence=3"
	read(403, nil, webOrigin, form)
	read(403, player, webOrigin, form)
	read(403, admin, "", form)
	read(403, admin, "https://example.com", form)
	for _, invalid := range []string{
		"id=unknown&revision=rev&sequence=3", "id=adventure-1&revision=&sequence=3",
		"id=adventure-1&revision=rev&sequence=0", "id=adventure-1&revision=rev&sequence=4294967296",
		form + "&port=7777", form + "&sequence=4", form + strings.Repeat("x", 8192),
	} {
		read(400, admin, webOrigin, invalid)
	}
	if len(h.frames) != 0 {
		t.Fatal("invalid preview reached the host")
	}
	read(200, admin, webOrigin, form)
	if len(h.frames) != 1 || h.frames[0] != (gamehost.PreviewRequest{Server: "adventure-1", Port: 7777, Revision: "rev", Sequence: 3}) {
		t.Fatal(h.frames)
	}
	h.err = gamehost.ErrPreviewChanged
	read(409, admin, webOrigin, form)
	h.err = gamehost.ErrUnavailable
	read(503, admin, webOrigin, form)
	if err := os.WriteFile(f.idsFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	read(403, admin, webOrigin, form)
	if len(h.frames) != 3 || len(h.calls) != 0 {
		t.Fatal("revoked session or lifecycle call reached the host")
	}
}
