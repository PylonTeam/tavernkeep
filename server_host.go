package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"resin/tavernkeep/internal/gamehost"
)

type hostClient interface {
	Send(context.Context, gamehost.Request) (gamehost.Status, error)
}

// Lifecycle and world operations must still work when Pylon is offline.
// Use the same signed-in admin policy but a separate local host transport.
func registerServerHost(r *gin.Engine, auth *webAuth, host hostClient) {
	r.POST("/admin/host", func(c *gin.Context) {
		c.Header("Cache-Control", "private, no-store")
		c.Header("X-Content-Type-Options", "nosniff")
	}, auth.requireAdmin, func(c *gin.Context) {
		if host == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Linux host controls are not configured."})
			return
		}
		req := c.Request
		req.Body = http.MaxBytesReader(c.Writer, req.Body, 8192)
		if req.ParseForm() != nil {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		form := req.PostForm
		cmd := gamehost.Request{Server: form.Get("id"), Action: form.Get("action")}
		adventure := false
		for _, s := range communityServers {
			if s.ID == cmd.Server {
				cmd.Port = s.Port
				adventure = s.Mode == "adventure"
				break
			}
		}
		payload := strings.TrimSpace(form.Get("payload"))
		dec := json.NewDecoder(strings.NewReader(payload))
		dec.DisallowUnknownFields()
		if cmd.Port == 0 || !strings.HasPrefix(payload, "{") || dec.Decode(&cmd.Edit) != nil || dec.Decode(new(any)) != io.EOF {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		switch cmd.Action {
		case "host.read":
		case "host.start", "host.stop", "host.restart", "host.select", "host.generate":
			if cmd.Revision == "" || (cmd.Action == "host.select") != (cmd.World != "") || (cmd.Action == "host.generate") != (cmd.Options != nil) {
				c.AbortWithStatus(http.StatusBadRequest)
				return
			}
			defer func() {
				log.Printf("admin=%s server=%s action=%s status=%d", c.GetString("webAdmin"), cmd.Server, cmd.Action, c.Writer.Status())
			}()
		default:
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		var nextName string
		if adventure && (cmd.Action == "host.read" || cmd.Action == "host.select" || cmd.Action == "host.generate") {
			var err error
			nextName, err = nextAdventureName(req.Context(), auth.db)
			if err != nil {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Could not read the Adventure match count."})
				return
			}
			if cmd.Action == "host.generate" {
				cmd.Options.Name = nextName
			}
		}
		status, err := host.Send(req.Context(), cmd)
		if errors.Is(err, gamehost.ErrUnavailable) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": gamehost.ErrUnavailable.Error()})
			return
		}
		if err != nil {
			c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, struct {
			gamehost.Status
			NextName string `json:"nextName,omitempty"`
		}{status, nextName})
	})
}

func nextAdventureName(ctx context.Context, db *sql.DB) (string, error) {
	var number int
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) + 1 FROM match WHERE game_mode = 'pvpa'").Scan(&number)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Adventure_%d", number), nil
}
