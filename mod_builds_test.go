package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"resin/tavernkeep/internal/gamehost"
	"resin/tavernkeep/internal/modbuild"
	"resin/tavernkeep/internal/packs"
)

var buildCommit = strings.Repeat("b", 40)
var otherCommit = strings.Repeat("c", 40)

type fakeBuilder struct {
	started chan string
	release chan struct{}
	invalid bool
}

func (b fakeBuilder) Branches(context.Context, string) ([]string, error) {
	return []string{"main", "erkys-features"}, nil
}
func (b fakeBuilder) Commits(context.Context, string, string) ([]modbuild.Commit, error) {
	return []modbuild.Commit{{SHA: buildCommit, Message: "v1.6"}}, nil
}
func (b fakeBuilder) Resolve(_ context.Context, mod, branch, commit string, prior map[string]string) (map[string]string, error) {
	pins := map[string]string{mod: commit}
	switch mod {
	case "PvPAdventure", "PvPArenas", "PylonMatch":
		pins["Pylon"] = buildCommit
		if prior["Pylon"] != "" {
			pins["Pylon"] = prior["Pylon"]
		}
	}
	return pins, nil
}
func (b fakeBuilder) Build(ctx context.Context, id, mod string, pins map[string]string, building func(int64), save func(io.Reader) error) error {
	building(42)
	b.started <- mod
	select {
	case <-b.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	if b.invalid {
		return save(strings.NewReader("invalid"))
	}
	return save(bytes.NewReader(buildFixtureMod(mod, pins)))
}

// Minimal tML metadata. Include the sources to distinguish two builds of
// the same mod without shipping or executing a real game assembly.
func buildFixtureMod(name string, pins map[string]string) []byte {
	text := func(s string) string { return string(binary.AppendUvarint(nil, uint64(len(s)))) + s }
	data, _ := json.Marshal(pins)
	info := text("version") + text("1.0") + text("description") + text(string(data)) + text("")
	body := binary.LittleEndian.AppendUint32([]byte(text(name)+text("1.0")), 1)
	body = append(body, text("Info")...)
	for range 2 {
		body = binary.LittleEndian.AppendUint32(body, uint32(len(info)))
	}
	body = append(body, info...)
	digest := sha1.Sum(body)
	header := append([]byte("TMOD"+text("2026.10.3.1")), digest[:]...)
	return append(binary.LittleEndian.AppendUint32(append(header, make([]byte, 256)...), uint32(len(body))), body...)
}

type buildHost struct {
	testHost
	calls      []string
	view       gamehost.Deployment
	stageError error
}

func (h *buildHost) Deploy(_ context.Context, mode, actor, contentType string, body io.Reader) (gamehost.Deployment, int, error) {
	if body == nil {
		h.view.Mode = mode
		return h.view, 200, nil
	}
	r := httptest.NewRequest("POST", "/deployments", body)
	r.Header.Set("Content-Type", contentType)
	fields := []string{actor, r.FormValue("mode"), r.FormValue("action"), r.FormValue("revision")}
	var disabled []packs.Mod
	for _, header := range r.MultipartForm.File["files"] {
		file, err := header.Open()
		if err != nil {
			return gamehost.Deployment{}, 400, err
		}
		raw, err := io.ReadAll(file)
		file.Close()
		if err != nil {
			return gamehost.Deployment{}, 400, err
		}
		mod, err := packs.InspectMod(raw, strings.TrimSuffix(header.Filename, ".tmod"))
		if err != nil {
			return gamehost.Deployment{}, 400, err
		}
		fields = append(fields, header.Filename)
		disabled = append(disabled, mod)
	}
	h.calls = append(h.calls, strings.Join(fields, "/"))
	if h.stageError != nil {
		return gamehost.Deployment{}, 409, h.stageError
	}
	h.view.Revision += "2"
	h.view.Staged = &packs.Manifest{Disabled: disabled}
	return h.view, 200, nil
}

type buildFixture struct {
	*webAuthFixture
	actor   *http.Cookie
	host    *buildHost
	builder *fakeBuilder
	queue   *modBuilds
	allow   string
}

const buildBase = "/admin/mod-builds"

func newBuildFixture(t *testing.T, builder *fakeBuilder) *buildFixture {
	t.Helper()
	web := newWebAuthFixture(t)
	h := &buildHost{view: gamehost.Deployment{Revision: "r"}}
	f := &buildFixture{webAuthFixture: web, host: h, actor: web.signIn(t, webAdminID), allow: filepath.Join(t.TempDir(), "deploy.txt"), builder: builder}
	if err := os.WriteFile(f.allow, []byte(webAdminID+"\n"+webPlayerID), 0600); err != nil {
		t.Fatal(err)
	}
	var service modBuilder
	if builder != nil {
		builder.started = make(chan string, 64)
		builder.release = make(chan struct{})
		service = builder
	}
	f.queue = registerModBuilds(t.Context(), web.adminRoutes, web.auth, h, f.allow, service)
	return f
}

func (f *buildFixture) post(t *testing.T, path, values string, want int) string {
	t.Helper()
	r := httptest.NewRequest("POST", apiOrigin+buildBase+path, strings.NewReader(values))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	w := f.send(r, f.actor, webOrigin)
	if w.Code != want {
		t.Fatalf("%s %s expected %d, got %d: %s", path, values, want, w.Code, w.Body.String())
	}
	return w.Body.String()
}

func buildValues(mode, mod, commit, rev string) string {
	return fmt.Sprintf("intent=build&mode=%s&mod=%s&commit=%s&revision=%s", mode, mod, commit, rev)
}

func (f *buildFixture) start(t *testing.T, mode, mod, commit string) buildStatus {
	t.Helper()
	raw := f.post(t, "", buildValues(mode, mod, commit, f.host.view.Revision), 202)
	var job buildStatus
	if json.Unmarshal([]byte(raw), &job) != nil || len(job.ID) != 32 || job.Commit != commit || job.Branch != modbuild.Preferred(mod) {
		t.Fatal(raw)
	}
	return job
}

func (f *buildFixture) jobs(t *testing.T, mode string) []buildStatus {
	t.Helper()
	r := f.request("GET", buildBase+"?mode="+mode, f.actor, webOrigin)
	var jobs []buildStatus
	if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &jobs) != nil || jobs == nil {
		t.Fatal(r.Code, r.Body.String())
	}
	return jobs
}

func (f *buildFixture) wait(t *testing.T, job buildStatus, status string) buildStatus {
	t.Helper()
	for deadline := time.Now().Add(4 * time.Second); ; time.Sleep(time.Millisecond) {
		list := f.jobs(t, job.Mode)
		for _, j := range list {
			if j.ID == job.ID && j.Status == status {
				return j
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for %s %s, got %+v", job.Mod, status, list)
		}
	}
}

func TestModBuildLifecycle(t *testing.T) {
	f := newBuildFixture(t, &fakeBuilder{})
	f.host.view.Staged = &packs.Manifest{Mods: []packs.Mod{{Name: "AtlasGen", Hash: "uploaded"}}}
	if jobs := f.jobs(t, "adventure"); len(jobs) != 0 {
		t.Fatal(jobs)
	}
	dep := f.start(t, "adventure", "Pylon", otherCommit)
	job := f.start(t, "adventure", "PvPAdventure", buildCommit)
	if job.Status != "queued" || f.start(t, "adventure", "PvPAdventure", buildCommit).ID != job.ID {
		t.Fatal("expected queued and deduplicated job", job)
	}
	for range 2 {
		select {
		case <-f.builder.started:
		case <-time.After(4 * time.Second):
			t.Fatal("expected two parallel jobs")
		}
	}
	if got := f.wait(t, job, "building"); got.Pins["Pylon"] != otherCommit || got.RunID != 42 {
		t.Fatal(got)
	}
	form := "mode=adventure&revision=r&id=" + job.ID
	f.post(t, "/stage", form, 409)
	f.post(t, "/discard", "mode=adventure&id="+job.ID, 409)
	close(f.builder.release)
	job = f.wait(t, job, "ready")
	dep = f.wait(t, dep, "ready")
	if len(f.host.calls) != 0 || job.ExpiresAt < time.Now().Add(23*time.Hour).UnixMilli() || len(job.Hash) != 40 || f.start(t, "adventure", job.Mod, job.Commit).ID != job.ID {
		t.Fatal(job, f.host.calls)
	}
	if list := f.jobs(t, "adventure"); len(list) != 2 || list[0].ID != job.ID || len(f.jobs(t, "duels")) != 0 {
		t.Fatal(list)
	}
	f.post(t, "/stage", strings.Replace(form, "adventure", "duels", 1), 409)
	f.post(t, "/stage", form+"&id="+job.ID, 409)
	f.post(t, "/stage", strings.Replace(form, "revision=r", "revision=old", 1), 409)
	if len(f.host.calls) != 0 {
		t.Fatal(f.host.calls)
	}
	f.host.stageError = errors.New("changed during upload")
	batch := form + "&id=" + dep.ID
	f.post(t, "/stage", batch, 409)
	for _, j := range []buildStatus{job, dep} {
		var commit string
		if err := f.db.QueryRow("SELECT commit_id FROM mod_builds WHERE hash=?", j.Hash).Scan(&commit); err != nil || commit != j.Commit {
			t.Fatal("missing source provenance after race", err, commit)
		}
	}
	f.host.stageError = nil
	raw := f.post(t, "/stage", batch, 200)
	var view gamehost.Deployment
	if json.Unmarshal([]byte(raw), &view) != nil || !view.CanDeploy || view.Revision != "r2" || view.Staged.Disabled[0].Commit != job.Commit {
		t.Fatal(raw)
	}
	want := webAdminID + "/adventure/stage/r/PvPAdventure.tmod/Pylon.tmod"
	if !slices.Equal(f.host.calls, []string{want, want}) {
		t.Fatal("expected a single stage per explicit request", f.host.calls)
	}
	path := buildBase + "/branches?mod=PvPAdventure&hash=" + job.Hash
	if r := f.request("GET", path, f.actor, webOrigin); !strings.Contains(r.Body.String(), `"live":"`+buildCommit+`"`) {
		t.Fatal(r.Body.String())
	}
	f.post(t, "/discard", "mode=adventure&id="+job.ID, 200)
	f.post(t, "/stage", "mode=adventure&revision=r2&id="+job.ID, 409)
	if len(f.jobs(t, "adventure")) != 1 {
		t.Fatal("discard did not remove the job")
	}
}

func TestModBuildAuthAndValidation(t *testing.T) {
	f := newBuildFixture(t, &fakeBuilder{})
	form := buildValues("adventure", "PvPAdventure", buildCommit, "r")
	branches := buildBase + "/branches?mod=PvPAdventure"
	commits := buildBase + "/commits?mod=PvPAdventure&branch=main"
	status := buildBase + "?mode=adventure"
	player := f.signIn(t, webPlayerID)
	for _, path := range []string{status, branches, commits} {
		if r := f.request("GET", path, player, webOrigin); r.Code != 403 {
			t.Fatal(r.Code, path)
		}
	}
	if r := f.request("GET", commits, f.actor, webOrigin); r.Code != 200 || !strings.Contains(r.Body.String(), `"sha":"`+buildCommit+`","message":"v1.6"`) {
		t.Fatal(r.Body.String())
	}
	if r := f.request("GET", branches, f.actor, webOrigin); r.Code != 200 || !strings.Contains(r.Body.String(), `"branch":"erkys-features"`) || !strings.Contains(r.Body.String(), `"live":""`) || r.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal(r.Body.String())
	}
	noService := newBuildFixture(t, nil)
	noService.post(t, "", form, 503)
	if len(noService.jobs(t, "adventure")) != 0 {
		t.Fatal("expected empty list without GitHub")
	}
	for _, path := range []string{branches, commits} {
		if w := noService.request("GET", path, noService.actor, webOrigin); w.Code != 503 {
			t.Fatal(path, w.Code)
		}
	}
	for _, invalid := range []string{
		strings.TrimPrefix(form, "intent=build&"),
		strings.Replace(form, "intent=build", "intent=deploy", 1),
		form + "&mod=Pylon", form + "&repo=someone/else", form + "&branch=%00", form + "&intent=build", form + "&id=x",
		strings.Replace(form, buildCommit, "main", 1),
		strings.Replace(form, "PvPAdventure", "Unknown", 1),
		strings.Replace(form, "PvPAdventure", "Duels", 1),
	} {
		f.post(t, "", invalid, 400)
	}
	f.post(t, "", strings.Replace(form, "revision=r", "revision=stale", 1), 409)
	f.post(t, "/stage", "mode=adventure&revision=r", 400)
	f.post(t, "/stage", "mode=adventure&revision=r&id=x&action=apply", 400)
	f.post(t, "/discard", "mode=adventure&id=x&id=y", 400)
	for _, path := range []string{"", "/stage", "/discard"} {
		r := httptest.NewRequest("POST", apiOrigin+buildBase+path, strings.NewReader(form))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if w := f.send(r, f.actor, ""); w.Code != 403 {
			t.Fatal("unexpected cross-origin success", path, w.Code)
		}
	}
	var job buildStatus
	raw := f.post(t, "", form+"&branch=main", 202)
	if json.Unmarshal([]byte(raw), &job) != nil || job.Branch != "main" {
		t.Fatal(raw)
	}
	<-f.builder.started
	if err := os.WriteFile(f.allow, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", "/stage", "/discard"} {
		f.post(t, path, form, 403)
	}
	if w := f.request("GET", status, f.actor, webOrigin); w.Code != 403 {
		t.Fatal("exposed builds", w.Code)
	}
	close(f.builder.release)
	for deadline := time.Now().Add(4 * time.Second); ; time.Sleep(time.Millisecond) {
		f.queue.mu.Lock()
		running := f.queue.running
		f.queue.mu.Unlock()
		if running == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("permission check did not stop build")
		}
	}
	if err := os.WriteFile(f.allow, []byte(webAdminID), 0600); err != nil {
		t.Fatal(err)
	}
	if got := f.wait(t, job, "failed"); !strings.Contains(got.Error, "revoked") || got.Hash != "" {
		t.Fatal(got)
	}
	if len(f.host.calls) != 0 {
		t.Fatal("host write after revocation")
	}
}

func TestModBuildGlobalQueue(t *testing.T) {
	f := newBuildFixture(t, &fakeBuilder{})
	for _, mode := range []string{"adventure", "arenas", "duels"} {
		f.start(t, mode, "Pylon", buildCommit)
	}
	for range buildParallelism {
		select {
		case <-f.builder.started:
		case <-time.After(4 * time.Second):
			t.Fatal("expected three parallel builds")
		}
	}
	discard := f.start(t, "adventure", "AtlasGen", buildCommit)
	next := f.start(t, "duels", "Duels", buildCommit)
	if len(f.builder.started) != 0 || f.jobs(t, "duels")[0].Status != "queued" {
		t.Fatal("global concurrency exceeded")
	}
	f.post(t, "/discard", "mode=adventure&id="+discard.ID, 200)
	f.builder.release <- struct{}{}
	select {
	case mod := <-f.builder.started:
		if mod != "Duels" {
			t.Fatal(mod)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("queue stalled")
	}
	close(f.builder.release)
	f.wait(t, next, "ready")
	f.wait(t, f.jobs(t, "arenas")[0], "ready")
	f.wait(t, f.jobs(t, "adventure")[0], "ready")
	f.wait(t, f.jobs(t, "duels")[1], "ready")
}

func TestModBuildPinConflict(t *testing.T) {
	f := newBuildFixture(t, &fakeBuilder{})
	close(f.builder.release)
	first := f.wait(t, f.start(t, "adventure", "PvPAdventure", buildCommit), "ready")
	f.post(t, "/stage", "mode=adventure&revision=r&id="+first.ID, 200)
	dep := f.wait(t, f.start(t, "adventure", "Pylon", otherCommit), "ready")
	form := "mode=adventure&revision=r2&id=" + dep.ID
	if raw := f.post(t, "/stage", form+"&id="+first.ID, 409); !strings.Contains(raw, "different commits of Pylon") {
		t.Fatal(raw)
	}
	f.post(t, "/discard", "mode=adventure&id="+first.ID, 200)
	if raw := f.post(t, "/stage", form, 409); !strings.Contains(raw, "different commits of Pylon") {
		t.Fatal("lost pins of previously staged draft", raw)
	}
	if len(f.host.calls) != 1 {
		t.Fatal(f.host.calls)
	}
	rebuilt := f.wait(t, f.start(t, "adventure", first.Mod, first.Commit), "ready")
	if rebuilt.Pins[dep.Mod] != dep.Commit || rebuilt.Hash == first.Hash {
		t.Fatal(rebuilt)
	}
	f.post(t, "/stage", form+"&id="+rebuilt.ID, 200)
}

func TestModBuildExpiryAndIntegrity(t *testing.T) {
	f := newBuildFixture(t, &fakeBuilder{})
	close(f.builder.release)
	j := f.wait(t, f.start(t, "duels", "Pylon", buildCommit), "ready")
	f.queue.mu.Lock()
	entry := f.queue.find(webAdminID, "duels", j.ID)
	file := entry.artifact.file
	f.queue.mu.Unlock()
	if _, err := file.WriteAt([]byte("X"), 0); err != nil {
		t.Fatal(err)
	}
	form := "mode=duels&revision=r&id=" + j.ID
	if got := f.post(t, "/stage", form, 409); !strings.Contains(got, "cached Pylon") {
		t.Fatal(got)
	}
	if err := os.WriteFile(f.idsFile, []byte(webAdminID+"\n"+webPlayerID), 0600); err != nil {
		t.Fatal(err)
	}
	f.actor = f.signIn(t, webPlayerID)
	if list := f.jobs(t, "duels"); len(list) != 0 {
		t.Fatal("exposed another user's jobs", list)
	}
	f.post(t, "/stage", form, 409)
	f.post(t, "/discard", "mode=duels&id="+j.ID, 409)
	f.actor = f.signIn(t, webAdminID)
	f.queue.mu.Lock()
	entry.ExpiresAt = 1
	f.queue.mu.Unlock()
	if list := f.jobs(t, "duels"); len(list) != 0 {
		t.Fatal(list)
	}
	if _, err := file.Stat(); err == nil {
		t.Fatal("expired file still open")
	}
	f.post(t, "/stage", form, 409)
	if len(f.host.calls) != 0 {
		t.Fatal(f.host.calls)
	}
}

func TestModBuildInvalidArtifact(t *testing.T) {
	f := newBuildFixture(t, &fakeBuilder{invalid: true})
	close(f.builder.release)
	j := f.wait(t, f.start(t, "duels", "Pylon", buildCommit), "failed")
	if j.Hash != "" || j.Error == "" {
		t.Fatal(j)
	}
	f.post(t, "/stage", "mode=duels&revision=r&id="+j.ID, 409)
	f.post(t, "/discard", "mode=duels&id="+j.ID, 200)
}

func TestModBuildIdenticalOutputKeepsFirstSource(t *testing.T) {
	f := newBuildFixture(t, &fakeBuilder{})
	close(f.builder.release)
	j := f.wait(t, f.start(t, "duels", "Pylon", otherCommit), "ready")
	if _, err := f.db.Exec("INSERT INTO mod_builds(hash,commit_id) VALUES(?,?)", j.Hash, buildCommit); err != nil {
		t.Fatal(err)
	}
	f.post(t, "/stage", "mode=duels&revision=r&id="+j.ID, 200)
	var commit string
	var count int
	err := f.db.QueryRow("SELECT commit_id,(SELECT count(*) FROM mod_build_pins WHERE hash=?) FROM mod_builds WHERE hash=?", j.Hash, j.Hash).Scan(&commit, &count)
	if err != nil || commit != buildCommit || count != 0 {
		t.Fatal("overwrote the canonical build", err, commit, count)
	}
}

func TestModBuildHistoryFailureStopsStage(t *testing.T) {
	f := newBuildFixture(t, &fakeBuilder{})
	close(f.builder.release)
	j := f.wait(t, f.start(t, "duels", "Pylon", buildCommit), "ready")
	if _, err := f.db.Exec("DROP TABLE mod_build_pins"); err != nil {
		t.Fatal(err)
	}
	f.post(t, "/stage", "mode=duels&revision=r&id="+j.ID, 409)
	var count int
	if err := f.db.QueryRow("SELECT count(*) FROM mod_builds").Scan(&count); err != nil || count != 0 || len(f.host.calls) != 0 {
		t.Fatal("stage partially persisted", err, count, f.host.calls)
	}
}
