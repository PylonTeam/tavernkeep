package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jedib0t/go-pretty/v6/text"

	"resin/tavernkeep/internal/gamehost"
)

func checkWidth(t *testing.T, output string, width int) {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		if text.StringWidthWithoutEscSequences(line) > width {
			t.Fatalf("exceeds %d columns: %q", width, line)
		}
	}
}

func TestWorldsLayout(t *testing.T) {
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	st := gamehost.Status{Selected: first, Worlds: []gamehost.World{
		{ID: first, Name: "Adventure_208", Updated: 123000, Bytes: 1 << 20},
		{ID: second, Name: "Old 世界"},
	}}
	for _, tc := range []struct {
		width           int
		color, forceIDs bool
	}{
		{100, true, false}, {80, false, true}, {40, true, true},
		{0, false, false}, {0, false, true},
	} {
		var out strings.Builder
		a := app{width: tc.width, color: tc.color, out: &out}
		if err := a.worlds(st, false, tc.forceIDs); err != nil {
			t.Fatal(err)
		}
		got := out.String()
		if strings.Contains(got, "UTC") || !strings.Contains(got, "1970-01-01 00:02") ||
			!strings.Contains(got, "1.0 MiB") || !strings.Contains(got, "* Adventure_208") || !strings.Contains(got, "Old 世界") {
			t.Fatal(got)
		}
		if strings.Contains(got, first[:12]) != tc.forceIDs || strings.Contains(got, "ID") != tc.forceIDs ||
			strings.Contains(got, "\x1b[32m* Adventure_208") != tc.color || strings.Contains(got, "╭") != (tc.width >= 80) {
			t.Fatalf("%+v: %q", tc, got)
		}
		if tc.width > 0 {
			checkWidth(t, got, tc.width)
		}
	}
}

func TestWorldsFlagsAndDuplicateNames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.json")
	if err := os.WriteFile(path, []byte(`{"servers":[{"id":"adventure-1","port":7777}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	const first, second = "123456789012a", "123456789012b"
	st := gamehost.Status{Worlds: []gamehost.World{{ID: first, Name: "Same"}}}
	var out strings.Builder
	calls := 0
	a := app{out: &out, width: 100, send: func(_ context.Context, r gamehost.Request) (gamehost.Status, error) {
		calls++
		if r.Action != "host.read" || r.Server != game.ID {
			t.Fatalf("unexpected request: %+v", r)
		}
		return st, nil
	}}
	run := func(args ...string) error {
		out.Reset()
		return a.run(t.Context(), append([]string{"--config", path, "worlds"}, args...))
	}
	for _, bad := range [][]string{nil, {"--ids"}, {game.ID, "--id"}, {game.ID, "--ids", "--ids"}} {
		if err := run(bad...); err == nil || calls > 0 {
			t.Fatalf("accepted %q", bad)
		}
	}
	if err := run("--help"); err != nil || !strings.Contains(out.String(), "--ids") || calls != 0 {
		t.Fatalf("help: %s (%v)", out.String(), err)
	}
	if err := run(game.ID, "--ids"); err != nil || !strings.Contains(out.String(), first[:12]) || calls != 1 {
		t.Fatalf("forced ID: %s (%v)", out.String(), err)
	}
	st.Worlds = append(st.Worlds, gamehost.World{ID: second, Name: "Same"})
	if err := run(game.ID); err != nil || !strings.Contains(out.String(), first) || !strings.Contains(out.String(), second) {
		t.Fatalf("ambiguous prefixes: %s (%v)", out.String(), err)
	}
}

func TestStatusDetailsLayout(t *testing.T) {
	cpu, ram, restarts := 4.5, uint64(64<<20), uint64(3)
	st := gamehost.Status{
		State: "running", Selected: "abcd1234",
		Worlds: []gamehost.World{{ID: "abcd1234", Name: "Adventure_208"}},
		Health: &gamehost.Health{CPUPercent: &cpu, MemoryBytes: &ram, Restarts: &restarts},
	}
	for _, width := range []int{100, 36} {
		var out strings.Builder
		a := app{out: &out, errOut: io.Discard, width: width,
			send: func(context.Context, gamehost.Request) (gamehost.Status, error) { return st, nil }}
		if err := a.status(t.Context(), []server{game}, nil, true); err != nil {
			t.Fatal(err)
		}
		got := out.String()
		checkWidth(t, got, width)
		for _, label := range []string{"Launch save", "Adventure_208", "Save ID", "abcd1234", "CPU", "4.5%", "RAM", "64.0 MiB", "Restarts"} {
			if !strings.Contains(got, label) {
				t.Fatalf("missing %s: %q", label, got)
			}
		}
		if width == 100 && strings.Count(got, "╭") != 2 {
			t.Fatal(got)
		}
	}
}
