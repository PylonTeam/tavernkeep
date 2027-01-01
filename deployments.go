package main

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
	"resin/tavernkeep/internal/gamehost"
	"resin/tavernkeep/internal/modbuild"
	"resin/tavernkeep/internal/packs"
)

type deploymentClient interface {
	Deploy(context.Context, string, string, string, io.Reader) (gamehost.Deployment, int, error)
}

// Admins can inspect releases. Uploads and builds also require explicit
// permission to install code on the game account.
func requireDeployer(c *gin.Context, allowed bool) bool {
	if !allowed {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "Deployment access required."})
	}
	return allowed
}

func deploymentMode(c *gin.Context) string {
	mode := c.Query("mode")
	if _, ok := gamehost.LookupMode(mode); !ok {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "Invalid gamemode."})
		return ""
	}
	return mode
}

// Keep actor and result, never commands, chat, inventory contents or raw files.
// Deployment actions are persisted atomically with the release on the host.
func (a *webAuth) audit(c *gin.Context, id, action string) int64 {
	result := "accepted"
	code := c.Writer.Status()
	if code < 200 || code >= 300 {
		result = "failed"
	}
	return a.auditResult(c, id, action, result)
}

func (a *webAuth) auditResult(c *gin.Context, id, action, result string) int64 {
	actor := c.GetString("webAdmin")
	log.Printf("admin=%s server=%s action=%s status=%d result=%s", actor, id, action, c.Writer.Status(), result)
	var eventID int64
	err := a.db.QueryRow("INSERT INTO admin_events(at,actor,action,target,result) VALUES(?,?,?,?,?) RETURNING id",
		time.Now().UnixMilli(), actor, action, id, result).Scan(&eventID)
	if err != nil {
		log.Printf("save admin event: %v", err)
	}
	return eventID
}

func (a *webAuth) history(ctx context.Context, view *gamehost.Deployment) error {
	rows, err := a.db.QueryContext(ctx, "SELECT at,actor,action,target,result FROM admin_events ORDER BY id DESC LIMIT 50")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ev gamehost.Audit
		var target string
		if err := rows.Scan(&ev.At, &ev.Actor, &ev.Action, &target, &ev.Result); err != nil {
			return err
		}
		ev.Targets = []string{target}
		view.History = append(view.History, ev)
	}
	slices.SortStableFunc(view.History, func(a, b gamehost.Audit) int { return cmp.Compare(b.At, a.At) })
	return rows.Err()
}

// The website may see the last fresh game manifest, not player details. This
// is deliberately separate from both next-start and last-installed versions.
func (b *serverBrowser) runningVersions(view *gamehost.Deployment) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, s := range view.Servers {
		for _, row := range b.rows {
			if s.ID == row.ID && !row.Stale && time.Since(row.CheckedAt) < 2*serverTTL && (row.State == "online" || row.State == "full") {
				for _, m := range row.RequiredMods {
					view.Servers[i].Running = append(view.Servers[i].Running, packs.Mod{Name: m.Name, Version: m.Version, Hash: m.Hash})
				}
			}
		}
	}
}

// A release can contain the same version of a mod built from different
// commits. Only label a file if its exact tModLoader hash is known.
func (a *webAuth) deploymentCommits(ctx context.Context, view *gamehost.Deployment) error {
	byHash := make(map[string][]*packs.Mod)
	add := func(pack *packs.Manifest) {
		if pack == nil {
			return
		}
		for _, mods := range [][]packs.Mod{pack.Mods, pack.Disabled} {
			for i := range mods {
				m := &mods[i]
				m.Commit = ""
				byHash[m.Hash] = append(byHash[m.Hash], m)
			}
		}
	}
	add(&view.Active)
	add(view.Staged)
	for i := range view.Releases {
		add(&view.Releases[i].Pack)
	}
	if len(byHash) == 0 {
		return nil
	}
	hashes := make([]string, 0, len(byHash))
	for hash := range byHash {
		hashes = append(hashes, hash)
	}
	// One bounded lookup for the whole page, even with 20 full manifests.
	data, err := json.Marshal(hashes)
	if err != nil {
		return err
	}
	rows, err := a.db.QueryContext(ctx, "SELECT hash, commit_id FROM mod_builds WHERE hash IN (SELECT value FROM json_each(?))", string(data))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var hash, sha string
		if err := rows.Scan(&hash, &sha); err != nil {
			return err
		}
		if modbuild.ValidCommit(sha) {
			for _, m := range byHash[hash] {
				m.Commit = sha
			}
		}
	}
	return rows.Err()
}

func (a *webAuth) enrichDeployment(c *gin.Context, view *gamehost.Deployment, servers *serverBrowser, trusted bool) {
	view.CanDeploy = trusted
	// Older APIs immediately deploy a successful build. The website only
	// offers standalone builds when this API explicitly supports them.
	view.BuildOnly = true
	if servers != nil {
		servers.runningVersions(view)
	}
	if err := a.deploymentCommits(c.Request.Context(), view); err != nil {
		log.Printf("read mod build commits: %v", err)
	}
	if err := a.history(c.Request.Context(), view); err != nil {
		log.Printf("read admin events: %v", err)
	}
}

func registerDeployments(admin *gin.RouterGroup, auth *webAuth, host hostClient, servers *serverBrowser, deployers string) {
	client, ok := host.(deploymentClient)
	endpoint := func(c *gin.Context) {
		if !ok {
			c.JSON(503, gin.H{"error": "Deployment management is unavailable."})
			return
		}
		actor := c.GetString("webAdmin")
		trusted := listedSteamID(deployers, actor)
		var mode string
		var body io.Reader
		if c.Request.Method == http.MethodPost {
			if !requireDeployer(c, trusted) {
				return
			}
			if c.ContentType() != "multipart/form-data" || c.Request.ContentLength > gamehost.UploadLimit {
				c.JSON(400, gin.H{"error": "Use a multipart upload up to 128 MiB."})
				return
			}
			// Only the host reads the mode and revision from the upload.
			body = http.MaxBytesReader(c.Writer, c.Request.Body, gamehost.UploadLimit)
		} else if mode = deploymentMode(c); mode == "" {
			return
		}
		view, code, err := client.Deploy(c.Request.Context(), mode, actor, c.GetHeader("Content-Type"), body)
		if err != nil {
			if body != nil {
				defer auth.audit(c, "deployment", "deployment.request")
			}
			c.JSON(code, gin.H{"error": err.Error()})
			return
		}
		auth.enrichDeployment(c, &view, servers, trusted)
		c.JSON(http.StatusOK, view)
	}
	admin.GET("/deployments", endpoint)
	admin.POST("/deployments", endpoint)
}
