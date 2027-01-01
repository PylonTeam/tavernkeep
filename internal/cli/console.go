package cli

import (
	"context"
	"errors"
	"fmt"

	"resin/tavernkeep/internal/gamehost"
)

const consoleHelp = `pylon console <server> <command> [args...]
Send one line to a running game. Check pylon logs <server> for the reply.

pylon console adventure-1 admin "Player Name"
pylon console adventure-1 adminlist

ErkySSC's admin command toggles admin for an online player. Running it
twice reverses the change. Quote the whole line to preserve literal quotes
or a slot number, e.g. pylon console adventure-1 'admin #3'.
`

func (a app) console(ctx context.Context, s server, line string) error {
	st, err := a.read(ctx, s)
	if err != nil {
		return err
	}
	if st.State != "running" || st.Stage != "" {
		return fmt.Errorf("%s must be running and finished loading to accept console commands", s.ID)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err = a.send(ctx, gamehost.Request{
		Server: s.ID, Port: s.Port, Action: gamehost.ActionConsole,
		Edit: gamehost.Edit{Revision: st.Revision}, Command: line,
	})
	if err != nil {
		if errors.Is(err, gamehost.ErrUnavailable) {
			return fmt.Errorf("%w Check pylon logs %s before retrying", err, s.ID)
		}
		return err
	}
	fmt.Fprintf(a.out, "Sent to %s. Check pylon logs %s for the reply.\n", s.ID, s.ID)
	return nil
}
