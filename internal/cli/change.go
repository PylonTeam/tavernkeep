package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"resin/tavernkeep/internal/gamehost"
)

// A world is its exact name, or an ID prefix when several saves share a name.
func resolveWorld(worlds []gamehost.World, key string) (gamehost.World, error) {
	var named, found []gamehost.World
	for _, w := range worlds {
		if w.Name == key {
			named = append(named, w)
		} else if len(key) >= 8 && strings.HasPrefix(w.ID, key) {
			found = append(found, w)
		}
	}
	if len(named) > 0 {
		found = named
	}
	switch len(found) {
	case 0:
		return gamehost.World{}, errors.New("unknown world, check pylon worlds")
	case 1:
		return found[0], nil
	}
	return gamehost.World{}, errors.New("several worlds match, use a full ID from pylon worlds")
}

func (a app) change(ctx context.Context, s server, cmd, world string, yes bool) error {
	confirm := (cmd == "stop" || cmd == "restart") && !yes
	if confirm && !a.interactive {
		return fmt.Errorf("%s disconnects players. Use an interactive terminal or explicitly pass --yes", cmd)
	}
	st, err := a.read(ctx, s)
	if err != nil {
		return err
	}
	edit := gamehost.Edit{Revision: st.Revision}
	switch cmd {
	case "select", "start":
		if !gamehost.IsStopped(st.State) {
			return fmt.Errorf("%s is %s. Wait until it has stopped", s.ID, clean(st.State))
		}
		if cmd == "select" {
			w, err := resolveWorld(st.Worlds, world)
			if err != nil {
				return err
			}
			edit.World = w.ID
		} else if st.Selected == "" {
			return fmt.Errorf("no world selected. Run pylon worlds %s", s.ID)
		}
	case "stop", "restart":
		if !gamehost.CanStop(st.State, cmd == "restart") {
			return fmt.Errorf("cannot %s %s while %s", cmd, s.ID, clean(st.State))
		}
		if confirm {
			fmt.Fprintf(a.errOut, "This will %s %s and disconnect players.\nLaunch save  %s\nType %s to confirm: ", cmd, s.ID, selected(st), s.ID)
			// A terminal read can block even after Ctrl-C cancels the command.
			answer := make(chan bool, 1)
			go func() {
				line, err := bufio.NewReader(a.in).ReadString('\n')
				answer <- err == nil && strings.TrimSpace(line) == s.ID
			}()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case ok := <-answer:
				if !ok {
					return errors.New("cancelled, no change sent")
				}
			}
		}
	default:
		return errors.New("unknown host action")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Use the snapshot the operator saw. Never refresh the revision and retry a
	// write, even on a timeout. The host may already have accepted the request.
	reply, err := a.send(ctx, gamehost.Request{Server: s.ID, Port: s.Port, Action: "host." + cmd, Edit: edit})
	if err != nil {
		if errors.Is(err, gamehost.ErrUnavailable) {
			return fmt.Errorf("%w Check pylon status %s before retrying", err, s.ID)
		}
		return err
	}
	if cmd == "select" {
		if reply.Selected != edit.World {
			return errors.New("controller did not confirm the requested world")
		}
		fmt.Fprintf(a.out, "%s  World  %s  %s\n", s.ID, selected(reply), worldIDs(reply)[edit.World])
		return nil
	}
	return a.wait(ctx, s, cmd, st.Selected, reply)
}

func (a app) wait(ctx context.Context, s server, cmd, world string, st gamehost.Status) error {
	limit := 5 * time.Minute
	if cmd == "generate" {
		limit = 16 * time.Minute // The host gives up after 15.
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	start := time.Now()
	tick := time.NewTicker(a.poll)
	defer tick.Stop()
	target := "running"
	if cmd == "stop" {
		target = "stopped"
	}
	last := ""
	for {
		// The host selects a finished world. Its state can return to crashed
		// if the last game failed, so only the selection confirms success.
		if cmd == "generate" && st.State != "generating" && selected(st) == world {
			if st.Problem != "" {
				fmt.Fprintf(a.errOut, "%s  Warning: %s\n", s.ID, clean(st.Problem))
			}
			fmt.Fprintf(a.out, "%s  Created  %s\nRun pylon start %s to use it.\n", s.ID, clean(world), s.ID)
			return nil
		}
		if st.Problem != "" && !st.GenerationOnly {
			return fmt.Errorf("%s: %s Check pylon status %s", s.ID, clean(st.Problem), s.ID)
		}
		if st.State == target && (target == "stopped" || st.Stage == "" || st.Stage == "ready") {
			if target == "running" && st.Selected != world {
				return fmt.Errorf("launch save changed during %s. Check pylon status %s", cmd, s.ID)
			}
			fmt.Fprintf(a.out, "%s  %s  Launch save  %s\n", s.ID, a.state(st.State), selected(st))
			return nil
		}
		pending := cmd == "stop" && st.State == "stopping" || cmd == "restart" && st.State == "restarting" ||
			cmd == "generate" && st.State == "generating" ||
			(cmd == "start" || cmd == "restart") && (st.State == "starting" || st.State == "running")
		if !pending {
			return fmt.Errorf("unexpected state %q after %s. Check pylon status %s", st.State, cmd, s.ID)
		}
		note := clean(st.State)
		if st.Stage != "" {
			note = "loading " + clean(st.Stage)
		}
		if g := st.Generation; g != nil && g.Message != "" {
			note = clean(g.Message)
			if a.progress {
				note = stage(st)
			}
		}
		elapsed := time.Since(start).Truncate(time.Second)
		if a.progress {
			fmt.Fprintf(a.errOut, "\r\033[K%s  %s…  %s", s.ID, note, elapsed)
		} else if note != last {
			fmt.Fprintf(a.errOut, "%s  %s…\n", s.ID, note)
		}
		last = note
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
		if a.progress {
			fmt.Fprint(a.errOut, "\r\033[K")
		}
		if ctx.Err() != nil {
			return fmt.Errorf("stopped waiting (%w). Check pylon status %s", ctx.Err(), s.ID)
		}
		var err error
		st, err = a.read(ctx, s)
		if err != nil {
			return fmt.Errorf("lost progress after %s was submitted: %w Check pylon status %s", cmd, err, s.ID)
		}
	}
}
