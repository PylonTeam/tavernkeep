package gamehost

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"resin/tavernkeep/internal/worldgen"
)

const runnerLiteral = "a path with spaces & $literal"

func TestStartupOutput(t *testing.T) {
	var stages []string
	out := startupOutput{report: func(step startupStep) { stages = append(stages, step.marker()) }}
	for _, data := range []string{"Server started" + strings.Repeat(" ", 10000), "\nFinding Mo", "ds...\r\nSandboxing: Atlas v0.1.2\n",
		"Constructing Mods...\nAdding Content: tModLoader v2026.10.3.1\nResizing...\n",
		"Configuring Content: PvP Adventure v1.5\nFinalizing Content: Pylon v1.2.3\n",
		"Adding Recipes...\nLoading world data: 0%\nLoading world data: 4", "2%\nLoading world data: 42%\n",
		"Loading world data: 1%\nConstructing Mods...\nLoading world data: 100%\nSettling liquids 45%\n",
		"Settling liquids 101%\nLoading world data: 80%\nSettling liquids 99%\n",
		"Running engine preload...\nListening on port 1234\nServer started\nFinding Mods...\n"} {
		out.Write([]byte(data))
	}
	if strings.Join(stages, ",") != "mods Finding mods,mods Sandboxing Atlas v0.1.2,mods Constructing mods,"+
		"content Adding tModLoader v2026.10.3.1,content Resizing content,content Configuring PvP Adventure v1.5,"+
		"content Finalizing Pylon v1.2.3,recipes,world 0%,world 42%,world 100%,liquids 45%,liquids 99%,engine,listening,ready" {
		t.Fatal(stages)
	}
}

func TestStartupOutputRejectsUntrustedDetails(t *testing.T) {
	var stages []string
	out := startupOutput{report: func(step startupStep) { stages = append(stages, step.marker()) }}
	for _, line := range []string{
		"Sandboxing: /srv/secret v1.0", "Adding Content: C:\\secret v1.0", "Adding Content: Pylon\x1b[31m v1.0",
		"Adding Content: Example", "Adding Content: " + strings.Repeat("A", 60) + " v1.0",
		"Loading world data: -1%", "Loading world data: 21% /srv/secret", "Settling liquids 101%",
	} {
		out.Write([]byte(line + "\n"))
	}
	if strings.Join(stages, ",") != "mods,content,world,liquids" {
		t.Fatal(stages)
	}
}

func TestStartupStageBelongsToCurrentGame(t *testing.T) {
	h, s := fixture(t)
	require(t, h, s.request("start", waitFor(t, h, s, "stopped")))
	active := waitFor(t, h, s, "running")
	for data, want := range map[string]string{"1 world": "world", "0 world": "", "1 ready": "", "1 unknown": "",
		"1 content Adding /srv/private v1.0": "", "1 world 101%": "", "1 engine 37%": "",
		"1 mods Adding Pylon v1.0": "", "1 content Adding Pylon v1.0": "content Adding Pylon v1.0",
		"1 world 0%": "world 0%", "1 liquids 48%": "liquids 48%", "0 world 80%": "",
	} {
		if err := os.WriteFile(filepath.Join(s.WorldDir, progressFile), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		current := require(t, h, s.request("read", Status{}))
		got := startupStep{current.Stage, current.StagePercent, current.StageDetail}
		if got.marker() != want || current.Revision != active.Revision {
			t.Fatalf("snapshot for %q: %+v", data, current)
		}
	}
}

func TestStartupResetsAcrossRestartAndCrash(t *testing.T) {
	h, s := fixture(t)
	unit := stub(h)
	require(t, h, s.request("start", waitFor(t, h, s, "stopped")))
	active := waitFor(t, h, s, "running")
	write := func(marker string) Status {
		t.Helper()
		if err := h.servers[s.ID].store(progressFile, marker); err != nil {
			t.Fatal(err)
		}
		return require(t, h, s.request("read", Status{}))
	}
	if current := write("1 liquids 96%"); current.StagePercent == nil || *current.StagePercent != 96 {
		t.Fatal(current)
	}
	cleared := func(st Status) {
		t.Helper()
		if st.Stage != "" || st.StagePercent != nil || st.StageDetail != "" {
			t.Fatalf("leaked previous startup: %+v", st)
		}
	}
	cleared(require(t, h, s.request("restart", active)))
	cleared(waitFor(t, h, s, "running"))
	if current := write("3 mods Sandboxing Atlas v0.1.2"); current.StageDetail != "Sandboxing Atlas v0.1.2" || current.StagePercent != nil {
		t.Fatal(current)
	}
	unit.mu.Lock()
	unit.state.state = "crashed"
	unit.mu.Unlock()
	cleared(waitFor(t, h, s, "crashed"))
}

// Run only the test executable in a temporary directory. Bound the child
// independently so a broken shutdown cannot strand a test process.
func TestGameRunnerChild(t *testing.T) {
	if len(os.Args) < 3 || os.Args[1] != "-test.run=^TestGameRunnerChild$" || os.Args[2] != "--" {
		return
	}
	time.AfterFunc(6*time.Second, func() { os.Exit(90) })
	args := os.Args[3:]
	if len(args) != 7 || args[1] != runnerLiteral || args[2] != "-server" || args[3] != "-port" ||
		args[5] != "-world" || filepath.Base(args[6]) != "Selected world.wld" {
		os.Exit(91)
	}
	f, err := os.OpenFile("started", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		os.Exit(92)
	}
	f.WriteString(args[4])
	f.Close()
	switch args[0] {
	case "save":
		// Exercise the real child stdout pipe and marker writer without tML.
		os.Stdout.WriteString("Loading world data: 82%\n")
	case "console":
		os.Stdout.WriteString("Server started\n")
		// Both commands and the final save must reach this same process.
		want := worldgen.ConsoleInput("admin \"Test Player\"\nadminlist\n")
		got := make([]byte, len(want))
		if _, err := io.ReadFull(os.Stdin, got); err != nil || !bytes.Equal(got, want) {
			os.Exit(96)
		}
	case "unexpected":
		os.Exit(0)
	case "crash":
		os.Exit(7)
	}
	want := worldgen.ConsoleInput("exit\n")
	got := make([]byte, len(want))
	if _, err := io.ReadFull(os.Stdin, got); err != nil || !bytes.Equal(got, want) {
		os.Exit(93)
	}
	if release, err := lockWorld("."); err == nil {
		release()
		os.Exit(95) // World selection unlocked before the child finished saving.
	}
	if args[0] == "save-error" {
		os.Exit(8)
	}
	if err := os.WriteFile("saved", []byte("complete"), 0600); err != nil {
		os.Exit(94)
	}
	os.Exit(0)
}

func runnerServer(t *testing.T, mode string) Server {
	t.Helper()
	dir := t.TempDir()
	exe := os.Args[0]
	if !filepath.IsAbs(exe) {
		var err error
		exe, err = os.Executable()
		if err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for _, name := range []string{"Initial.wld", "Selected world.wld"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	list, err := worlds(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range list {
		if w.Name == "Selected world" {
			if err := os.WriteFile(filepath.Join(dir, selection), []byte(w.ID+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	return Server{ID: "test-1", Port: listener.Addr().(*net.TCPAddr).Port, WorldDir: dir, InitialWorld: "Initial.wld",
		Launch: worldgen.Host{Executable: exe, Dir: dir, Args: []string{"-test.run=^TestGameRunnerChild$", "--", mode, runnerLiteral}}}
}

func runFixtureGame(t *testing.T, s Server, save bool) error {
	t.Helper()
	other := Server{ID: "test-2", WorldDir: filepath.Join(s.WorldDir, "missing")}
	cfg := Config{Servers: []Server{other, s}}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan error, 1)
	go func() { done <- RunGame(ctx, cfg, s.ID) }()
	deadline := time.After(12 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-deadline:
			t.Fatal("runner did not return")
		case <-tick.C:
			if save && ctx.Err() == nil {
				port, err := os.ReadFile(filepath.Join(s.WorldDir, "started"))
				if err == nil && string(port) == strconv.Itoa(s.Port) {
					stop()
				}
			}
		case err := <-done:
			release, lockErr := lockWorld(s.WorldDir)
			if lockErr != nil {
				t.Fatal("runner left the world locked", lockErr)
			}
			release()
			return err
		}
	}
}

func TestRunGame(t *testing.T) {
	t.Setenv("INVOCATION_ID", "test-boot")
	s := runnerServer(t, "save")
	if err := runFixtureGame(t, s, true); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(s.WorldDir, "saved")); err != nil || string(b) != "complete" {
		t.Fatal("runner returned before save")
	}
	if b, err := os.ReadFile(filepath.Join(s.WorldDir, progressFile)); err != nil || string(b) != "test-boot world 82%\n" {
		t.Fatalf("missing startup snapshot: %q, %v", b, err)
	}
	slot := &instance{config: s}
	events := slot.runnerTimes("test-boot")
	if events["preparing"] == 0 || events["launching"] < events["preparing"] || events["saving"] < events["launching"] ||
		events["exited"] < events["saving"] || slot.runnerTimes("stale") != nil {
		t.Fatalf("missing or stale real process timestamps: %+v", events)
	}
}

func TestRunGameFailures(t *testing.T) {
	for _, tc := range []struct {
		mode string
		code int
	}{
		{"unexpected", 0}, {"crash", 7}, {"save-error", 8},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Setenv("INVOCATION_ID", "test-failure")
			s := runnerServer(t, tc.mode)
			err := runFixtureGame(t, s, tc.mode == "save-error")
			events := (&instance{config: s}).runnerTimes("test-failure")
			if events["failed"] == 0 || events["exited"] != 0 {
				t.Fatalf("unreported runner failure: %+v", events)
			}
			var exit *exec.ExitError
			if tc.code == 0 {
				if err == nil || !strings.Contains(err.Error(), "unexpected") || errors.As(err, &exit) {
					t.Fatalf("lost unexpected zero exit: %v", err)
				}
			} else if !errors.As(err, &exit) || exit.ExitCode() != tc.code {
				t.Fatalf("lost exit status %d: %v", tc.code, err)
			}
		})
	}
}

func TestRunGameRejectsInvalidTarget(t *testing.T) {
	s := runnerServer(t, "unexpected")
	cfg := Config{Servers: []Server{s}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := RunGame(ctx, cfg, "Test-1"); err == nil {
		t.Fatal("accepted inexact id")
	}
	if err := RunGame(ctx, Config{Servers: []Server{s, s}}, s.ID); err == nil {
		t.Fatal("accepted duplicate id")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:"+strconv.Itoa(s.Port))
	if err != nil {
		t.Fatal(err)
	}
	err = RunGame(ctx, cfg, s.ID)
	listener.Close()
	if err == nil {
		t.Fatal("accepted occupied port")
	}
	if err := os.Remove(filepath.Join(s.WorldDir, "Selected world.wld")); err != nil {
		t.Fatal(err)
	}
	if err := RunGame(ctx, cfg, s.ID); err == nil {
		t.Fatal("fell back to initial world after selected world disappeared")
	}
	if _, err := os.Stat(filepath.Join(s.WorldDir, "started")); !os.IsNotExist(err) {
		t.Fatal("launched a child")
	}
}
