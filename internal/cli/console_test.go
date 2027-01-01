package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"resin/tavernkeep/internal/gamehost"
)

func TestConsole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.json")
	if err := os.WriteFile(path, []byte(`{"servers":[{"id":"adventure-1","port":7777}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	var calls []gamehost.Request
	var sendErr error
	st := gamehost.Status{State: "running", Revision: "current"}
	a := app{out: &out, errOut: &out, send: func(_ context.Context, r gamehost.Request) (gamehost.Status, error) {
		calls = append(calls, r)
		if r.Action == gamehost.ActionRead {
			return st, nil
		}
		return st, sendErr
	}}
	run := func(args ...string) error {
		out.Reset()
		calls = nil
		return a.run(t.Context(), append([]string{"--config", path, "console"}, args...))
	}
	if err := run("--help"); err != nil || len(calls) != 0 || !strings.Contains(out.String(), "admin") {
		t.Fatalf("help: %q, %v", out.String(), err)
	}
	for _, args := range [][]string{nil, {game.ID}, {game.ID, " "}, {game.ID, "say hello\nadmin #3"}, {"unknown", "adminlist"}} {
		if err := run(args...); err == nil || len(calls) != 0 {
			t.Fatalf("accepted %q: %+v", args, calls)
		}
	}
	for _, tc := range []struct {
		args []string
		line string
	}{
		{[]string{"admin", "Player Name"}, "admin Player Name"},
		{[]string{`admin "Player  Name"`}, `admin "Player  Name"`},
		{[]string{"say", "--help"}, "say --help"},
	} {
		err := run(append([]string{game.ID}, tc.args...)...)
		want := gamehost.Request{Server: game.ID, Port: game.Port, Action: gamehost.ActionConsole,
			Edit: gamehost.Edit{Revision: st.Revision}, Command: tc.line}
		if err != nil || len(calls) != 2 || calls[0].Action != gamehost.ActionRead || calls[1] != want {
			t.Fatalf("console %q: %+v, %v", tc.line, calls, err)
		}
		if !strings.Contains(out.String(), "pylon logs "+game.ID) || strings.Contains(out.String(), tc.line) {
			t.Fatalf("unexpected acknowledgement %q", out.String())
		}
	}
	sendErr = gamehost.ErrUnavailable
	if err := run(game.ID, "admin #3"); !errors.Is(err, sendErr) || len(calls) != 2 || !strings.Contains(err.Error(), "pylon logs "+game.ID) {
		t.Fatalf("lost response: %+v, %v", calls, err)
	}
	sendErr = nil
	for _, unavailable := range []gamehost.Status{{State: "stopped"}, {State: "stopping"}, {State: "running", Stage: "world"}} {
		st = unavailable
		if err := run(game.ID, "admin #3"); err == nil || len(calls) != 1 || calls[0].Action != gamehost.ActionRead {
			t.Fatalf("sent command while %+v: %+v, %v", st, calls, err)
		}
	}
}
