package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection reset")
}

func TestSteamOutageKeepsSecretsPrivate(t *testing.T) {
	key, transport := steamApiKey, steamAuthClient.Transport
	t.Cleanup(func() { steamApiKey, steamAuthClient.Transport = key, transport })
	steamApiKey, steamAuthClient.Transport = "fixture-key", failingTransport{}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/profile/v1", nil)
	c.Request.Header["Ticket"] = []string{"fixture-ticket"}
	steamAuthTicketHandler(c)

	reply := rec.Body.String() + c.Errors.String()
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(reply, "connection reset") || strings.Contains(reply, "fixture-") {
		t.Fatalf("Steam outage: %d %s", rec.Code, reply)
	}
}
