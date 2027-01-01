package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jedib0t/go-pretty/v6/table"
	"github.com/jedib0t/go-pretty/v6/text"

	"resin/tavernkeep/internal/gamehost"
)

var game = server{"adventure-1", 7777}

func TestBriefHelp(t *testing.T) {
	for _, args := range [][]string{nil, {"help"}, {"-h"}, {"--help"}} {
		var out strings.Builder
		a := app{out: &out}
		if err := a.run(t.Context(), args); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		commands := []string{"status", "start", "stop", "restart", "logs", "console", "worlds", "select", "generate"}
		if len(lines) != len(commands) || strings.Contains(out.String(), "-") {
			t.Fatalf("expected one line per command, no flags: %q", out.String())
		}
		for i, cmd := range commands {
			if !strings.HasPrefix(lines[i], "pylon "+cmd+" ") {
				t.Fatalf("missing %s: %q", cmd, lines[i])
			}
		}
	}
}

func TestStatusTerminalLayout(t *testing.T) {
	a := app{width: 80, color: true}
	rows := []table.Row{
		{"adventure-1", a.state("running"), "7777", "7/16", "1h23m4s", "Adventure_205"},
		{"duels-1", a.state("stopped"), "7791", "-", "-", "世界"},
	}
	result := a.renderStatus(rows)
	if !strings.Contains(result, "World") || !strings.Contains(result, "\x1b[32mrunning") || !strings.HasPrefix(result, "╭") {
		t.Fatal(result)
	}
	lines := strings.Split(result, "\n")
	width := text.StringWidthWithoutEscSequences(lines[0])
	for _, line := range lines {
		if text.StringWidthWithoutEscSequences(line) != width || width > a.width {
			t.Fatalf("misaligned output: %q", result)
		}
	}
	a.width = 40
	narrow := a.renderStatus(rows)
	for _, line := range strings.Split(narrow, "\n") {
		if text.StringWidthWithoutEscSequences(line) > a.width {
			t.Fatalf("too wide: %q", line)
		}
	}
	if !strings.Contains(narrow, "Adventure_205") || !strings.Contains(narrow, "duels-1") {
		t.Fatal(narrow)
	}
}

func TestOfflineHelpAndUsage(t *testing.T) {
	var out strings.Builder
	a := app{out: &out, errOut: io.Discard}
	for _, args := range [][]string{{}, {"--help"}, {"help"}, {"help", "logs"}, {"start", "--help"}, {"restart", "adventure-1", "--help"}, {"completion", "bash"}} {
		out.Reset()
		if err := a.run(t.Context(), append([]string{"--config", "missing"}, args...)); err != nil || out.Len() == 0 {
			t.Errorf("%v: %v", args, err)
		}
	}
	for _, args := range [][]string{{"stop"}, {"start", "adventure-1", "--crimson"}, {"select", "adventure-1"}, {"restart", "adventure-1", "--yes", "others"}} {
		if err := a.run(t.Context(), args); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Errorf("%v should fail before loading configuration", args)
		}
	}
}

func TestWebsiteProbePaths(t *testing.T) {
	const config = "/pylon/config/host.json"
	const socket = "/run/pylon-host/control.sock"
	if !useWebsiteProbe(config, socket) {
		t.Fatal("the installed controller should use the live website feed")
	}
	for _, paths := range [][2]string{
		{"/etc/pylon/host.json", socket},
		{"test/host.json", socket},
		{config, "test/control.sock"},
		{"test/host.json", "test/control.sock"},
	} {
		if useWebsiteProbe(paths[0], paths[1]) {
			t.Errorf("unexpected live probe for %q", paths)
		}
	}
}

func TestConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.json")
	// Operator configs may use custom IDs and ports outside the public list.
	data := `{"servers":[{"id":"sandbox-12","port":65535},{"id":"adventure-1","port":1}]}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := servers(path)
	if err != nil || len(got) != 2 || got[0] != (server{"adventure-1", 1}) || got[1] != (server{"sandbox-12", 65535}) {
		t.Fatalf("custom configuration: %+v, %v", got, err)
	}
	for _, rows := range []string{``, `{"id":"-x","port":1}`, `{"id":"a","port":65536}`, `{"id":"a","port":1},{"id":"a","port":2}`, `{"id":"a","port":1},{"id":"b","port":1}`} {
		if err := os.WriteFile(path, []byte(`{"servers":[`+rows+`]}`), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := servers(path); err == nil {
			t.Fatalf("invalid server config accepted: %s", rows)
		}
	}
}

func TestChangeStateChecks(t *testing.T) {
	for _, tc := range []struct {
		cmd, state string
		allowed    bool
	}{
		{"start", "crashed", true},
		{"start", "generating", false},
		{"stop", "starting", true},
		{"stop", "stopping", false},
		{"restart", "starting", false},
		{"restart", "running", true},
	} {
		var sent string
		a := app{out: io.Discard, errOut: io.Discard, poll: time.Second}
		a.send = func(_ context.Context, r gamehost.Request) (gamehost.Status, error) {
			if r.Action == "host.read" {
				return gamehost.Status{State: tc.state, Revision: "v1", Selected: "world"}, nil
			}
			sent = r.Action
			state := "running"
			if tc.cmd == "stop" {
				state = "stopped"
			}
			return gamehost.Status{State: state, Selected: "world"}, nil
		}
		err := a.change(t.Context(), game, tc.cmd, "", true)
		if tc.allowed && (err != nil || sent != "host."+tc.cmd) || !tc.allowed && (err == nil || sent != "") {
			t.Errorf("%s while %s sent %q, error %v", tc.cmd, tc.state, sent, err)
		}
	}
}

func TestConfirmationAndLostWrite(t *testing.T) {
	for _, tc := range []struct {
		tty    bool
		answer string
		writes int
	}{{false, "adventure-1\n", 0}, {true, "yes\n", 0}, {true, "adventure-1", 0}, {true, "adventure-2\n", 0}, {true, "adventure-1\n", 1}} {
		var reads, writes int
		a := app{in: strings.NewReader(tc.answer), interactive: tc.tty, out: io.Discard, errOut: io.Discard}
		a.send = func(_ context.Context, r gamehost.Request) (gamehost.Status, error) {
			if r.Action == "host.read" {
				reads++
				return gamehost.Status{Revision: "displayed", State: "running"}, nil
			}
			writes++
			if r.Action != "host.restart" || r.Revision != "displayed" || r.Server != game.ID || r.Port != game.Port {
				t.Fatalf("bad request %+v", r)
			}
			return gamehost.Status{}, gamehost.ErrUnavailable
		}
		err := a.change(t.Context(), game, "restart", "", false)
		if err == nil || writes != tc.writes || reads > 1 || (writes == 1 && !errors.Is(err, gamehost.ErrUnavailable)) {
			t.Errorf("%+v reads %d writes %d error %v", tc, reads, writes, err)
		}
	}
}

func TestWorldSelectionAndCompletion(t *testing.T) {
	id := strings.Repeat("a", 64)
	other := id[:12] + strings.Repeat("b", 52)
	named, spaced := strings.Repeat("c", 64), strings.Repeat("d", 64)
	worlds := []gamehost.World{{ID: id, Name: "Same"}, {ID: other, Name: "Same"}, {ID: named, Name: "Adventure_208"}, {ID: spaced, Name: "Old World"}}
	var out strings.Builder
	st := gamehost.Status{State: "stopped", Revision: "v1", Selected: id, Worlds: worlds}
	a := app{out: &out, errOut: io.Discard}
	if err := a.worlds(st, true, false); err != nil || out.String() != id+"\n"+other+"\nAdventure_208\n"+spaced[:12]+"\n" {
		t.Fatalf("ambiguous completion: %q, %v", out.String(), err)
	}
	var writes int
	want := other
	a.send = func(_ context.Context, r gamehost.Request) (gamehost.Status, error) {
		if r.Action != "host.read" {
			writes++
			if r.Action != "host.select" || r.World != want || r.Revision != "v1" {
				t.Fatalf("bad selection %+v", r)
			}
			st.Selected = r.World
		}
		return st, nil
	}
	for _, bad := range []string{"", id[:7], id[:12], "Same", "adventure_208", "../world"} {
		if err := a.change(t.Context(), game, "select", bad, false); err == nil || writes != 0 {
			t.Fatalf("accepted %q", bad)
		}
	}
	if err := a.change(t.Context(), game, "select", other[:13], false); err != nil || writes != 1 {
		t.Errorf("unique selection: %v", err)
	}
	for key, world := range map[string]string{"Adventure_208": named, "Old World": spaced} {
		want, writes = world, 0
		if err := a.change(t.Context(), game, "select", key, false); err != nil || writes != 1 {
			t.Errorf("select %q: %v", key, err)
		}
	}
	writes = 1
	st.State = "running"
	for _, cmd := range []string{"select", "start"} {
		if err := a.change(t.Context(), game, cmd, id, false); err == nil || writes != 1 {
			t.Errorf("%s must leave live games alone", cmd)
		}
	}
}

func TestGenerationWarningDoesNotFailLifecycle(t *testing.T) {
	for _, cmd := range []string{"start", "restart", "stop"} {
		stage, end := cmd+"ing", "running"
		if cmd == "stop" {
			stage, end = "stopping", "stopped"
		}
		st := gamehost.Status{State: stage, Problem: "Atlas settings unavailable", GenerationOnly: true}
		a := app{out: io.Discard, errOut: io.Discard, poll: time.Millisecond}
		a.send = func(_ context.Context, r gamehost.Request) (gamehost.Status, error) {
			if r.Action != "host.read" {
				t.Fatal(r.Action)
			}
			st.State = end
			return st, nil
		}
		if err := a.wait(t.Context(), game, cmd, "", st); err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
	}
}

func TestProgress(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		var out, progress strings.Builder
		replies := []gamehost.Status{{State: "starting"}, {State: "running", Stage: "mods"}, {State: "running", Stage: "liquids"}, {State: "running"}}
		a := app{out: &out, errOut: &progress, progress: terminal, color: terminal, poll: time.Millisecond}
		a.send = func(_ context.Context, r gamehost.Request) (gamehost.Status, error) {
			if r.Action != "host.read" || len(replies) == 0 {
				t.Fatalf("unexpected request: %+v", r)
			}
			st := replies[0]
			replies = replies[1:]
			return st, nil
		}
		if err := a.wait(t.Context(), game, "restart", "", gamehost.Status{State: "restarting"}); err != nil {
			t.Fatal(err)
		}
		if len(replies) > 0 || !strings.Contains(progress.String(), "liquids") || !strings.Contains(out.String(), "running") || strings.Contains(out.String(), "\x1b") != terminal || strings.Contains(progress.String(), "\r") != terminal {
			t.Fatalf("progress %q, output %q", progress.String(), out.String())
		}
		for _, st := range []gamehost.Status{{State: "running", Problem: "save failed"}, {State: "crashed"}, {State: "running", Selected: "changed"}} {
			if err := a.wait(t.Context(), game, "restart", "", st); err == nil {
				t.Fatalf("unexpected success for %+v", st)
			}
		}
	}
}

func TestStatusUsesFreshMatchingProbe(t *testing.T) {
	now := time.Now().UTC()
	rows := fmt.Sprintf(`{"servers":[
  {"id":"adventure-1","port":7777,"state":"online","players":7,"capacity":16,"worldName":"Live","checkedAt":%q},
  {"id":"adventure-2","port":7778,"state":"full","stale":true,"checkedAt":%q},
  {"id":"adventure-3","port":7779,"state":"full","checkedAt":%q}
 ]}`, now.Format(time.RFC3339), now.Format(time.RFC3339), now.Add(-time.Minute).Format(time.RFC3339))
	p := readProbes(strings.NewReader(rows), now)
	if len(p) != 1 || p[game].players != "7/16" {
		t.Fatalf("counts: %v", p)
	}
	var out strings.Builder
	a := app{out: &out, errOut: io.Discard}
	a.send = func(_ context.Context, r gamehost.Request) (gamehost.Status, error) {
		if r.Port != game.Port {
			return gamehost.Status{}, gamehost.ErrUnavailable
		}
		return gamehost.Status{State: "running", Selected: "x", Worlds: []gamehost.World{{ID: "x", Name: "World\x1b[2J\ntest"}}}, nil
	}
	if err := a.status(t.Context(), []server{game, {"duels-1", 7791}}, p, false); !errors.Is(err, gamehost.ErrUnavailable) {
		t.Fatal("missing error")
	}
	if strings.ContainsAny(out.String(), "\x1b[") || !strings.Contains(out.String(), "7/16") || !strings.Contains(out.String(), "unavailable") || !strings.Contains(out.String(), "  Live\n") {
		t.Fatalf("status: %q", out.String())
	}
}

func TestDuelsLiveWorldAndLaunchSave(t *testing.T) {
	s := server{"duels-1", 7791}
	now := time.Now().UTC()
	feed := fmt.Sprintf(`{"servers":[{"id":"duels-1","port":7791,"state":"online","worldName":"Arenas","modeVerified":true,"checkedAt":%q}]}`, now.Format(time.RFC3339Nano))
	probes := readProbes(strings.NewReader(feed), now)
	st := gamehost.Status{State: "running", Selected: "abcd1234", Worlds: []gamehost.World{{ID: "abcd1234", Name: "duelstest2"}}}
	var out strings.Builder
	a := app{out: &out, errOut: io.Discard, send: func(_ context.Context, r gamehost.Request) (gamehost.Status, error) {
		if r.Action != "host.read" || r.Server != s.ID || r.Port != s.Port {
			t.Fatalf("unexpected request: %+v", r)
		}
		return st, nil
	}}
	for _, detail := range []bool{false, true} {
		out.Reset()
		if err := a.status(t.Context(), []server{s}, probes, detail); err != nil {
			t.Fatal(err)
		}
		want := "SERVER STATE PORT PLAYERS UPTIME WORLD duels-1 running 7791 - - Arenas"
		if detail {
			want += " Launch save duelstest2 Save ID abcd1234"
		}
		if got := strings.Join(strings.Fields(out.String()), " "); got != want {
			t.Fatalf("detail=%v: %q", detail, out.String())
		}
	}
	out.Reset()
	if err := a.worlds(st, false, false); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "WORLD ") || !strings.Contains(out.String(), "\n*") || !strings.Contains(out.String(), "duelstest2") {
		t.Fatalf("saved worlds: %q", out.String())
	}
}

func TestStatusWorldFallbacks(t *testing.T) {
	const online = `"state":"online","worldName":"Live"`
	uptime := uint64(10)
	for _, tc := range []struct {
		name, state string
		source      server
		sample      string
		age         time.Duration
		want        string
	}{
		{"legacy", "running", game, online, 0, "7/16 10s Live"},
		{"full", "running", game, `"state":"full"`, 0, "full 10s -"},
		{"no name", "running", game, `"state":"online","worldName":" \n "`, 0, "7/16 10s -"},
		{"offline", "running", game, `"state":"refused","worldName":"Live"`, 0, "- 10s -"},
		{"no feed", "running", game, "", 0, "- 10s -"},
		{"stale", "running", game, online + `,"stale":true`, 0, "- 10s -"},
		{"pre-start", "running", game, online, 12 * time.Second, "- 10s -"},
		{"future", "running", game, online, -time.Second, "- 10s -"},
		{"wrong port", "running", server{game.ID, 7778}, online, 0, "- 10s -"},
		{"wrong id", "running", server{"adventure-2", game.Port}, online, 0, "- 10s -"},
		{"stopped", "stopped", game, online, 0, "- - Saved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes map[server]probe
			if tc.sample != "" {
				now := time.Now().UTC()
				feed := fmt.Sprintf(`{"servers":[{"id":%q,"port":%d,"players":7,"capacity":16,"checkedAt":%q,%s}]}`,
					tc.source.ID, tc.source.Port, now.Add(-tc.age).Format(time.RFC3339Nano), tc.sample)
				probes = readProbes(strings.NewReader(feed), now)
			}
			st := gamehost.Status{State: tc.state, Selected: "x", Worlds: []gamehost.World{{ID: "x", Name: "Saved"}}}
			if st.State == "running" {
				st.Health = &gamehost.Health{UptimeSeconds: &uptime}
			}
			var out strings.Builder
			a := app{out: &out, errOut: io.Discard, send: func(context.Context, gamehost.Request) (gamehost.Status, error) { return st, nil }}
			if err := a.status(t.Context(), []server{game}, probes, true); err != nil {
				t.Fatal(err)
			}
			row := strings.Join(strings.Fields(out.String()), " ")
			suffix := "7777 " + tc.want
			if tc.state == "running" {
				suffix += " Launch save Saved"
			}
			if !strings.HasSuffix(row, suffix+" Save ID x") {
				t.Fatalf("status: %q", out.String())
			}
		})
	}
}

func TestChangeLabelsLaunchSave(t *testing.T) {
	for _, cmd := range []string{"stop", "restart"} {
		var out, prompt strings.Builder
		a := app{in: strings.NewReader(game.ID + "\n"), interactive: true, out: &out, errOut: &prompt, poll: time.Second}
		a.send = func(_ context.Context, r gamehost.Request) (gamehost.Status, error) {
			st := gamehost.Status{State: "running", Selected: "x", Worlds: []gamehost.World{{ID: "x", Name: "Saved"}}}
			if r.Action == "host.stop" {
				st.State = "stopped"
			}
			return st, nil
		}
		if err := a.change(t.Context(), game, cmd, "", false); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(prompt.String(), "Launch save  Saved") || !strings.Contains(out.String(), "Launch save  Saved") {
			t.Errorf("%s: prompt %q, response %q", cmd, prompt.String(), out.String())
		}
	}
}
