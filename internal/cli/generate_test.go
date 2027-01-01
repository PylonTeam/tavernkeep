package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"resin/tavernkeep/internal/gamehost"
	"resin/tavernkeep/internal/worldgen"
)

func TestWorldOptions(t *testing.T) {
	o, err := worldOptions([]string{"adventure-1", "Adventure_208"})
	if want := (worldgen.Options{Name: "Adventure_208", Size: "atlas", Difficulty: "classic", Evil: "random"}); err != nil || o != want {
		t.Fatalf("defaults: %+v, %v", o, err)
	}
	o, err = worldOptions([]string{"adventure-1", "My World", "--seed", "-12", "--evil=crimson", "--difficulty", "master"})
	if want := (worldgen.Options{Name: "My World", Size: "atlas", Difficulty: "master", Evil: "crimson", Seed: "-12"}); err != nil || o != want {
		t.Fatalf("options: %+v, %v", o, err)
	}
	a := app{out: io.Discard, errOut: io.Discard}
	for _, args := range [][]string{
		{}, {"adventure-1"}, {"adventure-1", "--seed", "x"}, {"adventure-1", "../World"}, {"adventure-1", "World", "extra"},
		{"adventure-1", "World", "--evil", "blue"}, {"adventure-1", "World", "--difficulty"}, {"adventure-1", "World", "--size", "large"},
	} {
		if err := a.run(t.Context(), append([]string{"--config", "missing", "generate"}, args...)); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Errorf("%v should fail before loading configuration: %v", args, err)
		}
	}
}

func TestGenerateChecksOtherAdventureWorlds(t *testing.T) {
	other := server{"adventure-4", 7776}
	all := []server{game, {"duels-1", 7791}, other}
	a := app{send: func(_ context.Context, r gamehost.Request) (gamehost.Status, error) {
		if r.Action != "host.read" {
			t.Fatalf("sent %s despite a duplicate Adventure name", r.Action)
		}
		switch r.Server {
		case game.ID:
			return gamehost.Status{State: "stopped", CanGenerate: true, Atlas: &gamehost.Dimensions{}}, nil
		case other.ID:
			return gamehost.Status{Worlds: []gamehost.World{{Name: "Adventure_208"}}}, nil
		default:
			t.Fatalf("checked unrelated server %s", r.Server)
			return gamehost.Status{}, nil
		}
	}}
	o, err := worldOptions([]string{game.ID, "Adventure_208"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.generate(t.Context(), game, o, all); err == nil || !strings.Contains(err.Error(), other.ID+" already has a world") {
		t.Fatalf("expected duplicate on %s, got %v", other.ID, err)
	}
}

func TestGenerate(t *testing.T) {
	old := gamehost.World{ID: "old", Name: "Adventure_207"}
	created := gamehost.World{ID: "new", Name: "Adventure_208"}
	ready := gamehost.Status{Revision: "v1", State: "stopped", Selected: old.ID, Worlds: []gamehost.World{old},
		CanGenerate: true, Atlas: &gamehost.Dimensions{}}
	generating := ready
	generating.State = "generating"
	generating.Generation = &worldgen.Progress{Message: "Placing trees", Overall: 40}
	done := ready
	done.Selected, done.Worlds = created.ID, []gamehost.World{old, created}
	edit := func(st gamehost.Status, change func(*gamehost.Status)) gamehost.Status {
		change(&st)
		return st
	}
	for _, tc := range []struct {
		name       string
		start, end gamehost.Status
		sendErr    error
		writes     int
		fails      string
	}{
		{name: "success", start: ready, end: done, writes: 1},
		{name: "archive warning", start: ready, end: edit(done, func(s *gamehost.Status) { s.Problem = "Previous save still present." }), writes: 1},
		{name: "after a crash", start: edit(ready, func(s *gamehost.Status) { s.State = "crashed" }),
			end: edit(done, func(s *gamehost.Status) { s.State, s.Problem = "crashed", "The game service failed." }), writes: 1},
		{name: "failed", start: ready, end: edit(ready, func(s *gamehost.Status) { s.Problem = "World generation failed." }), writes: 1, fails: "World generation failed."},
		{name: "host restarted", start: ready, end: ready, writes: 1, fails: "unexpected state"},
		{name: "lost reply", start: ready, sendErr: gamehost.ErrUnavailable, writes: 1, fails: "before retrying"},
		{name: "running", start: edit(ready, func(s *gamehost.Status) { s.State = "running" }), fails: "Wait until it has stopped"},
		{name: "duplicate name", start: done, fails: "Choose another name"},
		{name: "not enabled", start: edit(ready, func(s *gamehost.Status) { s.CanGenerate = false }), fails: "not available"},
		{name: "no AtlasGen", start: edit(ready, func(s *gamehost.Status) { s.Atlas, s.Problem = nil, "AtlasGen is disabled." }), fails: "AtlasGen is disabled."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, progress strings.Builder
			var writes, polls int
			a := app{out: &out, errOut: &progress, poll: time.Millisecond}
			a.send = func(_ context.Context, r gamehost.Request) (gamehost.Status, error) {
				if r.Action == "host.read" {
					if writes == 0 {
						return tc.start, nil
					}
					if polls++; polls < 3 {
						return generating, nil
					}
					return tc.end, nil
				}
				writes++
				if r.Action != "host.generate" || r.Server != game.ID || r.Port != game.Port || r.Revision != "v1" ||
					r.Options == nil || r.Options.Name != created.Name || r.Options.Size != "atlas" {
					t.Fatalf("bad request %+v", r)
				}
				return generating, tc.sendErr
			}
			o, err := worldOptions([]string{game.ID, created.Name})
			if err != nil {
				t.Fatal(err)
			}
			err = a.generate(t.Context(), game, o, []server{game})
			if writes != tc.writes || (err != nil) != (tc.fails != "") || err != nil && !strings.Contains(err.Error(), tc.fails) {
				t.Fatalf("writes %d, error %v", writes, err)
			}
			if err == nil && (!strings.Contains(out.String(), "Created  Adventure_208") || strings.Count(progress.String(), "Placing trees") != 1) {
				t.Fatalf("output %q, progress %q", out.String(), progress.String())
			}
			if err == nil && tc.end.Problem != "" && !strings.Contains(progress.String(), tc.end.Problem) {
				t.Fatalf("missing warning: %q", progress.String())
			}
		})
	}
}
