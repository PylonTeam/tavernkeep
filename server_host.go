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
)

type hostClient interface {
	Send(context.Context, gamehost.Request) (gamehost.Status, error)
}

type previewClient interface {
	Preview(context.Context, gamehost.PreviewRequest) ([]byte, error)
}

func parseHostServer(c *gin.Context) *communityServer {
	req := c.Request
	req.Body = http.MaxBytesReader(c.Writer, req.Body, 8192)
	if req.ParseForm() == nil {
		if index, ok := serverIndexByID[req.PostForm.Get("id")]; ok {
			return &communityServers[index]
		}
	}
	c.AbortWithStatus(http.StatusBadRequest)
	return nil
}

// Lifecycle and world operations must still work when Pylon is offline.
// Use the same signed-in admin policy but a separate local host transport.
func registerServerHost(admin *gin.RouterGroup, auth *webAuth, host hostClient) {
	admin.POST("/host-preview", func(c *gin.Context) {
		client, ok := host.(previewClient)
		if !ok {
			c.AbortWithStatus(http.StatusServiceUnavailable)
			return
		}
		server := parseHostServer(c)
		if server == nil {
			return
		}
		form := c.Request.PostForm
		sequence, err := strconv.ParseUint(form.Get("sequence"), 10, 32)
		preview := gamehost.PreviewRequest{
			Server: server.ID, Port: server.Port, Revision: form.Get("revision"), Sequence: uint32(sequence),
		}
		if len(form) != 3 || len(form["id"]) != 1 || len(form["revision"]) != 1 || len(form["sequence"]) != 1 ||
			err != nil || !preview.ValidFrame() {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		frame, err := client.Preview(c.Request.Context(), preview)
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
		server := parseHostServer(c)
		if server == nil {
			return
		}
		req := c.Request
		form := req.PostForm
		cmd := gamehost.Request{Server: server.ID, Port: server.Port, Action: form.Get("action")}
		adventure := server.Mode == "adventure"
		payload := strings.TrimSpace(form.Get("payload"))
		dec := json.NewDecoder(strings.NewReader(payload))
		dec.DisallowUnknownFields()
		if !strings.HasPrefix(payload, "{") || dec.Decode(&cmd.Edit) != nil || dec.Decode(new(any)) != io.EOF {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		if !cmd.ValidEdit() {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		if !cmd.ReadOnly() {
			defer auth.audit(c, cmd.Server, cmd.Action)
		}
		var nextName string
		if adventure && cmd.Action == gamehost.ActionGenerate && cmd.Options.Name == "" {
			// Check the revision and the floor across pre-existing world folders
			// before committing a number. The host rechecks the revision on write.
			current, err := host.Send(req.Context(), gamehost.Request{Server: cmd.Server, Port: cmd.Port, Action: gamehost.ActionRead})
			if err != nil {
				c.JSON(503, gin.H{"error": "Could not read the Adventure host."})
				return
			}
			if current.Revision != cmd.Revision || !gamehost.IsStopped(current.State) || !current.CanGenerate {
				c.JSON(409, gin.H{"error": "Server state changed. Refresh and try again."})
				return
			}
			cmd.Options.Name = "Adventure_1" // Validate the other settings before reserving a number.
			if gamehost.ValidateGeneration(*cmd.Options, current.Atlas != nil) != nil {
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
		if adventure && status.State != "generating" && (cmd.Action == gamehost.ActionRead || cmd.NeedsWorld()) {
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
