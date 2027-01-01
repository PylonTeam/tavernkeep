package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"resin/tavernkeep/internal/gamehost"
)

type hostClient interface {
	Send(context.Context, gamehost.Request) (gamehost.Status, error)
}

func hostServer(id string) communityServer {
	for _, s := range communityServers {
		if s.ID == id {
			return s
		}
	}
	return communityServer{}
}

// Lifecycle and world operations must still work when Pylon is offline.
// Use the same signed-in admin policy but a separate local host transport.
func registerServerHost(r *gin.Engine, auth *webAuth, host hostClient) {
	admin := r.Group("/admin", func(c *gin.Context) {
		c.Header("Cache-Control", "private, no-store")
		c.Header("X-Content-Type-Options", "nosniff")
	}, auth.requireAdmin)
	admin.POST("/host", func(c *gin.Context) {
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
		server := hostServer(form.Get("id"))
		cmd := gamehost.Request{Server: server.ID, Port: server.Port, Action: form.Get("action")}
		payload := strings.TrimSpace(form.Get("payload"))
		dec := json.NewDecoder(strings.NewReader(payload))
		dec.DisallowUnknownFields()
		if cmd.Port == 0 || !strings.HasPrefix(payload, "{") || dec.Decode(&cmd.Edit) != nil || dec.Decode(new(any)) != io.EOF {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		needsWorld := cmd.Action == "host.select" || cmd.Action == "host.delete"
		switch cmd.Action {
		case "host.read":
		case "host.info":
			if cmd.Edit != (gamehost.Edit{}) {
				c.AbortWithStatus(http.StatusBadRequest)
				return
			}
		case "host.start", "host.stop", "host.restart", "host.select", "host.delete":
			if cmd.Revision == "" || needsWorld != (cmd.World != "") {
				c.AbortWithStatus(http.StatusBadRequest)
				return
			}
			defer auth.audit(c, cmd.Server, cmd.Action)
		default:
			c.AbortWithStatus(http.StatusBadRequest)
			return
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
		c.JSON(http.StatusOK, status)
	})
}
