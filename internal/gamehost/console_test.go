package gamehost

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestValidateConsole(t *testing.T) {
	for _, line := range []string{"", " ", "\t", "players\radmin #3", "admin Test\nexit", "abc\x00",
		"say \x1b[31m", "\xff", "say a\u2028b", "say a\u2029b", "  ExIT ", "EXIT-NOSAVE now",
		strings.Repeat("x", maxConsoleBytes+1)} {
		if ValidateConsole(line) == nil {
			t.Errorf("accepted %q", line)
		}
	}
	for _, line := range []string{"admin #3", `admin "Test Player"`, "admin Åsa", "say exit",
		"say $(literal) & | >", strings.Repeat("a", maxConsoleBytes)} {
		if err := ValidateConsole(line); err != nil {
			t.Errorf("%q: %v", line, err)
		}
	}
}

func TestConsoleSocket(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, consoleSocket)
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if l, err := listenConsole(dir); err == nil {
		l.Close()
		t.Fatal("overwrote a file in the world directory")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
		t.Fatal("changed the original file", err)
	}
	if runtime.GOOS == "linux" {
		dir := t.TempDir()
		l, err := listenConsole(dir)
		if err != nil {
			t.Fatal(err)
		}
		l.(*net.UnixListener).SetUnlinkOnClose(false)
		l.Close() // simulate a socket left behind after a crash
		replacement, err := listenConsole(dir)
		if err != nil {
			t.Fatal(err)
		}
		replacement.Close()
	}
}

func TestConsoleGuards(t *testing.T) {
	h, s := fixture(t)
	unit := stub(h)
	request := s.request("console", waitFor(t, h, s, "stopped"))
	request.Command = "admin #3"
	if request.ValidEdit() {
		t.Fatal("website can submit console commands")
	}
	reject := func(r Request, reason string) {
		t.Helper()
		if _, err := h.Apply(r); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("want %q, got %v", reason, err)
		}
	}
	reject(request, "running")
	unit.state = unitStatus{state: "running", invocation: "boot"}
	reject(request, "state changed")
	request.Revision = waitFor(t, h, s, "running").Revision
	reject(request, "console unavailable") // wrapper predating console support
	if err := h.servers[s.ID].store(progressFile, "boot world 12%"); err != nil {
		t.Fatal(err)
	}
	reject(request, "running")
	invalid := request
	invalid.Command += "\nadmin #4"
	reject(invalid, "one nonempty")
	invalid = request
	invalid.World = "unused"
	reject(invalid, "world settings")
	invalid = request
	invalid.Action = ActionStop
	reject(invalid, "Unexpected console")
	unit.state.invocation = "new-boot"
	reject(request, "state changed")
	if unit.operations() != "" {
		t.Fatal(unit.operations())
	}
}

func TestLiveConsole(t *testing.T) {
	t.Setenv("INVOCATION_ID", "current")
	s := runnerServer(t, "console")
	cfg := Config{Servers: []Server{s}}
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	unit := stub(h)
	unit.state = unitStatus{state: "running", invocation: "old"}
	path := filepath.Join(t.TempDir(), "control")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: h}
	defer server.Close()
	go server.Serve(l)
	client := NewClient(path)

	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- RunGame(ctx, cfg, s.ID) }()
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
		if _, err := os.Stat(filepath.Join(s.WorldDir, "saved")); err != nil {
			t.Error("did not save on shutdown", err)
		}
		if _, err := os.Lstat(filepath.Join(s.WorldDir, consoleSocket)); !os.IsNotExist(err) {
			t.Error("console socket left behind", err)
		}
	}()
	deadline := time.Now().Add(4 * time.Second)
	for {
		info, err := os.Lstat(filepath.Join(s.WorldDir, consoleSocket))
		if err == nil && (runtime.GOOS == "windows" || info.Mode().Perm() == 0660) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("game did not open console", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Bypass the controller to verify that the wrapper also rejects malformed
	// requests. The child checks the exact stream, including the final exit.
	for _, invalid := range []string{"current admin Partial", "current admin A\nadmin B\n", "current exit\n"} {
		conn, err := net.DialTimeout("unix", filepath.Join(s.WorldDir, consoleSocket), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, err = io.WriteString(conn, invalid)
		if err != nil || conn.(*net.UnixConn).CloseWrite() != nil {
			conn.Close()
			t.Fatal("could not send test request", err)
		}
		reply, err := io.ReadAll(conn)
		conn.Close()
		if err != nil || len(reply) != 0 {
			t.Fatal("expected rejection", reply, err)
		}
	}

	// A replacement may have bound the same path since the systemd query.
	r := s.request("console", waitFor(t, h, s, "running"))
	r.Command = "admin Wrong"
	if _, err := client.Send(ctx, r); err == nil {
		t.Fatal("command crossed game invocations")
	}
	unit.mu.Lock()
	unit.state.invocation = "current"
	unit.mu.Unlock()
	st, err := client.Send(ctx, s.request("read", Status{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{`admin "Test Player"`, "adminlist"} {
		r := s.request("console", st)
		r.Command = line
		next, err := client.Send(ctx, r)
		if err != nil || next.State != "running" || next.Revision != st.Revision || unit.operations() != "" {
			t.Fatalf("console changed lifecycle or failed: %+v, %v", next, err)
		}
	}
}
