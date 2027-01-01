// Package modbuild runs one trusted PylonDev workflow. The website can select
// a catalog entry and one of its branches, never a repository or a workflow.
package modbuild

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Keep these preferences in sync with PylonWebsite/src/mods.json.
var branches = map[string]string{
	"AtlasGen": "main", "Duels": "main", "ErkySSC": "main", "InventorySpectate": "main",
	"PvPAdventure": "erkys-features", "PvPArenas": "main", "PvPFramework": "erkys-features",
	"Pylon": "main", "PylonMatch": "main", "PylonPlayerBars": "main", "Reese": "erkys-features", "TeamOutlines": "main",
}

// Only grant a build the source tree it needs, including optional integrations.
// PylonDev determines the actual build order from the pinned projects.
var siblings = map[string][]string{
	"PvPAdventure":    {"Pylon", "PylonMatch", "ErkySSC", "PvPFramework"},
	"PvPArenas":       {"Pylon", "PylonMatch", "ErkySSC", "PvPFramework"},
	"Duels":           {"Pylon", "PylonMatch", "ErkySSC"},
	"PvPFramework":    {"Pylon", "PylonMatch", "ErkySSC"},
	"PylonPlayerBars": {"Pylon", "PylonMatch", "ErkySSC"},
	"ErkySSC":         {"Pylon", "PylonMatch"},
	"PylonMatch":      {"Pylon"},
}

func Preferred(mod string) string { return branches[mod] }

const actions = "PylonDev/actions/"
const workflow = "build-server-mod.yml"
const maxMod = 128 << 20

var sha = regexp.MustCompile("^[0-9a-f]{40}$")
var version = regexp.MustCompile(`^v[0-9]{4}\.[0-9]{1,2}\.[0-9]+\.[0-9]+$`)

type GitHub struct {
	client                         *http.Client
	sourceToken, actionsToken, tml string
	poll                           time.Duration
}

func New(tml, sourceToken, actionsToken string) *GitHub {
	if !version.MatchString(tml) || sourceToken == "" || actionsToken == "" {
		return nil
	}
	return &GitHub{client: &http.Client{Timeout: 90 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		sourceToken: sourceToken, actionsToken: actionsToken, tml: tml, poll: 8 * time.Second}
}

// Never include GitHub error bodies, credentials or signed download URLs in
// errors. These messages can be displayed to a release operator.
func (g *GitHub) request(ctx context.Context, path string, body []byte) (*http.Response, error) {
	method, token := http.MethodGet, g.sourceToken
	if strings.HasPrefix(path, actions) {
		token = g.actionsToken
	}
	if body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://api.github.com/repos/PylonTeam/"+path, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("Invalid GitHub request.")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := g.client.Do(req)
	if err != nil {
		return nil, errors.New("GitHub did not respond.")
	}
	return res, nil
}

func (g *GitHub) json(ctx context.Context, path string, body []byte, out any) error {
	res, err := g.request(ctx, path, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub returned %d for %s. Check repository access and workflow settings.", res.StatusCode, strings.Split(path, "/")[0])
	}
	if json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out) != nil {
		return errors.New("Invalid response from GitHub.")
	}
	return nil
}

// Kind is "branches" or "tags". Both map a name to its commit.
func (g *GitHub) refs(ctx context.Context, mod, kind string) (map[string]string, error) {
	if Preferred(mod) == "" {
		return nil, errors.New("Unknown mod.")
	}
	refs := make(map[string]string)
	for page := 1; page <= 10; page++ {
		var data []struct {
			Name   string
			Commit struct{ SHA string }
		}
		if err := g.json(ctx, fmt.Sprintf("%s/%s?per_page=100&page=%d", mod, kind, page), nil, &data); err != nil {
			return nil, err
		}
		for _, r := range data {
			if r.Name == "" || !sha.MatchString(r.Commit.SHA) {
				return nil, fmt.Errorf("Invalid GitHub %s.", kind)
			}
			refs[r.Name] = r.Commit.SHA
		}
		if len(data) < 100 {
			return refs, nil
		}
	}
	return nil, fmt.Errorf("Too many %s to list.", kind)
}

func (g *GitHub) Branches(ctx context.Context, mod string) ([]string, error) {
	refs, err := g.refs(ctx, mod, "branches")
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(refs))
	for name := range refs {
		names = append(names, name)
	}
	slices.Sort(names)
	return names, nil
}

type Commit struct {
	SHA     string    `json:"sha"`
	Message string    `json:"message"`
	Author  string    `json:"author"`
	Avatar  string    `json:"avatar,omitempty"`
	Date    time.Time `json:"date"`
	Tags    []string  `json:"tags,omitempty"`
}

func ValidCommit(id string) bool { return sha.MatchString(id) }

// Commits lists the latest 100 commits on a branch.
func (g *GitHub) Commits(ctx context.Context, mod, branch string) ([]Commit, error) {
	refs, err := g.refs(ctx, mod, "branches")
	if err != nil {
		return nil, err
	}
	if refs[branch] == "" {
		return nil, fmt.Errorf("Branch %q was not found for %s.", branch, mod)
	}
	tags, err := g.refs(ctx, mod, "tags")
	if err != nil {
		return nil, err
	}
	var data []struct {
		SHA    string
		Commit struct {
			Message string
			Author  struct {
				Name string
				Date time.Time
			}
		}
		Author struct {
			Avatar string `json:"avatar_url"`
		}
	}
	if err := g.json(ctx, mod+"/commits?per_page=100&sha="+refs[branch], nil, &data); err != nil {
		return nil, err
	}
	commits := make([]Commit, len(data))
	for i, c := range data {
		title, _, _ := strings.Cut(c.Commit.Message, "\n")
		commits[i] = Commit{SHA: c.SHA, Message: title, Author: c.Commit.Author.Name, Avatar: c.Author.Avatar, Date: c.Commit.Author.Date}
		for name, id := range tags {
			if id == c.SHA {
				commits[i].Tags = append(commits[i].Tags, name)
			}
		}
		slices.Sort(commits[i].Tags)
	}
	return commits, nil
}

// Resolve accepts prior pins only from earlier verified builds by the same
// operator. Never accept dependencies from a request or an uploaded manifest.
func (g *GitHub) Resolve(ctx context.Context, mod, branch, commit string, prior map[string]string) (map[string]string, error) {
	commits, err := g.Commits(ctx, mod, branch)
	if err != nil {
		return nil, err
	}
	// GitHub also resolves commits from forks. Only build what the branch lists.
	if !ValidCommit(commit) || !slices.ContainsFunc(commits, func(c Commit) bool { return c.SHA == commit }) {
		return nil, fmt.Errorf("Commit %.7s was not found on %s.", commit, branch)
	}
	pins := map[string]string{mod: commit}
	for _, name := range siblings[mod] {
		if pinned := prior[name]; ValidCommit(pinned) {
			pins[name] = pinned
			continue
		}
		ref := Preferred(name)
		refs, err := g.refs(ctx, name, "branches")
		if err != nil {
			return nil, err
		}
		if refs[ref] == "" {
			return nil, fmt.Errorf("Branch %q was not found for %s.", ref, name)
		}
		pins[name] = refs[ref]
	}
	return pins, nil
}

// Build dispatches only the resolved tree. Only the run ID returned by that
// dispatch is eligible to supply the artifact.
func (g *GitHub) Build(ctx context.Context, id, mod string, pins map[string]string, building func(int64), save func(io.Reader) error) error {
	if Preferred(mod) == "" || !ValidCommit(pins[mod]) || len(pins) != len(siblings[mod])+1 {
		return errors.New("Invalid mod sources.")
	}
	for _, name := range siblings[mod] {
		if !ValidCommit(pins[name]) {
			return errors.New("Invalid dependency sources.")
		}
	}
	sources, _ := json.Marshal(pins)
	body, _ := json.Marshal(map[string]any{"ref": "main", "inputs": map[string]string{
		"request_id": id, "mod": mod, "sources": string(sources), "tml_version": g.tml,
	}})
	var dispatch struct {
		Run int64 `json:"workflow_run_id"`
	}
	if err := g.json(ctx, actions+"workflows/"+workflow+"/dispatches", body, &dispatch); err != nil {
		return err
	}
	if dispatch.Run <= 0 {
		return errors.New("GitHub did not confirm the workflow run.")
	}
	building(dispatch.Run)
	path := fmt.Sprintf("%sruns/%d", actions, dispatch.Run)
	ticker := time.NewTicker(g.poll)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		var run struct {
			ID                              int64
			Status, Conclusion, Event, Path string
			Title                           string `json:"display_title"`
			Branch                          string `json:"head_branch"`
		}
		if err := g.json(ctx, path, nil, &run); err != nil {
			failures++
			if failures >= 3 {
				return err
			}
			continue
		}
		failures = 0
		// GitHub may include an @ref suffix in workflow run paths.
		file, ref, _ := strings.Cut(run.Path, "@")
		if run.ID != dispatch.Run || file != ".github/workflows/"+workflow || (ref != "" && ref != "main" && ref != "refs/heads/main") ||
			run.Branch != "main" || run.Event != "workflow_dispatch" || run.Title != "Pylon build "+id {
			return errors.New("Unexpected GitHub workflow run.")
		}
		if run.Status != "completed" {
			continue
		}
		if run.Conclusion != "success" {
			return fmt.Errorf("PylonDev build %d did not succeed. See GitHub Actions for details.", dispatch.Run)
		}
		break
	}
	var data struct {
		Artifacts []struct {
			ID           int64
			Name, Digest string
			Expired      bool
		}
	}
	name := "pylon-" + id
	if err := g.json(ctx, path+"/artifacts?name="+name, nil, &data); err != nil {
		return err
	}
	if len(data.Artifacts) != 1 {
		return errors.New("Expected one build artifact.")
	}
	a := data.Artifacts[0]
	if a.Name != name || a.ID <= 0 || a.Expired {
		return errors.New("Missing or expired build artifact.")
	}
	return g.download(ctx, a.ID, a.Digest, mod, save)
}

func (g *GitHub) download(ctx context.Context, id int64, digest, mod string, save func(io.Reader) error) error {
	redirect, err := g.request(ctx, fmt.Sprintf("%sartifacts/%d/zip", actions, id), nil)
	if err != nil {
		return err
	}
	redirect.Body.Close()
	location, err := redirect.Location()
	if redirect.StatusCode != http.StatusFound || err != nil || location.Scheme != "https" || location.User != nil || location.Host == "" {
		return errors.New("GitHub did not provide an artifact download.")
	}
	// A new unauthenticated request keeps the API token off blob storage.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location.String(), nil)
	if err != nil {
		return errors.New("Invalid artifact URL.")
	}
	res, err := g.client.Do(req)
	if err != nil {
		return errors.New("Could not download the build artifact.")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return errors.New("Build artifact download failed.")
	}
	tmp, err := os.CreateTemp("", "pylon-artifact-*.zip")
	if err != nil {
		return errors.New("Cannot buffer the build artifact.")
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	h := sha256.New()
	const maxZip = maxMod + (1 << 20)
	size, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(res.Body, maxZip+1))
	if err != nil || size > maxZip || digest != fmt.Sprintf("sha256:%x", h.Sum(nil)) {
		return errors.New("Build archive size or checksum is invalid.")
	}
	archive, err := zip.NewReader(tmp, size)
	if err != nil || len(archive.File) != 1 {
		return errors.New("Expected a single packaged mod.")
	}
	entry := archive.File[0]
	if entry.Name != mod+".tmod" || !entry.Mode().IsRegular() || entry.UncompressedSize64 == 0 || entry.UncompressedSize64 > maxMod {
		return errors.New("Unexpected mod filename, type or size.")
	}
	file, err := entry.Open()
	if err != nil {
		return errors.New("Cannot open the packaged mod.")
	}
	defer file.Close()
	return save(io.LimitReader(file, maxMod+1))
}
