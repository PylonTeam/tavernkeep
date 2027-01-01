package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
	Resolve(ctx context.Context, mod, branch, commit string, prior map[string]string) (map[string]string, error)
	Build(ctx context.Context, id, mod string, pins map[string]string, building func(int64), save func(io.Reader) error) error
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
	ID        string            `json:"id"`
	Mode      string            `json:"mode"`
	Mod       string            `json:"mod"`
	Branch    string            `json:"branch"`
	Commit    string            `json:"commit"`
	Status    string            `json:"status"`
	RunID     int64             `json:"runId,omitempty"`
	Error     string            `json:"error,omitempty"`
	ExpiresAt int64             `json:"expiresAt,omitempty"`
	Hash      string            `json:"hash,omitempty"`
	Pins      map[string]string `json:"pins,omitempty"`
}

type modBuilds struct {
	ctx       context.Context
	auth      *webAuth
	deployers string
	host      deploymentClient
	builder   modBuilder
	mu        sync.Mutex
	jobs      []*buildJob // oldest first
	running   int
}

func (b *modBuilds) allowed(actor string) bool {
	return b.auth.isAdmin(actor) && listedSteamID(b.deployers, actor)
}

func registerModBuilds(ctx context.Context, admin *gin.RouterGroup, auth *webAuth, host hostClient, deployers string, builder modBuilder) *modBuilds {
	client, _ := host.(deploymentClient)
	b := &modBuilds{ctx: ctx, auth: auth, deployers: deployers, host: client, builder: builder}
	if builder != nil && client != nil {
		go b.cleanup()
	}
	routes := admin.Group("/mod-builds", func(c *gin.Context) {
		requireDeployer(c, listedSteamID(deployers, c.GetString("webAdmin")))
	})
	routes.GET("/branches", b.ready, b.branches)
	routes.GET("/commits", b.ready, b.commits)
	routes.GET("", b.status)
	routes.POST("", b.ready, b.start)
	routes.POST("/stage", b.ready, b.stage)
	routes.POST("/discard", b.ready, b.discard)
	return b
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
	actor := c.GetString("webAdmin")
	jobs := []buildStatus{}
	b.mu.Lock()
	b.prune()
	for _, job := range b.jobs {
		if job.actor == actor && job.Mode == mode {
			jobs = append(jobs, job.buildStatus)
		}
	}
	b.mu.Unlock()
	slices.Reverse(jobs)
	c.JSON(200, jobs)
}

func buildForm(c *gin.Context, allowed ...string) (url.Values, error) {
	r := c.Request
	r.Body = http.MaxBytesReader(c.Writer, r.Body, 4096)
	if c.ContentType() != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
		return nil, errors.New("Expected a mod build form.")
	}
	for key, fields := range r.PostForm {
		if (key != "id" && len(fields) != 1) || (key != "mode" && !slices.Contains(allowed, key)) {
			return nil, errors.New("Invalid build field.")
		}
	}
	if _, ok := gamehost.LookupMode(r.PostForm.Get("mode")); !ok {
		return nil, errors.New("Invalid gamemode.")
	}
	return r.PostForm, nil
}

func readBuild(c *gin.Context) (buildStatus, string, error) {
	form, err := buildForm(c, "intent", "mod", "revision", "branch", "commit")
	if err != nil {
		return buildStatus{}, "", err
	}
	mode, mod := form.Get("mode"), form.Get("mod")
	revision, branch, commit := form.Get("revision"), form.Get("branch"), form.Get("commit")
	preferred := modbuild.Preferred(mod)
	// Older servers reject this extra field. Older clients expected a build
	// to apply a release, so require the new intent in both directions.
	if form.Get("intent") != "build" || revision == "" || len(revision) > 128 || preferred == "" ||
		!modbuild.ValidCommit(commit) || len(branch) > 255 || strings.ContainsAny(branch, "\x00\r\n") {
		return buildStatus{}, "", errors.New("Invalid build intent, revision, mod, branch or commit.")
	}
	if branch == "" {
		branch = preferred
	}
	if required := gamehost.ModeForMod(mod); required != "" && required != mode {
		return buildStatus{}, "", errors.New("This mod belongs to another game mode.")
	}
	return buildStatus{Mode: mode, Mod: mod, Branch: branch, Commit: commit}, revision, nil
}

func (b *modBuilds) current(c *gin.Context, mode, revision string) (gamehost.Deployment, bool) {
	view, code, err := b.host.Deploy(c.Request.Context(), mode, c.GetString("webAdmin"), "", nil)
	if err != nil {
		c.JSON(code, gin.H{"error": err.Error()})
		return view, false
	}
	if view.Revision != revision || view.Mode != mode {
		c.JSON(409, gin.H{"error": "The package changed. Refresh before trying again."})
		return view, false
	}
	return view, true
}

func (b *modBuilds) start(c *gin.Context) {
	job, revision, err := readBuild(c)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if _, ok := b.current(c, job.Mode, revision); !ok {
		return
	}
	var buf [16]byte
	rand.Read(buf[:])
	job.ID, job.Status = fmt.Sprintf("%x", buf), "queued"
	result, err := b.enqueue(c.GetString("webAdmin"), job)
	if err != nil {
		c.JSON(429, gin.H{"error": err.Error()})
		return
	}
	c.JSON(202, result)
	if result.ID == job.ID {
		b.auth.audit(c, job.Mode+"/"+job.Mod, "build.request")
	}
}

func (b *modBuilds) discard(c *gin.Context) {
	form, err := buildForm(c, "id")
	if err != nil || len(form["id"]) != 1 || form.Get("id") == "" {
		c.JSON(400, gin.H{"error": "Choose a build to discard."})
		return
	}
	b.mu.Lock()
	job := b.find(c.GetString("webAdmin"), form.Get("mode"), form.Get("id"))
	if job == nil || job.Status == "building" || job.staging {
		b.mu.Unlock()
		c.JSON(409, gin.H{"error": "Build was not found or is in progress."})
		return
	}
	job.ExpiresAt = 1
	b.prune()
	b.mu.Unlock()
	c.JSON(200, gin.H{"discarded": true})
	b.auth.audit(c, job.Mode+"/"+job.Mod, "build.discard")
}
