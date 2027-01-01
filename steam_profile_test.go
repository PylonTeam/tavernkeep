package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestSteamProfile(t *testing.T) {
	const id = "76561198000000000"
	const profile = "<profile><steamID64>" + id + "</steamID64><steamID><![CDATA[Sky & Sea]]></steamID><mostPlayedGames/></profile>"
	router := gin.New()
	router.GET("/steam-profile/v1", corsPublic, steamProfileHandler)
	original := steamProfileClient
	t.Cleanup(func() { steamProfileClient = original })
	client := *original
	steamProfileClient = &client

	for _, tc := range []struct {
		name, id, xml string
		status, want  int
	}{
		{"public profile", id, profile, 200, 200},
		{"invalid ID", "123", "", 0, 400},
		{"wrong account", "76561198000000001", profile, 200, 502},
		{"upstream error", id, "", 503, 502},
		{"redirect", id, "", 302, 502},
		{"invalid XML", id, "<html>", 200, 502},
		{"oversize", id, profile + strings.Repeat(" ", 1<<20), 200, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client.Transport = avatarTransport(func(r *http.Request) (*http.Response, error) {
				if tc.status == 0 || r.URL.String() != "https://steamcommunity.com/profiles/"+tc.id+"/?xml=1" ||
					r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
					t.Fatal("unexpected Steam request")
				}
				res := avatarResponse(tc.status, tc.xml)
				res.Header = http.Header{"Location": {"https://example.org/"}}
				return res, nil
			})
			req := httptest.NewRequest("GET", "/steam-profile/v1?id="+tc.id, nil)
			req.Header.Set("Cookie", "test=value")
			req.Header.Set("Authorization", "Bearer test")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tc.want || (w.Code == 200 && w.Body.String() != profile) {
				t.Fatalf("unexpected profile response, status %d, bytes %d", w.Code, w.Body.Len())
			}
		})
	}
}
