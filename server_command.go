package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"regexp"
	"sync"
	"time"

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
		case "player.admin.grant", "player.admin.revoke":
			var steamID, connection string
			if !decodeChange(string(payload), map[string]any{"steamId": &steamID, "connection": &connection}) ||
				!validPlayerID(steamID) || !playerConnection.MatchString(connection) {
				c.AbortWithStatus(http.StatusBadRequest)
				return
			}
			// Keep the affected player and server in the audit history, never
			// the connection fingerprint or other request contents.
			target = id + "/" + steamID
			write = true
		case "game.control", "inventory.edit", "message.send":
			if action == "game.control" {
				var command struct{ Event string }
				if json.Unmarshal(payload, &command) != nil || command.Event != ch.mode {
					c.JSON(http.StatusBadRequest, gin.H{"error": "Game mode does not match this server."})
					return
				}
			}
			write = true
		default:
			c.AbortWithStatus(http.StatusBadRequest)
			return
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
