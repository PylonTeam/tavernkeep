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
	out := startupOutput{report: func(stage string) { stages = append(stages, stage) }}
	for _, data := range []string{strings.Repeat("x", 10000), "\nFinding Mo", "ds...\r\nConstructing Mods...\nAdding Content: Example\n",
		"Adding Recipes...\nLoading world data: 1%\nLoading world data: 42%\nSettling liquids 45%\n",
		"Running engine preload...\nListening on port 1234\nServer started\nFinding Mods...\n"} {
		out.Write([]byte(data))
	}
	if strings.Join(stages, ",") != "mods,content,recipes,world,liquids,engine,listening,ready" {
		t.Fatal(stages)
	}
}

func TestStartupStageBelongsToCurrentGame(t *testing.T) {
	h, s := fixture(t)
	require(t, h, s.request("start", waitFor(t, h, s, "stopped")))
	active := waitFor(t, h, s, "running")
	for data, want := range map[string]string{"1 world": "world", "0 world": "", "1 ready": "", "1 unknown": ""} {
		if err := os.WriteFile(filepath.Join(s.WorldDir, progressFile), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		current := require(t, h, s.request("read", Status{}))
		if current.Stage != want || current.Revision != active.Revision {
			t.Fatalf("snapshot for %q: %+v", data, current)
		}
	}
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
	s := runnerServer(t, "save")
	if err := runFixtureGame(t, s, true); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(s.WorldDir, "saved")); err != nil || string(b) != "complete" {
		t.Fatal("runner returned before save")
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
			err := runFixtureGame(t, runnerServer(t, tc.mode), tc.mode == "save-error")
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
