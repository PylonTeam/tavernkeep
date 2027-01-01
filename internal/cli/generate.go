package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"resin/tavernkeep/internal/gamehost"
	"resin/tavernkeep/internal/worldgen"
)

const generateHelp = `pylon generate <server> <name> [options]
Create and select a new Adventure world while stopped. Existing worlds are kept.
Use Adventure_<next match number> or enter a custom name. The CLI does not reserve numbers.
  --difficulty  classic, expert, master or journey (default classic)
  --evil        random, corruption or crimson (default random)
  --seed        World seed (default random)
`

func worldOptions(args []string) (worldgen.Options, error) {
	if len(args) < 2 || strings.HasPrefix(args[1], "-") {
		return worldgen.Options{}, errors.New("usage: pylon generate <server> <name> [options]")
	}
	// Adventure worlds take their size from the assigned AtlasGen config.
	o := worldgen.Options{Name: args[1], Size: "atlas"}
	fs := flag.NewFlagSet("generate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.Difficulty, "difficulty", "classic", "")
	fs.StringVar(&o.Evil, "evil", "random", "")
	fs.StringVar(&o.Seed, "seed", "", "")
	if err := fs.Parse(args[2:]); err != nil || fs.NArg() != 0 {
		return o, errors.New("invalid generate options. Try pylon help generate")
	}
	return o, worldgen.Validate(o)
}

func (a app) generate(ctx context.Context, s server, o worldgen.Options, all []server) error {
	st, err := a.read(ctx, s)
	if err != nil {
		return err
	}
	if st.State != "stopped" && st.State != "crashed" {
		return fmt.Errorf("%s is %s. Wait until it has stopped", s.ID, clean(st.State))
	}
	if !st.CanGenerate || st.Atlas == nil {
		if st.Problem != "" {
			return fmt.Errorf("cannot generate worlds on %s: %s", s.ID, clean(st.Problem))
		}
		return fmt.Errorf("world generation is not available on %s", s.ID)
	}
	// ErkySSC keys characters by world name, so a reused name shares them.
	sameName := func(w gamehost.World) bool { return w.Name == o.Name }
	if slices.ContainsFunc(st.Worlds, sameName) {
		return fmt.Errorf("%s already has a world named %s. Choose another name", s.ID, o.Name)
	}
	// Match numbers are shared across Adventure servers. Check current saves
	// since another slot may have generated a world after controller startup.
	if strings.HasPrefix(o.Name, "Adventure_") {
		for _, other := range all {
			if other.ID == s.ID || !strings.HasPrefix(other.ID, "adventure-") {
				continue
			}
			status, err := a.read(ctx, other)
			if err != nil {
				return fmt.Errorf("cannot check worlds on %s: %w", other.ID, err)
			}
			if slices.ContainsFunc(status.Worlds, sameName) {
				return fmt.Errorf("%s already has a world named %s. Choose another name", other.ID, o.Name)
			}
		}
	}
	reply, err := a.send(ctx, gamehost.Request{Server: s.ID, Port: s.Port, Action: "host.generate",
		Edit: gamehost.Edit{Revision: st.Revision, Options: &o}})
	if errors.Is(err, gamehost.ErrUnavailable) {
		return fmt.Errorf("%w Check pylon status %s before retrying", err, s.ID)
	}
	if err != nil {
		return err
	}
	return a.wait(ctx, s, "generate", o.Name, reply)
}
