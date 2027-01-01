package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"resin/tavernkeep/internal/gamehost"
	"resin/tavernkeep/internal/modbuild"
	"resin/tavernkeep/internal/packs"
)

var buildCommit = strings.Repeat("b", 40)

type fakeBuilder struct {
	started, release, finished chan struct{}
	fail                       bool
}

func (b fakeBuilder) Branches(context.Context, string) ([]string, error) {
	return []string{"main", "erkys-features"}, nil
}
func (b fakeBuilder) Commits(context.Context, string, string) ([]modbuild.Commit, error) {
	return []modbuild.Commit{{SHA: buildCommit, Message: "v1.6"}}, nil
}
func (b fakeBuilder) Build(ctx context.Context, id, mod, branch, commit string, building func(int64), stage func(io.Reader) error) error {
	defer close(b.finished)
	building(42)
	close(b.started)
	select {
	case <-b.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	if b.fail {
		return errors.New("private workflow error")
	}
	return stage(strings.NewReader("tmod-bytes"))
}

type buildHost struct {
	testHost
	staged     chan string
	draft      *packs.Manifest
	stageError error
	applyError error
	disabled   bool
}

func (h *buildHost) Deploy(_ context.Context, mode, actor, contentType string, body io.Reader) (gamehost.Deployment, int, error) {
	if body != nil {
		r := httptest.NewRequest("POST", "/deployments", body)
		r.Header.Set("Content-Type", contentType)
		if r.FormValue("action") == "apply" {
			if h.applyError != nil {
				return gamehost.Deployment{}, 409, h.applyError
			}
			h.staged <- strings.Join([]string{actor, r.FormValue("mode"), "apply", r.FormValue("revision")}, "/")
			return gamehost.Deployment{Mode: mode, Revision: "r3"}, 200, nil
		}
		file, info, err := r.FormFile("files")
		if err != nil {
			return gamehost.Deployment{}, 400, err
		}
		defer file.Close()
		raw, err := io.ReadAll(file)
		if err != nil {
			return gamehost.Deployment{}, 400, err
		}
		h.staged <- strings.Join([]string{actor, r.FormValue("mode"), r.FormValue("action"), r.FormValue("revision"), info.Filename, string(raw)}, "/")
		if h.stageError != nil {
			return gamehost.Deployment{}, 409, h.stageError
		}
		if h.disabled {
			return gamehost.Deployment{Revision: "r2", Staged: &packs.Manifest{Disabled: []packs.Mod{{Name: "Tool", Hash: "disabled"}}}}, 200, nil
		}
		return gamehost.Deployment{Mode: mode, Revision: "r2", Staged: &packs.Manifest{Mods: []packs.Mod{
			{Name: "Pylon", Hash: "other"}, {Name: "PvPAdventure", Hash: "built"}}}}, 200, nil
	}
	return gamehost.Deployment{Mode: mode, Revision: "r", Staged: h.draft}, 200, nil
}

func TestDeployBuiltMod(t *testing.T) {
	f := newWebAuthFixture(t)
	host := &buildHost{staged: make(chan string, 4), disabled: true, stageError: errors.New("stale revision")}
	b := modBuilds{auth: f.auth, host: host}
	job := buildStatus{Mode: "duels", Mod: "Tool", Commit: buildCommit}
	submit := func() error { return b.deploy(t.Context(), webAdminID, "r1", job, strings.NewReader("bytes")) }
	if err := submit(); !errors.Is(err, host.stageError) || len(host.staged) != 1 {
		t.Fatalf("rejected stage must not apply or retry: %v, %d writes", err, len(host.staged))
	}
	<-host.staged
	host.stageError = nil
	if err := submit(); err != nil {
		t.Fatal(err)
	}
	if len(host.staged) != 2 || <-host.staged != webAdminID+"/duels/stage/r1/Tool.tmod/bytes" || <-host.staged != webAdminID+"/duels/apply/r2" {
		t.Fatal("expected one stage and one apply with the new revision")
	}
	var commit string
	if err := f.db.QueryRow("SELECT commit_id FROM mod_builds WHERE hash='disabled'").Scan(&commit); err != nil || commit != buildCommit {
		t.Fatal("missing build for disabled mod", commit, err)
	}
}

func TestModBuildLifecycle(t *testing.T) {
	for _, scenario := range []string{"default", "override", "permission revoked", "unconfigured", "draft exists", "apply fails", "build fails"} {
		t.Run(scenario, func(t *testing.T) {
			f := newWebAuthFixture(t)
			host := &buildHost{staged: make(chan string, 2)}
			if scenario == "draft exists" {
				host.draft = &packs.Manifest{}
			}
			if scenario == "apply fails" {
				host.applyError = errors.New("Wait for the servers.")
			}
			builder := fakeBuilder{started: make(chan struct{}), release: make(chan struct{}), finished: make(chan struct{}), fail: scenario == "build fails"}
			var service modBuilder = builder
			if scenario == "unconfigured" {
				service = nil
			}
			allow := filepath.Join(t.TempDir(), "deploy.txt")
			registerModBuilds(t.Context(), f.adminRoutes, f.auth, host, allow, service)
			admin, player := f.signIn(t, webAdminID), f.signIn(t, webPlayerID)
			const base = "/admin/mod-builds"
			const status = base + "?mode=adventure"
			const branches = base + "/branches?mod=PvPAdventure&hash=built"
			const commits = base + "/commits?mod=PvPAdventure&branch=main"
			post := func(origin, values string, want int) buildStatus {
				t.Helper()
				r := httptest.NewRequest("POST", apiOrigin+base, strings.NewReader(values))
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
				w := f.send(r, admin, origin)
				if w.Code != want {
					t.Fatalf("expected %d, got %d: %s", want, w.Code, w.Body.String())
				}
				var job buildStatus
				if want == 202 && json.Unmarshal(w.Body.Bytes(), &job) != nil {
					t.Fatal(w.Body.String())
				}
				return job
			}
			form := "mode=adventure&revision=r&mod=PvPAdventure&commit=" + buildCommit
			post(webOrigin, form, 403)
			if r := f.request("GET", branches, admin, webOrigin); r.Code != 403 {
				t.Fatal(r.Code)
			}
			if err := os.WriteFile(allow, []byte(webAdminID+"\n"+webPlayerID), 0600); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{status, commits} {
				if r := f.request("GET", path, player, webOrigin); r.Code != 403 {
					t.Fatal(path, r.Code)
				}
			}
			post("", form, 403)
			if scenario == "unconfigured" {
				post(webOrigin, form, 503)
				for _, path := range []string{commits, branches} {
					if w := f.request("GET", path, admin, webOrigin); w.Code != 503 {
						t.Errorf("%s returned %d", path, w.Code)
					}
				}
				if w := f.request("GET", status, admin, webOrigin); w.Code != 200 || w.Body.String() != "null" {
					t.Fatal("build status should be readable without GitHub", w.Code, w.Body)
				}
				return
			}
			if r := f.request("GET", commits, admin, webOrigin); r.Code != 200 || !strings.Contains(r.Body.String(), `"sha":"`+buildCommit+`","message":"v1.6"`) {
				t.Fatal(r.Body.String())
			}
			if r := f.request("GET", branches, admin, webOrigin); r.Code != 200 || !strings.Contains(r.Body.String(), `"branch":"erkys-features"`) || !strings.Contains(r.Body.String(), `"live":""`) || r.Header().Get("Cache-Control") != "private, no-store" {
				t.Fatal(r.Body.String())
			}
			if r := f.request("GET", status, admin, webOrigin); r.Code != 200 || r.Body.String() != "null" {
				t.Fatal(r.Body.String())
			}
			if scenario == "draft exists" {
				post(webOrigin, form, 409)
				return
			}
			post(webOrigin, form+"&mod=Pylon", 400)
			post(webOrigin, strings.TrimSuffix(form, buildCommit)+"main", 400)
			post(webOrigin, form+"&repo=someone/else", 400)
			post(webOrigin, strings.Replace(form, "revision=r", "revision=stale", 1), 409)
			post(webOrigin, strings.Replace(form, "PvPAdventure", "Unknown", 1), 400)
			post(webOrigin, strings.Replace(form, "PvPAdventure", "Duels", 1), 400)
			fields, expected := form, "erkys-features"
			if scenario == "override" {
				fields += "&branch=main"
				expected = "main"
			}
			job := post(webOrigin, fields, 202)
			if job.Status != "queued" || len(job.ID) != 32 || job.Branch != expected || job.Commit != buildCommit {
				t.Fatal(job)
			}
			select {
			case <-builder.started:
			case <-time.After(time.Second * 3):
				t.Fatal("no build")
			}
			post(webOrigin, form, 409)
			get := func() buildStatus {
				t.Helper()
				r := f.request("GET", status, admin, webOrigin)
				var next buildStatus
				if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &next) != nil || next.ID != job.ID || next.RunID != 42 {
					t.Fatal(r.Code, r.Body.String())
				}
				return next
			}
			if get().Status != "building" {
				t.Fatal("no build progress")
			}
			checkHistory := func(want string) {
				t.Helper()
				if err := f.db.Close(); err != nil {
					t.Fatal(err)
				}
				f.open(t)
				var view gamehost.Deployment
				if err := f.auth.history(t.Context(), &view); err != nil || len(view.History) != 1 {
					t.Fatal("build history after restart", view.History, err)
				}
				ev := view.History[0]
				if ev.Actor != webAdminID || ev.Action != "build.request" || ev.Result != want ||
					len(ev.Targets) != 1 || ev.Targets[0] != "adventure/PvPAdventure" {
					t.Fatalf("unexpected build event: %+v", ev)
				}
			}
			if scenario == "permission revoked" {
				if err := os.WriteFile(allow, nil, 0600); err != nil {
					t.Fatal(err)
				}
				close(builder.release)
				select {
				case <-builder.finished:
					if len(host.staged) != 0 {
						t.Fatal("staged after revocation")
					}
				case <-time.After(3 * time.Second):
					t.Fatal("build did not exit after revocation")
				}
				if err := os.WriteFile(allow, []byte(webAdminID), 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				close(builder.release)
			}
			for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
				next := get()
				if next.Status == "deployed" {
					break
				}
				if next.Status == "failed" {
					switch scenario {
					case "apply fails":
						if len(host.staged) != 1 || next.Error != "PvPAdventure is built and staged, but not deployed yet. Wait for the servers." {
							t.Fatal(next)
						}
					case "build fails", "permission revoked":
						if len(host.staged) != 0 {
							t.Fatal("staged a failed build")
						}
					default:
						t.Fatal(next)
					}
					checkHistory("failed")
					return
				}
				if time.Now().After(deadline) {
					t.Fatal(next)
				}
			}
			if len(host.staged) != 2 || <-host.staged != webAdminID+"/adventure/stage/r/PvPAdventure.tmod/tmod-bytes" || <-host.staged != webAdminID+"/adventure/apply/r2" {
				t.Fatal("did not stage and apply the reviewed revision exactly once")
			}
			if r := f.request("GET", branches, admin, webOrigin); !strings.Contains(r.Body.String(), `"live":"`+buildCommit+`"`) {
				t.Fatal("deployed commit is unknown", r.Body.String())
			}
			checkHistory("deployed")
		})
	}
}
