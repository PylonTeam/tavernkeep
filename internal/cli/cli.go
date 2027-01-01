// Package cli implements the operator client for the website's host controller.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/term"

	"resin/tavernkeep/internal/gamehost"
	"resin/tavernkeep/internal/worldgen"
)

const (
	defaultConfig = "/pylon/config/host.json"
	defaultSocket = "/run/pylon-host/control.sock"
	usage         = `pylon status [server]
pylon start <server>
pylon stop <server>
pylon restart <server>
pylon logs <server>
pylon console <server> <command> [args...]
pylon worlds <server>
pylon select <server> <world>
pylon generate <server> <name>
`
)

var help = map[string]string{
	"status":     "pylon status [server]\nWorld shows the live name when running, the save when stopped.\n",
	"start":      "pylon start <server>\nExample: pylon start adventure-1\n",
	"stop":       "pylon stop <server> [--yes]\nDisconnects players. --yes skips confirmation.\n",
	"restart":    "pylon restart <server> [--yes]\nDisconnects players. --yes skips confirmation.\n",
	"logs":       logsHelp,
	"console":    consoleHelp,
	"worlds":     "pylon worlds <server> [--ids]\n* marks the save used at startup. Times are in UTC.\nIDs appear when names repeat. Use --ids to always show them.\n",
	"select":     "pylon select <server> <world>\nChoose a save by name while stopped. Use the ID from pylon worlds if several share a name.\n",
	"generate":   generateHelp,
	"completion": "source <(pylon completion bash)\n",
	"help":       usage,
}

type server struct {
	ID   string `json:"id"`
	Port int    `json:"port"`
}

func servers(path string) ([]server, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// Read only the ID/port mapping. Launch arguments can contain private values.
	var cfg struct {
		Servers []server `json:"servers"`
	}
	if json.Unmarshal(data, &cfg) != nil || len(cfg.Servers) == 0 {
		return nil, errors.New("invalid or empty Pylon host configuration")
	}
	ids, ports := map[string]bool{}, map[int]bool{}
	for _, s := range cfg.Servers {
		if !gamehost.ValidServer(s.ID, s.Port) || ids[s.ID] || ports[s.Port] {
			return nil, errors.New("invalid or duplicate server ID or port in host configuration")
		}
		ids[s.ID], ports[s.Port] = true, true
	}
	slices.SortFunc(cfg.Servers, func(a, b server) int { return strings.Compare(a.ID, b.ID) })
	return cfg.Servers, nil
}

type app struct {
	in                           io.Reader
	out, errOut                  io.Writer
	interactive, color, progress bool
	width                        int // zero for redirected output
	send                         func(context.Context, gamehost.Request) (gamehost.Status, error)
	poll                         time.Duration
}

func Run(ctx context.Context, args []string) error {
	terminal := os.Getenv("TERM") != "dumb"
	_, noColor := os.LookupEnv("NO_COLOR")
	width := 0
	if terminal && term.IsTerminal(int(os.Stdout.Fd())) {
		width, _, _ = term.GetSize(int(os.Stdout.Fd()))
		if width <= 0 {
			width = 80
		}
	}
	stderrTTY := term.IsTerminal(int(os.Stderr.Fd()))
	a := app{in: os.Stdin, out: os.Stdout, errOut: os.Stderr,
		interactive: term.IsTerminal(int(os.Stdin.Fd())) && stderrTTY,
		width:       width, color: width > 0 && !noColor,
		progress: terminal && stderrTTY, poll: time.Second}
	return a.run(ctx, args)
}

func useWebsiteProbe(config, socket string) bool {
	return config == defaultConfig && socket == defaultSocket
}

func (a app) run(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("pylon", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	config := flags.String("config", defaultConfig, "")
	socket := flags.String("socket", defaultSocket, "")
	err := flags.Parse(args)
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		return fmt.Errorf("%w. Try pylon help", err)
	}
	args = flags.Args()
	if err != nil || len(args) == 0 || (args[0] == "help" && (len(args) == 1 || args[1] == "--help" || args[1] == "-h")) {
		_, err = io.WriteString(a.out, usage)
		return err
	}
	cmd, args := args[0], args[1:]
	helpArgs := args
	if cmd == "console" && len(args) > 2 {
		// Once the command starts, any flags belong to the game.
		helpArgs = args[:2]
	}
	if cmd == "help" || slices.Contains(helpArgs, "--help") || slices.Contains(helpArgs, "-h") {
		if cmd == "help" {
			if len(args) != 1 {
				return errors.New("usage: pylon help [command]")
			}
			cmd = args[0]
		}
		if msg, ok := help[cmd]; ok {
			_, err = io.WriteString(a.out, msg)
			return err
		}
		return fmt.Errorf("unknown command %q. Try pylon help", cmd)
	}
	if cmd == "completion" && slices.Equal(args, []string{"bash"}) {
		_, err = io.WriteString(a.out, bashCompletion)
		return err
	}
	// Check the entire action before contacting the controller.
	yes, showIDs := false, false
	var options worldgen.Options
	var line string
	switch cmd {
	case "status", "__complete":
		if len(args) > 1 {
			return errors.New("expected at most one server ID")
		}
	case "stop", "restart":
		yes = len(args) == 2 && args[1] == "--yes"
		if len(args) != 1 && !yes {
			return fmt.Errorf("usage: pylon %s <server> [--yes]", cmd)
		}
	case "worlds":
		showIDs = len(args) == 2 && args[1] == "--ids"
		if len(args) != 1 && !showIDs || strings.HasPrefix(args[0], "-") {
			return errors.New("usage: pylon worlds <server> [--ids]")
		}
	case "start":
		if len(args) != 1 {
			return fmt.Errorf("usage: pylon %s <server>", cmd)
		}
	case "select":
		if len(args) != 2 {
			return errors.New("usage: pylon select <server> <world>")
		}
	case "generate":
		if options, err = worldOptions(args); err != nil {
			return err
		}
	case "logs":
		if len(args) < 1 {
			return errors.New("usage: pylon logs <server>")
		}
	case "console":
		if len(args) < 2 {
			return errors.New("usage: pylon console <server> <command> [args...]")
		}
		line = strings.Join(args[1:], " ")
		if err := gamehost.ValidateConsole(line); err != nil {
			return err
		}
	case "completion":
		return errors.New("usage: pylon completion bash")
	default:
		return fmt.Errorf("unknown command %q. Try pylon help", cmd)
	}
	all, err := servers(*config)
	if err != nil {
		return err
	}
	list := all
	if len(args) > 0 {
		i := slices.IndexFunc(list, func(s server) bool { return s.ID == args[0] })
		if i < 0 {
			return fmt.Errorf("unknown server %q. Run pylon status to list server IDs", args[0])
		}
		list = list[i : i+1]
	}
	if a.send == nil {
		a.send = gamehost.NewClient(*socket).Send
	}
	s := list[0]
	switch cmd {
	case "logs":
		return runLogs(ctx, s.ID, args[1:], a.out, a.errOut)
	case "console":
		return a.console(ctx, s, line)
	case "status":
		var probes map[server]probe
		if useWebsiteProbe(*config, *socket) {
			probes = websiteStatus(ctx)
		}
		return a.status(ctx, list, probes, len(args) > 0)
	case "__complete":
		if len(args) == 0 {
			for _, row := range list {
				fmt.Fprintln(a.out, row.ID)
			}
			return nil
		}
		fallthrough
	case "worlds":
		st, err := a.read(ctx, s)
		if err != nil {
			return err
		}
		return a.worlds(st, cmd == "__complete", showIDs)
	case "select":
		return a.change(ctx, s, cmd, args[1], false)
	case "generate":
		return a.generate(ctx, s, options, all)
	default:
		return a.change(ctx, s, cmd, "", yes)
	}
}

func (a app) read(ctx context.Context, s server) (gamehost.Status, error) {
	return a.send(ctx, gamehost.Request{Server: s.ID, Port: s.Port, Action: gamehost.ActionRead})
}
