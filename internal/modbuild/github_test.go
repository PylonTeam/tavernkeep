package modbuild

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) *http.Response

func (rt roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return rt(req), nil }
func reply(code int, data string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(data))}
}
func archive(t *testing.T, files ...string) string {
	t.Helper()
	var b bytes.Buffer
	writer := zip.NewWriter(&b)
	for _, key := range files {
		f, err := writer.Create(key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(f, "packaged mod"); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestPinnedGitHubBuild(t *testing.T) {
	for _, test := range []string{"success", "branch removed", "commit not on branch", "build failed", "other run", "checksum mismatch", "wrong file", "extra file", "artifact expired", "access denied", "no run ID"} {
		t.Run(test, func(t *testing.T) {
			const id = "89abcdef0123456789abcdef01234567"
			const payload = "PvPAdventure.tmod"
			data := archive(t, payload)
			if test == "extra file" {
				data = archive(t, payload, "extra")
			}
			if test == "wrong file" {
				data = archive(t, "Pylon.tmod")
			}
			digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(data)))
			if test == "checksum mismatch" {
				digest = "sha256:wrong"
			}
			main, feature, tip, chosen := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)
			g := New("v2026.10.3.1", "read-token", "actions-token")
			g.poll = time.Millisecond
			polls, dispatches, stages := 0, 0, 0
			g.client.Transport = roundTrip(func(req *http.Request) *http.Response {
				if req.URL.Host == "objects.example.org" {
					if req.Header.Get("Authorization") != "" {
						t.Fatal("credential sent to storage")
					}
					return reply(200, data)
				}
				path := strings.TrimPrefix(req.URL.Path, "/repos/PylonTeam/")
				token := "read-token"
				if strings.HasPrefix(path, actions) {
					token = "actions-token"
				}
				if req.URL.Host != "api.github.com" || req.Header.Get("Authorization") != "Bearer "+token || req.Header.Get("X-GitHub-Api-Version") != "2026-03-10" {
					t.Fatal(path)
				}
				if strings.HasSuffix(path, "/branches") {
					if test == "access denied" {
						return reply(403, "private server response")
					}
					return reply(200, fmt.Sprintf(`[{"name":"main","commit":{"sha":"%s"}},{"name":"erkys-features","commit":{"sha":"%s"}},{"name":"test/build","commit":{"sha":"%s"}}]`, main, feature, tip))
				}
				if strings.HasSuffix(path, "/tags") {
					return reply(200, fmt.Sprintf(`[{"name":"v1.6","commit":{"sha":"%s"}}]`, chosen))
				}
				if path == "PvPAdventure/commits" {
					if req.URL.Query().Get("sha") != tip {
						t.Fatal(req.URL)
					}
					return reply(200, fmt.Sprintf(`[{"sha":"%s","commit":{"message":"tip"}},{"sha":"%s","commit":{"message":"v1.6"}}]`, tip, chosen))
				}
				switch path {
				case actions + "workflows/build-server-mod.yml/dispatches":
					dispatches++
					var body struct {
						Ref    string
						Inputs map[string]string
					}
					var pins map[string]string
					if req.Method != "POST" || json.NewDecoder(req.Body).Decode(&body) != nil || body.Ref != "main" || body.Inputs["request_id"] != id || body.Inputs["mod"] != "PvPAdventure" || body.Inputs["tml_version"] != "v2026.10.3.1" || json.Unmarshal([]byte(body.Inputs["sources"]), &pins) != nil {
						t.Fatal(body)
					}
					if len(pins) != 5 || pins["PvPAdventure"] != chosen || pins["PvPFramework"] != feature || pins["ErkySSC"] != main || pins["PylonMatch"] != main || pins["Pylon"] != main {
						t.Fatal(pins)
					}
					if test == "no run ID" {
						return reply(200, "{}")
					}
					return reply(200, `{"workflow_run_id":123}`)
				case actions + "runs/123":
					polls++
					state, conclusion, title := "in_progress", "", "Pylon build "+id
					if polls > 1 {
						state, conclusion = "completed", "success"
					}
					if test == "build failed" {
						conclusion = "failure"
					}
					if test == "other run" {
						title = "a different build"
					}
					if polls > 2 {
						t.Fatal("unbounded polling")
					}
					file := ".github/workflows/build-server-mod.yml"
					if polls == 1 {
						file += "@main"
					}
					return reply(200, fmt.Sprintf(`{"id":123,"path":%q,"head_branch":"main","event":"workflow_dispatch","display_title":%q,"status":%q,"conclusion":%q}`, file, title, state, conclusion))
				case actions + "runs/123/artifacts":
					if req.URL.Query().Get("name") != "pylon-"+id {
						t.Fatal(req.URL)
					}
					return reply(200, fmt.Sprintf(`{"artifacts":[{"id":456,"name":"pylon-%s","digest":%q,"expired":%t}]}`, id, digest, test == "artifact expired"))
				case actions + "artifacts/456/zip":
					res := reply(302, "")
					res.Header.Set("Location", "https://objects.example.org/signed")
					return res
				default:
					t.Fatal(path)
					return nil
				}
			})
			branch := "test/build"
			if test == "branch removed" {
				branch = "unknown"
			}
			commit := chosen
			if test == "commit not on branch" {
				commit = main
			}
			pins, err := g.Resolve(t.Context(), "PvPAdventure", branch, commit, nil)
			if err == nil {
				err = g.Build(t.Context(), id, "PvPAdventure", pins, func(run int64) {
					if run != 123 {
						t.Fatal(run)
					}
				}, func(r io.Reader) error {
					stages++
					got, err := io.ReadAll(r)
					if err != nil || string(got) != "packaged mod" {
						t.Fatal(err, string(got))
					}
					return nil
				})
			}
			if test == "success" {
				if err != nil || stages != 1 || dispatches != 1 || polls != 2 {
					t.Fatal(err, stages, dispatches, polls)
				}
			} else if err == nil || stages != 0 || dispatches > 1 || strings.Contains(err.Error(), "private server response") {
				t.Fatal(err, stages)
			}
		})
	}
}

func TestCatalogAndPagination(t *testing.T) {
	if New("latest", "read", "write") != nil || New("v2026.10.3", "read", "write") != nil || New("v2026.10.3.1", "", "write") != nil {
		t.Fatal("invalid configuration")
	}
	g := New("v2026.10.3.1", "read", "write")
	calls := 0
	g.client.Transport = roundTrip(func(req *http.Request) *http.Response {
		calls++
		if req.URL.Query().Get("page") != fmt.Sprint(calls) {
			t.Fatal(req.URL)
		}
		var list []string
		for i := range 100 {
			name := fmt.Sprintf("branch-%d", i)
			if calls == 2 {
				name = "main"
			}
			list = append(list, fmt.Sprintf(`{"name":%q,"commit":{"sha":"%040x"}}`, name, i+1))
			if calls == 2 {
				break
			}
		}
		return reply(200, "["+strings.Join(list, ",")+"]")
	})
	if _, err := g.Branches(context.Background(), "../OtherRepo"); err == nil || calls != 0 {
		t.Fatal("unknown repo")
	}
	names, err := g.Branches(t.Context(), "Pylon")
	if err != nil || len(names) != 101 || calls != 2 || !slices.Contains(names, "main") {
		t.Fatal(err, len(names))
	}
}

func TestResolveReusesOnlyVerifiedDependencies(t *testing.T) {
	g := New("v2026.10.3.1", "read", "write")
	tip, dependency := strings.Repeat("a", 40), strings.Repeat("b", 40)
	g.client.Transport = roundTrip(func(req *http.Request) *http.Response {
		switch strings.TrimPrefix(req.URL.Path, "/repos/PylonTeam/PylonMatch/") {
		case "branches":
			return reply(200, fmt.Sprintf(`[{"name":"main","commit":{"sha":"%s"}}]`, tip))
		case "commits":
			return reply(200, fmt.Sprintf(`[{"sha":"%s"}]`, tip))
		case "tags":
			return reply(200, "[]")
		}
		t.Fatal("unexpected dependency lookup or dispatch", req.URL)
		return nil
	})
	prior := map[string]string{"Pylon": dependency, "PylonMatch": dependency, "Duels": dependency}
	pins, err := g.Resolve(t.Context(), "PylonMatch", "main", tip, prior)
	if err != nil || len(pins) != 2 || pins["PylonMatch"] != tip || pins["Pylon"] != dependency {
		t.Fatal(err, pins)
	}
	if _, err := g.Resolve(t.Context(), "PylonMatch", "main", dependency, prior); err == nil {
		t.Fatal("inherited pins may not bypass branch verification")
	}
	if err := g.Build(t.Context(), "id", "PylonMatch", prior, nil, nil); err == nil {
		t.Fatal("unexpected dependency allowed")
	}
}

func TestCommits(t *testing.T) {
	g := New("v2026.10.3.1", "read", "write")
	tip := strings.Repeat("a", 40)
	g.client.Transport = roundTrip(func(req *http.Request) *http.Response {
		switch strings.TrimPrefix(req.URL.Path, "/repos/PylonTeam/Reese/") {
		case "branches":
			return reply(200, fmt.Sprintf(`[{"name":"main","commit":{"sha":"%s"}}]`, tip))
		case "tags":
			return reply(200, fmt.Sprintf(`[{"name":"v2","commit":{"sha":"%s"}},{"name":"v1","commit":{"sha":"%[1]s"}}]`, tip))
		}
		return reply(200, fmt.Sprintf(`[{"sha":"%s","commit":{"message":"Title\n\nBody","author":{"name":"Erky","date":"2026-12-31T17:00:00Z"}},"author":{"avatar_url":"https://avatars.example.org/1"}},
			{"sha":"%s","commit":{"message":"Old","author":{"name":"Guest","date":"2026-12-01T00:00:00Z"}},"author":null}]`, tip, strings.Repeat("b", 40)))
	})
	list, err := g.Commits(t.Context(), "Reese", "main")
	if err != nil || len(list) != 2 {
		t.Fatal(err, list)
	}
	if c := list[0]; c.Message != "Title" || c.Author != "Erky" || c.Avatar == "" || c.Date.Hour() != 17 || !slices.Equal(c.Tags, []string{"v1", "v2"}) {
		t.Fatal(c)
	}
	if c := list[1]; c.Author != "Guest" || c.Avatar != "" || c.Tags != nil {
		t.Fatal(c)
	}
	if _, err := g.Commits(t.Context(), "Reese", "gone"); err == nil {
		t.Fatal("missing branch")
	}
}
