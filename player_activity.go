package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

type playerEvent struct {
	ID      string `json:"id"`
	At      int64  `json:"at"` // UTC milliseconds at the game server, including on retries.
	Action  string `json:"action"`
	Name    string `json:"name"`
	SteamID string `json:"steamId"`
}

var activityID = regexp.MustCompile("^[0-9a-f]{32}$")

// Only Pylon can observe an actual admission or disconnect. A public roster
// omits spectators, and a timed-out probe says nothing about who left.
func (p *populationHistory) receiveActivity(c *gin.Context) {
	q, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil || len(q) != 1 || len(q["port"]) != 1 {
		abortStatusError(c, http.StatusBadRequest, ErrMalformedQuery)
		return
	}
	index := slices.IndexFunc(communityServers[:], func(s communityServer) bool {
		return strconv.Itoa(s.Port) == q.Get("port")
	})
	if index < 0 {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}

	var e playerEvent
	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 2048))
	now := time.Now()
	if err != nil || !utf8.Valid(body) || json.Unmarshal(body, &e) != nil ||
		!activityID.MatchString(e.ID) || !validPlayerID(e.SteamID) ||
		(e.Action != "joined" && e.Action != "left") ||
		strings.TrimSpace(e.Name) == "" || len(e.Name) > 256 || strings.IndexFunc(e.Name, unicode.IsControl) >= 0 ||
		e.At < now.Add(-7*24*time.Hour).UnixMilli() || e.At > now.Add(time.Minute).UnixMilli() {
		abortStatusError(c, http.StatusBadRequest, ErrMalformedBody)
		return
	}

	_, err = p.db.ExecContext(c.Request.Context(), `INSERT INTO player_activity
		(server_id, event_id, at_ms, steam_id, name, action) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (server_id, event_id) DO NOTHING`,
		communityServers[index].ID, e.ID, e.At, e.SteamID, e.Name, e.Action)
	if err != nil {
		c.Error(err)
		abortStatusError(c, http.StatusInternalServerError, ErrDatabase)
		return
	}
	c.Status(http.StatusNoContent)
}

func (p *populationHistory) activity(c *gin.Context) {
	c.Header("Cache-Control", "private, no-store")
	id, hours, ok := populationRange(c)
	if !ok {
		return
	}
	now := time.Now()
	rows, err := p.db.QueryContext(c.Request.Context(), `SELECT event_id, at_ms, steam_id, name, action
		FROM player_activity WHERE server_id = ? AND at_ms > ? AND at_ms <= ?
		ORDER BY at_ms DESC, rowid DESC LIMIT 100`, id, now.Add(-time.Duration(hours)*time.Hour).UnixMilli(), now.UnixMilli())
	if err != nil {
		c.Error(err)
		abortStatusError(c, http.StatusInternalServerError, ErrDatabase)
		return
	}
	defer rows.Close()
	events := []playerEvent{}
	for rows.Next() {
		var e playerEvent
		if err = rows.Scan(&e.ID, &e.At, &e.SteamID, &e.Name, &e.Action); err != nil {
			c.Error(err)
			abortStatusError(c, http.StatusInternalServerError, ErrDatabase)
			return
		}
		events = append(events, e)
	}
	if err = rows.Err(); err != nil {
		c.Error(err)
		abortStatusError(c, http.StatusInternalServerError, ErrDatabase)
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": id, "hours": hours, "events": events})
}
