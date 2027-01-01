package main

import (
	"encoding/xml"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

var steamProfileClient = &http.Client{
	Timeout:       8 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Steam Community omits CORS headers. Fetch only the public profile for a
// SteamID64 and preserve the original XML for the website's profile parser.
func steamProfileHandler(c *gin.Context) {
	id := c.Query("id")
	if !validPlayerID(id) {
		abortStatusError(c, http.StatusBadRequest, ErrMalformedQuery)
		return
	}

	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet,
		"https://steamcommunity.com/profiles/"+id+"/?xml=1", nil)
	if err != nil {
		c.Status(http.StatusInternalServerError)
		return
	}
	res, err := steamProfileClient.Do(req)
	if err != nil {
		c.Status(http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		c.Status(http.StatusBadGateway)
		return
	}

	const limit = 1 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	var profile struct {
		XMLName xml.Name `xml:"profile"`
		SteamID string   `xml:"steamID64"`
	}
	if err != nil || len(body) > limit || xml.Unmarshal(body, &profile) != nil || profile.SteamID != id {
		c.Status(http.StatusBadGateway)
		return
	}
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(http.StatusOK, "text/plain; charset=utf-8", body)
}
