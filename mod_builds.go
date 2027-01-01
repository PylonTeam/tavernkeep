package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"resin/tavernkeep/internal/gamehost"
	"resin/tavernkeep/internal/modbuild"
)

type modBuilder interface {
	Branches(context.Context, string) ([]string, error)
	Commits(context.Context, string, string) ([]modbuild.Commit, error)
	Build(ctx context.Context, id, mod, branch, commit string, building func(int64), stage func(io.Reader) error) error
}

func configuredBuilder() modBuilder {
	token := func(path string) string {
		data, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(data))
	}
	github := modbuild.New(os.Getenv("TAVERNKEEP_BUILD_TML_VERSION"), token("./secret/mod_sources.token"), token("./secret/mod_actions.token"))
	if github == nil {
		return nil
	}
	return github
}

type buildStatus struct {
	ID     string `json:"id"`
	Mode   string `json:"mode"`
	Mod    string `json:"mod"`
	Branch string `json:"branch"`
	Commit string `json:"commit"`
	Status string `json:"status"`
	RunID  int64  `json:"runId,omitempty"`
	Error  string `json:"error,omitempty"`
}

type modBuilds struct {
	ctx       context.Context
	auth      *webAuth
	deployers string
	host      deploymentClient
	builder   modBuilder
	mu        sync.Mutex
	// Only the most recent request per mode. Never resume a write after a restart.
	jobs map[string]buildStatus
}

func (b *modBuilds) allowed(actor string) bool {
	return b.auth.isAdmin(actor) && listedSteamID(b.deployers, actor)
}

func registerModBuilds(ctx context.Context, admin *gin.RouterGroup, auth *webAuth, host hostClient, deployers string, builder modBuilder) {
	client, _ := host.(deploymentClient)
	b := &modBuilds{ctx: ctx, auth: auth, deployers: deployers, host: client, builder: builder, jobs: make(map[string]buildStatus)}
	routes := admin.Group("/mod-builds", func(c *gin.Context) {
		requireDeployer(c, listedSteamID(deployers, c.GetString("webAdmin")))
	})
	routes.GET("/branches", b.ready, b.branches)
	routes.GET("/commits", b.ready, b.commits)
	routes.GET("", b.status)
	routes.POST("", b.ready, b.start)
}

func (b *modBuilds) ready(c *gin.Context) {
	if b.builder == nil || b.host == nil {
		c.AbortWithStatusJSON(503, gin.H{"error": "GitHub builds are not configured on this host."})
	}
}

func (b *modBuilds) branches(c *gin.Context) {
	mod := c.Query("mod")
	preferred := modbuild.Preferred(mod)
	if preferred == "" {
		c.JSON(400, gin.H{"error": "Unknown mod."})
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	names, err := b.builder.Branches(ctx, mod)
	if err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	if !slices.Contains(names, preferred) {
		preferred = ""
	}
	// Uploaded mods have no known commit.
	var live string
	b.auth.db.QueryRowContext(ctx, "SELECT commit_id FROM mod_builds WHERE hash = ?", c.Query("hash")).Scan(&live)
	c.JSON(200, gin.H{"mod": mod, "branch": preferred, "branches": names, "live": live})
}

func (b *modBuilds) commits(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	commits, err := b.builder.Commits(ctx, c.Query("mod"), c.Query("branch"))
	if err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, commits)
}

func (b *modBuilds) status(c *gin.Context) {
	mode := deploymentMode(c)
	if mode == "" {
		return
	}
	b.mu.Lock()
	job, ok := b.jobs[mode]
	b.mu.Unlock()
	if !ok {
		c.JSON(200, nil)
		return
	}
	c.JSON(200, job)
}

func readBuild(c *gin.Context) (buildStatus, string, error) {
	r := c.Request
	r.Body = http.MaxBytesReader(c.Writer, r.Body, 4096)
	if c.ContentType() != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
		return buildStatus{}, "", errors.New("Expected a mod build form.")
	}
	for key, fields := range r.PostForm {
		if len(fields) != 1 || (key != "mode" && key != "revision" && key != "mod" && key != "branch" && key != "commit") {
			return buildStatus{}, "", errors.New("Invalid build field.")
		}
	}
	mode, mod := r.PostForm.Get("mode"), r.PostForm.Get("mod")
	revision, branch, commit := r.PostForm.Get("revision"), r.PostForm.Get("branch"), r.PostForm.Get("commit")
	preferred := modbuild.Preferred(mod)
	if _, ok := gamehost.LookupMode(mode); !ok || revision == "" || preferred == "" ||
		!modbuild.ValidCommit(commit) || len(branch) > 255 || strings.ContainsAny(branch, "\x00\r\n") {
		return buildStatus{}, "", errors.New("Invalid mode, revision, mod, branch or commit.")
	}
	if branch == "" {
		branch = preferred
	}
	if required := gamehost.ModeForMod(mod); required != "" && required != mode {
		return buildStatus{}, "", errors.New("This mod belongs to another game mode.")
	}
	return buildStatus{Mode: mode, Mod: mod, Branch: branch, Commit: commit}, revision, nil
}

func (b *modBuilds) start(c *gin.Context) {
	job, revision, err := readBuild(c)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	actor := c.GetString("webAdmin")
	view, code, err := b.host.Deploy(c.Request.Context(), job.Mode, actor, "", nil)
	if err != nil {
		c.JSON(code, gin.H{"error": err.Error()})
		return
	}
	if view.Revision != revision || view.Mode != job.Mode {
		c.JSON(409, gin.H{"error": "The package changed. Refresh before building."})
		return
	}
	// Applying releases the whole draft. Never include someone else's changes.
	if view.Staged != nil {
		c.JSON(409, gin.H{"error": "Apply or discard the staged changes first."})
		return
	}
	var buf [16]byte
	rand.Read(buf[:])
	job.ID, job.Status = fmt.Sprintf("%x", buf), "queued"
	b.mu.Lock()
	if old, ok := b.jobs[job.Mode]; ok && old.Status != "deployed" && old.Status != "failed" {
		b.mu.Unlock()
		c.JSON(409, gin.H{"error": "A build is already in progress for this mode."})
		return
	}
	b.jobs[job.Mode] = job
	b.mu.Unlock()
	c.JSON(202, job)
	eventID := b.auth.audit(c, job.Mode+"/"+job.Mod, "build.request")
	go b.run(actor, revision, job, eventID)
}

func (b *modBuilds) run(actor, revision string, job buildStatus, eventID int64) {
	ctx, cancel := context.WithTimeout(b.ctx, 35*time.Minute)
	defer cancel()
	setStatus := func(status string) {
		job.Status = status
		b.mu.Lock()
		b.jobs[job.Mode] = job
		b.mu.Unlock()
	}
	err := b.builder.Build(ctx, job.ID, job.Mod, job.Branch, job.Commit, func(run int64) {
		job.RunID = run
		setStatus("building")
	}, func(data io.Reader) error {
		// A build can outlive the browser tab and the operator's deployment rights.
		if !b.allowed(actor) {
			return errors.New("Deployment permission was revoked.")
		}
		setStatus("deploying")
		return b.deploy(ctx, actor, revision, job, data)
	})
	status := "deployed"
	if err != nil {
		status = "failed"
		job.Error = err.Error()
		if ctx.Err() != nil {
			job.Error = "Build timed out or was interrupted. Refresh mods before retrying."
		}
	}
	// Persist only the outcome before exposing it to pollers. The build
	// context may have timed out and error details are private to deployers.
	if eventID != 0 {
		if _, err := b.auth.db.Exec("UPDATE admin_events SET result=? WHERE id=?", status, eventID); err != nil {
			log.Printf("save build outcome: %v", err)
		}
	}
	setStatus(status)
	log.Printf("actor=%s mode=%s mod=%s commit=%s run=%d build=%s", actor, job.Mode, job.Mod, job.Commit, job.RunID, job.Status)
}

func (b *modBuilds) deploy(ctx context.Context, actor, revision string, job buildStatus, data io.Reader) error {
	// Reuse the normal file checks and optimistic revision lock. Servers get
	// the new pack on their next start. Nothing is retried or restarted.
	post := func(action, revision string, data io.Reader) (gamehost.Deployment, error) {
		var form bytes.Buffer
		writer := multipart.NewWriter(&form)
		for _, field := range [][2]string{{"mode", job.Mode}, {"action", action}, {"revision", revision}} {
			if err := writer.WriteField(field[0], field[1]); err != nil {
				return gamehost.Deployment{}, err
			}
		}
		if action == "stage" {
			if _, err := writer.CreateFormFile("files", job.Mod+".tmod"); err != nil {
				return gamehost.Deployment{}, err
			}
		}
		split := form.Len()
		if err := writer.Close(); err != nil {
			return gamehost.Deployment{}, err
		}
		body := io.MultiReader(bytes.NewReader(form.Bytes()[:split]), data, bytes.NewReader(form.Bytes()[split:]))
		view, _, err := b.host.Deploy(ctx, "", actor, writer.FormDataContentType(), body)
		return view, err
	}

	view, err := post("stage", revision, data)
	if err != nil {
		return err
	}
	if view.Staged != nil {
		for _, mod := range slices.Concat(view.Staged.Mods, view.Staged.Disabled) {
			if mod.Name != job.Mod {
				continue
			}
			if _, err := b.auth.db.ExecContext(ctx, "INSERT OR REPLACE INTO mod_builds VALUES(?,?)", mod.Hash, job.Commit); err != nil {
				log.Printf("save mod build: %v", err)
			}
		}
	}
	if _, err = post("apply", view.Revision, http.NoBody); err != nil {
		return fmt.Errorf("%s is built and staged, but not deployed yet. %w", job.Mod, err)
	}
	return nil
}
