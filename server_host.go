package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"resin/tavernkeep/internal/gamehost"
	"resin/tavernkeep/internal/worldgen"
)

type hostClient interface {
	Send(context.Context, gamehost.Request) (gamehost.Status, error)
}

type previewClient interface {
	Preview(context.Context, gamehost.PreviewRequest) ([]byte, error)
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
	admin.POST("/host-preview", func(c *gin.Context) {
		client, ok := host.(previewClient)
		if !ok {
			c.AbortWithStatus(http.StatusServiceUnavailable)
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
		revision := form.Get("revision")
		sequence, err := strconv.ParseUint(form.Get("sequence"), 10, 32)
		if len(form) != 3 || len(form["id"]) != 1 || len(form["revision"]) != 1 || len(form["sequence"]) != 1 ||
			server.Port == 0 || revision == "" || err != nil || sequence == 0 {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		frame, err := client.Preview(req.Context(), gamehost.PreviewRequest{
			Server: server.ID, Port: server.Port, Revision: revision, Sequence: uint32(sequence),
		})
		if errors.Is(err, gamehost.ErrPreviewChanged) {
			c.AbortWithStatus(http.StatusConflict)
			return
		}
		if err != nil {
			c.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
		c.Header("Content-Encoding", "gzip")
		c.Data(http.StatusOK, "application/octet-stream", frame)
	})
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
		adventure := server.Mode == "adventure"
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
		case "host.start", "host.stop", "host.restart", "host.select", "host.delete", "host.generate":
			if cmd.Revision == "" || needsWorld != (cmd.World != "") || (cmd.Action == "host.generate") != (cmd.Options != nil) {
				c.AbortWithStatus(http.StatusBadRequest)
				return
			}
			defer auth.audit(c, cmd.Server, cmd.Action)
		default:
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		var nextName string
		if adventure && cmd.Action == "host.generate" && cmd.Options.Name == "" {
			// Check the revision and the floor across pre-existing world folders
			// before committing a number. The host rechecks the revision on write.
			current, err := host.Send(req.Context(), gamehost.Request{Server: cmd.Server, Port: cmd.Port, Action: "host.read"})
			if err != nil {
				c.JSON(503, gin.H{"error": "Could not read the Adventure host."})
				return
			}
			if current.Revision != cmd.Revision || (current.State != "stopped" && current.State != "crashed") || !current.CanGenerate {
				c.JSON(409, gin.H{"error": "Server state changed. Refresh and try again."})
				return
			}
			cmd.Options.Name = "Adventure_1" // Validate the other settings before reserving a number.
			if worldgen.Validate(*cmd.Options) != nil || (current.Atlas != nil) != (cmd.Options.Size == "atlas") {
				c.JSON(400, gin.H{"error": "Invalid world settings. Refresh and check the options."})
				return
			}
			nextName, err = adventureName(req.Context(), auth.db, current.AdventureFloor, true)
			if err != nil {
				c.JSON(503, gin.H{"error": "Could not reserve an Adventure number."})
				return
			}
			cmd.Options.Name = nextName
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
		// The creation form is hidden during generation. Avoid counting all
		// Adventure matches again for every progress sample.
		if adventure && status.State != "generating" && (cmd.Action == "host.read" || needsWorld) {
			nextName, err = adventureName(req.Context(), auth.db, status.AdventureFloor, false)
			if err != nil {
				c.JSON(503, gin.H{"error": "Could not read the Adventure match count."})
				return
			}
		}
		c.JSON(http.StatusOK, struct {
			gamehost.Status
			NextName string `json:"nextName,omitempty"`
		}{status, nextName})
	})
}

// Reserve before dispatch so two admins or an API restart cannot reuse the
// same name (ErkySSC keys characters by world name). Never recycle an
// uncertain reservation after a timeout.
func adventureName(ctx context.Context, db *sql.DB, floor int, reserve bool) (string, error) {
	var number int
	query := `SELECT MAX(?,(SELECT COUNT(*)+1 FROM match WHERE game_mode='pvpa'),
		COALESCE((SELECT last_reserved+1 FROM adventure_numbers WHERE id=1),1))`
	if reserve {
		query = `INSERT INTO adventure_numbers(id,last_reserved) VALUES(1,(` + query + `))
			ON CONFLICT(id) DO UPDATE SET last_reserved=excluded.last_reserved RETURNING last_reserved`
	}
	err := db.QueryRowContext(ctx, query, floor).Scan(&number)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Adventure_%d", number), nil
}
