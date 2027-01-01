package gamehost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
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

type readinessTransport struct{ handler http.Handler }

func (rt readinessTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rt.handler.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func TestReadinessRollingUpgrade(t *testing.T) {
	h, slot := fixture(t)
	s := h.servers[slot.ID]
	s.transition("stopping", "private failure message")
	old := httptest.NewRecorder()
	h.ServeHTTP(old, httptest.NewRequest(http.MethodGet, "/readiness", nil))
	var stamps map[string]int64
	if err := json.Unmarshal(old.Body.Bytes(), &stamps); err != nil || len(stamps) != 1 || stamps[slot.ID] != 0 {
		t.Fatalf("older API cannot read new controller: %s", old.Body)
	}
	client := Client{http: &http.Client{Transport: readinessTransport{handler: h}}}
	got, err := client.Readiness(t.Context())
	if err != nil || got.Transitions[slot.ID] != "stopping" || len(got.Sockets) != 1 {
		t.Fatalf("missing action in new protocol: %+v, %v", got, err)
	}
	client.http.Transport = readinessTransport{handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]int64{slot.ID: 42})
	})}
	got, err = client.Readiness(t.Context())
	if err != nil || got.Sockets[slot.ID] != 42 || len(got.Transitions) != 0 {
		t.Fatalf("new API cannot read older controller: %+v, %v", got, err)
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

func TestConsoleCanceledBeforeDispatch(t *testing.T) {
	h, server := fixture(t)
	unit := stub(h)
	unit.state = unitStatus{state: "running", invocation: "boot"}
	r := server.request("console", waitFor(t, h, server, "running"))
	r.Command = "admin #3"
	body, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	slot := h.servers[server.ID]
	for _, step := range []string{"waiting for slot", "refreshing state", "expired deadline"} {
		t.Run(step, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/control", bytes.NewReader(body))
			calls := 0
			h.unit = func(ctx context.Context, id, op string) (unitStatus, error) {
				calls++
				if step == "refreshing state" {
					cancel()
				}
				return unit.command(ctx, id, op)
			}
			want := context.Canceled
			wantCalls := 0
			switch step {
			case "waiting for slot":
				slot.mu.Lock()
				go func() {
					cancel()
					slot.mu.Unlock()
				}()
			case "refreshing state":
				wantCalls = 1
			case "expired deadline":
				// The controller may receive the POST before it sees the disconnect.
				req.Header.Set(consoleDeadlineHeader, strconv.FormatInt(time.Now().Add(-time.Second).UnixNano(), 10))
				want = context.DeadlineExceeded
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), want.Error()) || calls != wantCalls {
				t.Fatalf("status %d, body %s, unit calls %d", w.Code, w.Body, calls)
			}
		})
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
	deadlines := make(chan string, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/control" {
			select {
			case deadlines <- r.Header.Get(consoleDeadlineHeader):
			default:
			}
		}
		h.ServeHTTP(w, r)
	})}
	defer server.Close()
	go server.Serve(l)
	client := NewClient(path)
	checkReady := func(want bool) {
		t.Helper()
		got, err := client.Readiness(context.Background())
		if stamp, ok := got.Sockets[s.ID]; err != nil || !ok || (stamp != 0) != want {
			t.Fatalf("readiness %v, %v, want %v", got, err, want)
		}
	}
	checkReady(false)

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
		checkReady(false)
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

	if runtime.GOOS != "windows" { // Windows may expose sockets as reparse points.
		checkReady(true)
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
	cutoff := time.Now().Add(3 * time.Second)
	short, cancel := context.WithDeadline(ctx, cutoff)
	defer cancel()
	if _, err := client.Send(short, r); err == nil {
		t.Fatal("command crossed game invocations")
	}
	select {
	case got := <-deadlines:
		if got != strconv.FormatInt(cutoff.UnixNano(), 10) {
			t.Fatalf("missing or incorrect caller deadline: %q", got)
		}
	default:
		t.Fatal("console request did not reach the controller")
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
