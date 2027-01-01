package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"math"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"resin/tavernkeep/internal/gamehost"

	"github.com/gin-gonic/gin"
)

// One rendezvous per configured game server. Never store commands for the
// next world, retry a write, or put private replies into the spectator feed.
type serverCommands struct {
	mode     string
	inbox    chan *serverCommand
	mu       sync.Mutex
	owner    string
	lastPoll time.Time
	pending  map[string]chan commandReply
}

type serverCommand struct {
	ID      string          `json:"id"`
	Action  string          `json:"action"`
	Payload json.RawMessage `json:"payload"`
	Expires int64           `json:"expires"`
}

type commandReply struct {
	ID    string          `json:"id"`
	Data  json.RawMessage `json:"data"`
	Error string          `json:"error"`
}

// ErkySSC fingerprints the current connection and character with 16 bytes.
var playerConnection = regexp.MustCompile(`^[0-9A-F]{32}$`)

// Player actions are intentionally narrower than the in-game editor. Only
// forward one explicitly typed change, never a serialized player or command.
func validAbility(key string, raw json.RawMessage) bool {
	switch key {
	case "god", "dogmode", "light", "buildAnywhere", "buildFaster", "noclip",
		"teleportWithRightClick", "rightClickMapTeleport", "rightClickRespawn",
		"killAura", "mineAura", "infiniteWingTime":
		return string(raw) == "true" || string(raw) == "false"
	}
	var n float64
	if string(raw) == "null" || json.Unmarshal(raw, &n) != nil {
		return false
	}
	inRange := func(min, max, step float64) bool {
		return n >= min && n <= max && math.Abs(n/step-math.Round(n/step)) < 1e-8
	}
	switch key {
	case "mineRange":
		return inRange(1, 50, 1)
	case "maxLife":
		return inRange(20, 500, 20)
	case "maxMana":
		return inRange(0, 400, 20)
	case "lifeBoost", "manaBoost":
		return inRange(0, 1000, 20)
	case "defenseBoost":
		return inRange(0, 500, 1)
	case "minionBoost":
		return inRange(0, 50, 1)
	case "enduranceBoost":
		return inRange(0, 1, .01)
	case "speedBoost":
		return inRange(0, 5, .05)
	}
	return false
}

func playerAction(action, payload string) (steamID string, write, ok bool) {
	var connection, revision, world, reason, key string
	var team int
	var frozen bool
	var value json.RawMessage
	fields := map[string]any{"steamId": &steamID, "connection": &connection}
	switch action {
	case "player.bans":
		return "", false, decodeChange(payload, nil)
	case "player.unban":
		// The player may be offline. Bind removal to the world and to the
		// exact entry shown in the list, never a newly issued ban.
		ok = decodeChange(payload, map[string]any{"steamId": &steamID, "world": &world, "revision": &revision}) &&
			validPlayerID(steamID) && playerConnection.MatchString(world) && playerConnection.MatchString(revision)
		return steamID, true, ok
	case "player.team":
		fields["team"] = &team
	case "player.freeze":
		fields["frozen"] = &frozen
	case "player.ban", "player.kick":
		fields["reason"] = &reason
	case "player.abilities.edit":
		fields["revision"], fields["key"], fields["value"] = &revision, &key, &value
	case "player.admin.grant", "player.admin.revoke", "player.abilities.read":
	default:
		return "", false, false
	}
	if !decodeChange(payload, fields) || !validPlayerID(steamID) || !playerConnection.MatchString(connection) {
		return "", false, false
	}
	switch action {
	case "player.ban", "player.kick":
		ok = strings.TrimSpace(reason) != "" && utf8.RuneCountInString(reason) <= 120 &&
			!strings.ContainsAny(reason, "[]") && strings.IndexFunc(reason, unicode.IsControl) < 0
	case "player.team":
		ok = team >= 0 && team <= 5
	case "player.abilities.edit":
		ok = playerConnection.MatchString(revision) && validAbility(key, value)
	default:
		ok = true
	}
	return steamID, action != "player.abilities.read", ok
}

func registerServerCommands(r *gin.Engine, admin *gin.RouterGroup, auth *webAuth) {
	byID := make(map[string]*serverCommands)
	for _, s := range communityServers {
		mode, ok := gamehost.LookupMode(s.Mode)
		if !ok {
			continue
		}
		byID[s.ID] = &serverCommands{mode: mode.MatchKey, inbox: make(chan *serverCommand), pending: make(map[string]chan commandReply)}
	}
	admin.POST("/command", func(c *gin.Context) {
		req := c.Request
		req.Body = http.MaxBytesReader(c.Writer, req.Body, 16<<10)
		if req.ParseForm() != nil {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		id, action := req.PostForm.Get("id"), req.PostForm.Get("action")
		payload := bytes.TrimSpace([]byte(req.PostForm.Get("payload")))
		ch := byID[id]
		if ch == nil || !json.Valid(payload) || payload[0] != '{' {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		var write bool
		target := id
		switch action {
		case "game.read", "inventory.read":
		case "inventory.edit":
			// Slot layouts and item rules are owned by the active mod pack.
			var edit struct{ SteamID, Connection string }
			if json.Unmarshal(payload, &edit) != nil || !validPlayerID(edit.SteamID) || !playerConnection.MatchString(edit.Connection) {
				c.AbortWithStatus(http.StatusBadRequest)
				return
			}
			target = id + "/" + edit.SteamID
			write = true
		case "game.control", "message.send":
			if action == "game.control" {
				var command struct{ Event string }
				if json.Unmarshal(payload, &command) != nil || command.Event != ch.mode {
					c.JSON(http.StatusBadRequest, gin.H{"error": "Game mode does not match this server."})
					return
				}
			}
			write = true
		default:
			steamID, change, ok := playerAction(action, string(payload))
			if !ok {
				c.AbortWithStatus(http.StatusBadRequest)
				return
			}
			// Never log the connection, ban reason or other private fields.
			target, write = id+"/"+steamID, change
		}
		result := ch.submit(c, &serverCommand{ID: rand.Text(), Action: action, Payload: payload})
		if write {
			auth.auditResult(c, target, action, result)
		}
	})

	worker := r.Group("/official/command", privateHeaders, officialAuthHandler, func(c *gin.Context) {
		// Only the community host runs these servers. A third-party official
		// key alone must not receive inventory or game commands.
		ip := c.ClientIP()
		ch := byID[serverIDByPort[c.Query("port")]]
		if ch == nil || (ip != publicGameHost && ip != publicGameHostV6 && !net.ParseIP(ip).IsLoopback()) {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		owner := c.MustGet("official").(OfficialIdentity).Fingerprint
		ch.mu.Lock()
		defer ch.mu.Unlock()
		if owner != ch.owner && time.Since(ch.lastPoll) < 15*time.Second {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		ch.owner, ch.lastPoll = owner, time.Now()
		c.Set("commands", ch)
	})
	worker.POST("", func(c *gin.Context) {
		ch := c.MustGet("commands").(*serverCommands)
		select {
		case <-c.Request.Context().Done():
		case <-time.After(5 * time.Second):
			c.Status(http.StatusNoContent)
		case cmd := <-ch.inbox:
			c.JSON(http.StatusOK, cmd)
		}
	})
	worker.POST("/result", func(c *gin.Context) {
		data, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 256<<10))
		var result commandReply
		if err != nil || json.Unmarshal(data, &result) != nil || len(result.Error) > 1024 ||
			(result.Error == "" && (len(result.Data) == 0 || result.Data[0] != '{')) {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		ch := c.MustGet("commands").(*serverCommands)
		ch.mu.Lock()
		defer ch.mu.Unlock()
		reply := ch.pending[result.ID]
		if reply == nil {
			c.AbortWithStatus(http.StatusConflict)
			return
		}
		delete(ch.pending, result.ID)
		reply <- result
		c.Status(http.StatusNoContent)
	})
}

func (ch *serverCommands) submit(c *gin.Context, cmd *serverCommand) string {
	reply := make(chan commandReply, 1)
	ch.mu.Lock()
	if len(ch.pending) >= 8 {
		ch.mu.Unlock()
		c.JSON(http.StatusConflict, gin.H{"error": "This server is busy. Try again in a moment."})
		return "failed"
	}
	ch.pending[cmd.ID] = reply
	ch.mu.Unlock()
	defer func() {
		ch.mu.Lock()
		delete(ch.pending, cmd.ID)
		ch.mu.Unlock()
	}()

	// A waiting worker and an already canceled request would otherwise
	// both be selectable.
	ctx := c.Request.Context()
	if ctx.Err() != nil {
		c.Status(499)
		return "failed"
	}
	cmd.Expires = time.Now().Add(5 * time.Second).UnixMilli()
	select {
	case <-ctx.Done():
		c.Status(499)
		return "failed"
	case <-time.After(2 * time.Second):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Server controls are offline."})
		return "failed"
	case ch.inbox <- cmd:
	}

	// Once the worker takes the command it may apply the write even if
	// the browser disconnects or we never receive the reply.
	select {
	case <-ctx.Done():
		c.Status(499)
	case <-time.After(7 * time.Second):
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": "No confirmation. Check the server state before trying again."})
	case result := <-reply:
		if result.Error != "" {
			c.JSON(http.StatusConflict, gin.H{"error": result.Error})
			return "failed"
		}
		c.Data(http.StatusOK, "application/json", result.Data)
		return "accepted"
	}
	return "unconfirmed"
}
