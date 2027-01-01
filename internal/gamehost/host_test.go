package gamehost

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"resin/tavernkeep/internal/worldgen"
)

// Never call the machine's service manager during a unit test.
type fakeUnit struct {
	mu       sync.Mutex
	state    unitStatus
	actions  []string
	failStop bool
}

func (f *fakeUnit) command(_ context.Context, id, op string) (unitStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if op != "show" {
		f.actions = append(f.actions, op)
	}
	switch op {
	case "start":
		f.state = unitStatus{state: "running", invocation: fmt.Sprint(len(f.actions))}
	case "stop":
		if f.failStop {
			f.state = unitStatus{state: "crashed", result: "exit-code"}
		} else {
			f.state = unitStatus{state: "stopped", result: "success"}
		}
	case "show":
	default:
		panic("unknown operation")
	}
	return f.state, nil
}
func (f *fakeUnit) operations() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.actions, ",")
}
func stub(h *Host) *fakeUnit {
	f := &fakeUnit{state: unitStatus{state: "stopped", result: "success"}}
	h.unit = f.command
	return f
}

func fixture(t *testing.T) (*Host, Server) {
	t.Helper()
	dir := t.TempDir()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	s := Server{ID: "test-1", Port: port, WorldDir: dir, InitialWorld: "First.wld", AllowGeneration: true,
		Launch: worldgen.Host{Executable: filepath.Join(dir, "fixture"), Dir: dir}}
	for _, name := range []string{"First.wld", "First.twld", "First.wld.bak", "Second world.wld", "hidden.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	h, err := New(Config{Generator: &s.Launch, Servers: []Server{s}})
	if err != nil {
		t.Fatal(err)
	}
	stub(h)
	t.Cleanup(h.Close)
	return h, s
}
func (s Server) request(action string, state Status) Request {
	return Request{Server: s.ID, Port: s.Port, Action: "host." + action, Edit: Edit{Revision: state.Revision}}
}
func require(t *testing.T, h *Host, r Request) Status {
	t.Helper()
	got, err := h.Apply(r)
	if err != nil {
		t.Fatalf("%s: %v", r.Action, err)
	}
	return got
}
func waitFor(t *testing.T, h *Host, s Server, state string) Status {
	t.Helper()
	until := time.Now().Add(15 * time.Second)
	for {
		st := require(t, h, s.request("read", Status{}))
		if st.State == state {
			return st
		}
		if time.Now().After(until) {
			t.Fatalf("timeout waiting for %s, got %+v", state, st)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHostControlChecks(t *testing.T) {
	h, s := fixture(t)
	unit := stub(h)
	unit.state.state = "starting"
	st := require(t, h, Request{Server: s.ID, Port: s.Port, Action: "host.read", Edit: Edit{Revision: "old"}})
	// Target and revision checks take precedence over busy-state errors.
	for _, tc := range []struct {
		action, revision, message string
	}{
		{"info", "old", "Host information is read-only."},
		{"restart", "old", "Server state changed. Refresh and try again."},
		{"restart", st.Revision, "The server is not running."},
		{"start", st.Revision, "Wait until the server has stopped."},
		{"generate", st.Revision, "Wait until the server has stopped."},
		{"unknown", st.Revision, "Unknown host action."},
	} {
		r := s.request(tc.action, Status{Revision: tc.revision})
		if _, err := h.Apply(r); err == nil || err.Error() != tc.message {
			t.Errorf("%s returned %v, want %q", tc.action, err, tc.message)
		}
	}
	// A direct socket client may include unused known fields on writes.
	stop := s.request("stop", st)
	stop.World = "unused"
	require(t, h, stop)
	waitFor(t, h, s, "stopped")
	if got := unit.operations(); got != "stop" {
		t.Fatal(got)
	}
}

func TestLifecycle(t *testing.T) {
	h, s := fixture(t)
	f := stub(h)
	initial := waitFor(t, h, s, "stopped")
	if len(initial.Worlds) != 2 || initial.Selected == "" {
		t.Fatal(initial)
	}
	for _, id := range []string{"../other.wld", "First.wld", ""} {
		r := s.request("select", initial)
		r.World = id
		if _, err := h.Apply(r); err == nil {
			t.Fatalf("accepted %q", id)
		}
	}
	sel := s.request("select", initial)
	for _, w := range initial.Worlds {
		if w.Name == "Second world" {
			sel.World = w.ID
		}
	}
	st := require(t, h, sel)
	if _, err := h.Apply(s.request("start", initial)); err == nil {
		t.Fatal("stale start")
	}
	require(t, h, s.request("start", st))
	running := waitFor(t, h, s, "running")
	if running.State != "running" {
		t.Fatal(running)
	}
	for _, action := range []string{"start", "select", "generate", "shell"} {
		if _, err := h.Apply(s.request(action, running)); err == nil {
			t.Fatalf("unexpected %s", action)
		}
	}
	require(t, h, s.request("restart", running))
	restarted := waitFor(t, h, s, "running")
	if _, err := h.Apply(s.request("stop", running)); err == nil {
		t.Fatal("old stop applied to new process")
	}
	require(t, h, s.request("stop", restarted))
	stopped := waitFor(t, h, s, "stopped")
	if stopped.Problem != "" {
		t.Fatal(stopped.Problem)
	}
	if f.operations() != "start,stop,start,stop" {
		t.Fatal(f.operations())
	}
	h2, err := New(h.config)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	h2.unit = f.command
	restored := waitFor(t, h2, s, "stopped")
	if restored.Selected != st.Selected || restored.Revision == st.Revision {
		t.Fatal("bad restore", restored)
	}
}

func TestGenerationAndRollback(t *testing.T) {
	h, s := fixture(t)
	st := waitFor(t, h, s, "stopped")
	opts := &worldgen.Options{Name: "Third", Size: "medium", Difficulty: "expert", Evil: "random"}
	r := s.request("generate", st)
	r.Options = opts
	bad := *opts
	bad.Name = "../unsafe"
	r.Options = &bad
	if _, err := h.Apply(r); err == nil {
		t.Fatal("accepted unsafe name")
	}
	bad.Name = "First"
	if _, err := h.Apply(r); err == nil {
		t.Fatal("accepted the name of an existing world")
	}
	r.Options = opts
	ready := make(chan struct{})
	progress := make(chan struct{})
	h.generate = func(ctx context.Context, dir string, o worldgen.Options, _ worldgen.Host, _ string, report func(worldgen.Progress)) error {
		report(worldgen.Progress{Overall: 36.2, Current: 77, Message: "Generating large caves", Evil: o.Evil})
		close(progress)
		select {
		case <-ready:
		case <-ctx.Done():
			return ctx.Err()
		}
		for _, ext := range []string{".wld", ".twld"} {
			if err := os.WriteFile(filepath.Join(dir, o.Name+ext), []byte("new"), 0600); err != nil {
				return err
			}
		}
		return nil
	}
	busy := require(t, h, r)
	if busy.State != "generating" || busy.Generation == nil || busy.Generation.Evil != opts.Evil {
		t.Fatal(busy)
	}
	select {
	case <-progress:
	case <-time.After(5 * time.Second):
		t.Fatal("no progress")
	}
	now := require(t, h, s.request("read", Status{}))
	if now.Revision != busy.Revision || now.Generation == nil || now.Generation.Overall != 36.2 || now.Generation.Current != 77 || busy.Generation.Message != "" {
		t.Fatalf("bad progress snapshot: %+v", now)
	}
	if now.Operation.ID != busy.Operation.ID || now.Operation.Kind != "generate" || now.Operation.Steps[1].State != "running" || busy.Operation.Steps[1].State != "pending" {
		t.Fatalf("generation timing lost or mutated: %+v", now.Operation)
	}
	if _, err := h.Apply(s.request("start", busy)); err == nil {
		t.Fatal("started during world generation")
	}
	close(ready)
	next := waitFor(t, h, s, "stopped")
	if len(next.Worlds) != 3 || next.Selected == st.Selected || next.Problem != "" || next.Generation != nil {
		t.Fatal(next)
	}
	if next.Operation.State != "complete" || next.Operation.ID != now.Operation.ID || next.Operation.Steps[len(next.Operation.Steps)-1].State != "complete" {
		t.Fatalf("world selection was not included in timing: %+v", next.Operation)
	}
	for _, ext := range []string{".wld", ".twld"} {
		b, _ := os.ReadFile(filepath.Join(s.WorldDir, "First"+ext))
		if string(b) != "original" {
			t.Fatal("lost original", ext)
		}
		if b, _ := os.ReadFile(filepath.Join(s.WorldDir, "Third"+ext)); string(b) != "new" {
			t.Fatal("world not saved under its own name", ext)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(s.WorldDir, ".creating-*")); len(left) != 0 {
		t.Fatal("kept temporary files", left)
	}
	back := s.request("select", next)
	back.World = st.Selected
	restored := require(t, h, back)
	h.generate = func(context.Context, string, worldgen.Options, worldgen.Host, string, func(worldgen.Progress)) error {
		return errors.New("test generation failure")
	}
	opts.Name = "Fourth"
	r.Revision = restored.Revision
	require(t, h, r)
	failed := waitFor(t, h, s, "stopped")
	if failed.Selected != st.Selected || failed.Problem == "" || len(failed.Worlds) != 3 || failed.Generation != nil {
		t.Fatal(failed)
	}
	if failed.Operation.ID == next.Operation.ID || failed.Operation.State != "failed" || failed.Operation.Steps[1].State != "failed" {
		t.Fatalf("lost generation failure: %+v", failed.Operation)
	}
}

func TestOnlyTopLevelWorldsAreSelectable(t *testing.T) {
	h, s := fixture(t)
	for _, sub := range []string{"Backups", ".creating-test", "PylonWorlds/world-old"} {
		dir := filepath.Join(s.WorldDir, sub)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "Other.wld"), []byte("ignored"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	st := waitFor(t, h, s, "stopped")
	if len(st.Worlds) != 2 || st.Selected != fmt.Sprintf("%x", sha256.Sum256([]byte("First.wld"))) {
		t.Fatal(st)
	}
}

func TestDeleteWorld(t *testing.T) {
	h, s := fixture(t)
	for _, ext := range []string{".twld", ".wld.bak", ".twld.bak", ".wld.bak2", ".twld.bak2"} {
		if err := os.WriteFile(filepath.Join(s.WorldDir, "Second world"+ext), []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	st := waitFor(t, h, s, "stopped")
	for _, id := range []string{st.Selected, "First.wld", ""} {
		r := s.request("delete", st)
		r.World = id
		if _, err := h.Apply(r); err == nil {
			t.Fatalf("deleted %q", id)
		}
	}
	for _, w := range st.Worlds {
		if w.ID == st.Selected {
			continue
		}
		r := s.request("delete", st)
		r.World = w.ID
		next := require(t, h, r)
		if len(next.Worlds) != len(st.Worlds)-1 || next.Selected != st.Selected || next.Revision == st.Revision {
			t.Fatal(next)
		}
		if _, err := h.Apply(r); err == nil {
			t.Fatal("stale delete")
		}
		st = next
	}
	left, err := os.ReadDir(s.WorldDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range left {
		names = append(names, e.Name())
	}
	if got := strings.Join(names, ","); got != "First.twld,First.wld,First.wld.bak,hidden.txt" {
		t.Fatal(got)
	}
}

func TestSocketAndRaces(t *testing.T) {
	h, s := fixture(t)
	f := stub(h)
	path := filepath.Join(t.TempDir(), "control")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: h}
	defer server.Close()
	go server.Serve(l)
	client := NewClient(path)
	read := s.request("read", Status{})
	st, err := client.Send(context.Background(), read)
	if err != nil || len(st.Worlds) != 2 {
		t.Fatal(st, err)
	}
	read.Port++
	if _, err := client.Send(context.Background(), read); err == nil {
		t.Fatal("wrong port accepted")
	}
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := client.Send(context.Background(), s.request("start", st))
			results <- err
		}()
	}
	wg.Wait()
	if (<-results == nil) == (<-results == nil) {
		t.Fatal("expected exactly one accepted start")
	}
	status, err := client.Send(context.Background(), s.request("read", Status{}))
	if err != nil || status.Operation == nil || status.Operation.Kind != "start" || len(status.Operation.Steps) == 0 {
		t.Fatalf("missing controller timeline: %+v, %v", status.Operation, err)
	}
	h.Close()
	if f.operations() != "start" {
		t.Fatal("controller shut down a game", f.operations())
	}
	h2, err := New(h.config)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	h2.unit = f.command
	h2.AutoStart()
	if current := waitFor(t, h2, s, "running"); current.Revision == st.Revision || f.operations() != "start" {
		t.Fatal("controller lost game", current, f.operations())
	}
}

func TestForeignListenerAndSymlinks(t *testing.T) {
	h, s := fixture(t)
	if os.Symlink(filepath.Join(s.WorldDir, "First.wld"), filepath.Join(s.WorldDir, "linked.wld")) == nil {
		st := waitFor(t, h, s, "stopped")
		if len(st.Worlds) != 2 {
			t.Fatal("listed symlink")
		}
	}
	l, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", s.Port))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := h.Apply(s.request("start", waitFor(t, h, s, "stopped"))); err == nil {
		t.Fatal("launched on someone else's listener")
	}
}

func TestUnavailableWorldDirectory(t *testing.T) {
	h, s := fixture(t)
	if _, err := New(Config{Generator: &worldgen.Host{Executable: "dotnet"}, Servers: []Server{s}}); err == nil {
		t.Fatal("configured relative executable")
	}
	require(t, h, s.request("start", waitFor(t, h, s, "stopped")))
	offline := s.WorldDir + ".offline"
	if err := os.Rename(s.WorldDir, offline); err != nil {
		t.Fatal(err)
	}
	defer os.Rename(offline, s.WorldDir)
	broken := waitFor(t, h, s, "running")
	if broken.Problem == "" || broken.CanGenerate || broken.Worlds == nil {
		t.Fatal(broken)
	}
	if _, err := h.Apply(s.request("restart", broken)); err == nil {
		t.Fatal("restart without directory")
	}
	require(t, h, s.request("stop", broken))
	waitFor(t, h, s, "stopped")
}

func TestFailedSaveBlocksRestart(t *testing.T) {
	h, s := fixture(t)
	f := stub(h)
	f.failStop = true
	require(t, h, s.request("start", waitFor(t, h, s, "stopped")))
	require(t, h, s.request("restart", waitFor(t, h, s, "running")))
	st := waitFor(t, h, s, "crashed")
	if st.Problem == "" || f.operations() != "start,stop" {
		t.Fatalf("restart after save failure: %+v %v", st, f.operations())
	}
	if st.Operation.State != "failed" || st.Operation.Kind != "restart" || st.Operation.Steps[3].State != "skipped" {
		t.Fatalf("failed save permitted a startup step: %+v", st.Operation)
	}
}

func TestExternalServiceChanges(t *testing.T) {
	h, s := fixture(t)
	f := stub(h)
	f.state = unitStatus{state: "running", invocation: "old"}
	old := waitFor(t, h, s, "running")
	f.state.invocation = "after-crash"
	if _, err := h.Apply(s.request("stop", old)); err == nil {
		t.Fatal("stale command affected replacement process")
	}
	f.state.state = "starting"
	st := waitFor(t, h, s, "starting")
	if _, err := h.Apply(s.request("select", st)); err == nil {
		t.Fatal("allowed world change during recovery")
	}
	require(t, h, s.request("stop", st))
	waitFor(t, h, s, "stopped")
	if f.operations() != "stop" {
		t.Fatal(f.operations())
	}
}

func TestRememberedStartup(t *testing.T) {
	h, s := fixture(t)
	f := stub(h)
	h.AutoStart()
	if f.operations() != "" {
		t.Fatal("unexpected initial start")
	}
	require(t, h, s.request("start", waitFor(t, h, s, "stopped")))
	waitFor(t, h, s, "running")
	h.Close()

	// Simulate a reboot with all units inactive, then a controller upgrade
	// with that same unit still active. Only the reboot should launch a game.
	h2, err := New(h.config)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	f2 := stub(h2)
	h2.AutoStart()
	h2.AutoStart()
	if f2.operations() != "start" {
		t.Fatal("expected a single restored game", f2.operations())
	}
	require(t, h2, s.request("stop", waitFor(t, h2, s, "running")))
	waitFor(t, h2, s, "stopped")
	h2.Close()

	cfg := h.config
	cfg.Servers[0].AutoStart = true
	h3, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer h3.Close()
	f3 := stub(h3)
	h3.AutoStart()
	if f3.operations() != "" {
		t.Fatal("explicit stop was overridden by config")
	}
}

func TestMissingMountIsIsolated(t *testing.T) {
	h, s := fixture(t)
	broken := s
	broken.ID = "offline"
	broken.Port = 1
	broken.WorldDir = filepath.Join(t.TempDir(), "missing")
	cfg := h.config
	cfg.Servers = append(cfg.Servers, broken)
	h2, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer h2.Close()
	stub(h2)
	if waitFor(t, h2, broken, "stopped").Problem == "" {
		t.Fatal("missing directory not reported")
	}
	if waitFor(t, h2, s, "stopped").Selected == "" {
		t.Fatal("healthy world inaccessible")
	}
}

func TestUnitHealth(t *testing.T) {
	s := new(instance)
	u, err := parseUnit("LoadState=loaded\nActiveState=active\nInvocationID=one\nCPUUsageNSec=1000000000\nMemoryCurrent=3000000000\nActiveEnterTimestampMonotonic=500000\nNRestarts=3\n")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	h := s.health(u, now, 3500000)
	if h.CPUPercent != nil || *h.UptimeSeconds != 3 || *h.MemoryBytes != 3000000000 || *h.Restarts != 3 {
		t.Fatal(h)
	}
	u.cpu = counter("3500000000")
	h = s.health(u, now.Add(2*time.Second), 4000000)
	if h.CPUPercent == nil || *h.CPUPercent != 125 {
		t.Fatal("wrong utilization", h)
	}
	if *s.health(u, now.Add(2100*time.Millisecond), 4050000).CPUPercent != 125 {
		t.Fatal("rapid poll changed sample")
	}
	if s.health(u, now.Add(time.Minute), 4050000).CPUPercent != nil {
		t.Fatal("stale sample")
	}
	s.transition("running", "")
	if s.health(u, now.Add(65*time.Second), 0).CPUPercent != nil {
		t.Fatal("reused old process sample")
	}
	u, err = parseUnit("LoadState=loaded\nActiveState=active\nCPUUsageNSec=[not set]\nMemoryCurrent=18446744073709551615\n")
	h = s.health(u, now, 0)
	if err != nil || h.CPUPercent != nil || h.MemoryBytes != nil || h.MemoryTotalBytes != 0 || h.UptimeSeconds != nil || h.Restarts != nil {
		t.Fatal("invalid counters", h, err)
	}
	for _, bad := range []string{"", "LoadState=not-found\nActiveState=inactive", "LoadState=loaded\nActiveState=unknown"} {
		if _, err := parseUnit(bad); err == nil {
			t.Fatal("accepted invalid status", bad)
		}
	}
	for active, state := range map[string]string{"failed": "crashed", "deactivating": "stopping", "inactive": "stopped", "activating": "starting", "active": "running"} {
		u, err := parseUnit("LoadState=loaded\nActiveState=" + active)
		if err != nil || u.state != state {
			t.Fatal(u, err)
		}
	}
}

func TestGameServiceAllowlist(t *testing.T) {
	h, s := fixture(t)
	for _, id := range []string{"--help", "x/y", "*", "unit.service", "a@b", "a\n", ""} {
		if _, err := systemd(context.Background(), id, "show"); err == nil {
			t.Fatal("invalid ID accepted", id)
		}
	}
	h.unit = func(context.Context, string, string) (unitStatus, error) {
		return unitStatus{}, errors.New("manager unavailable")
	}
	if _, err := h.Apply(s.request("read", Status{})); err == nil {
		t.Fatal("assumed stopped while manager offline")
	}
}

func TestSelectedWorldAfterStorageReturns(t *testing.T) {
	h, server := fixture(t)
	original := waitFor(t, h, server, "stopped")
	var second string
	for _, w := range original.Worlds {
		if w.ID != original.Selected {
			second = w.ID
		}
	}
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprint("explicit=", explicit), func(t *testing.T) {
			s := server
			s.WorldDir = filepath.Join(t.TempDir(), "returning")
			restarted, err := New(Config{Generator: h.config.Generator, Servers: []Server{s}})
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			stub(restarted)
			offline := waitFor(t, restarted, s, "stopped")
			if err := os.Mkdir(s.WorldDir, 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"First.wld", "Second world.wld"} {
				if err := os.WriteFile(filepath.Join(s.WorldDir, name), []byte("world"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			want := original.Selected
			if explicit {
				want = second
				if err := os.WriteFile(filepath.Join(s.WorldDir, selection), []byte(want+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			st := waitFor(t, restarted, s, "stopped")
			if st.Problem != "" || st.Selected != want || offline.Revision == st.Revision {
				t.Fatal(st)
			}
			del := s.request("delete", st)
			del.World = want
			if _, err := restarted.Apply(del); err == nil {
				t.Fatal("deleted selected world")
			}
			if current := waitFor(t, restarted, s, "stopped"); len(current.Worlds) != 2 {
				t.Fatal(current)
			}
		})
	}
}

func TestDeleteRechecksSelectionInsideLock(t *testing.T) {
	h, server := fixture(t)
	st := waitFor(t, h, server, "stopped")
	del := server.request("delete", st)
	for _, w := range st.Worlds {
		if w.ID != st.Selected {
			del.World = w.ID
		}
	}
	marker := filepath.Join(server.WorldDir, selection)
	if err := os.WriteFile(marker, []byte(del.World), 0600); err != nil {
		t.Fatal(err)
	}
	// Simulate the marker changing between the status scan and lock acquisition.
	s := h.servers[server.ID]
	if err := s.apply(t.Context(), del, st.Worlds); err == nil {
		t.Fatal("used stale selection")
	}
	if s.selected != del.World || s.revision == st.Revision {
		t.Fatal("stale confirmation survived")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(marker, 0700); err != nil {
		t.Fatal(err)
	}
	del.World = st.Selected
	del.Revision = s.revision
	if _, err := h.Apply(del); err == nil {
		t.Fatal("deleted with unreadable marker")
	}
	if current := waitFor(t, h, server, "stopped"); len(current.Worlds) != 2 {
		t.Fatal(current)
	}
}
