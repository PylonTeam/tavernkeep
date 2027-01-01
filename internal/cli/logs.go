package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"resin/tavernkeep/internal/gamehost"
)

const logsHelp = `pylon logs <server>
  -f, --follow   Stream logs
  -n, --lines N  Last N entries (default 50)
`

func journalArgs(id string, args []string) ([]string, error) {
	if !gamehost.ValidServerID(id) {
		return nil, errors.New("invalid game server ID")
	}
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	// Never echo untrusted flag values or pass them through to journalctl.
	fs.SetOutput(io.Discard)
	var lines string
	var follow bool
	fs.StringVar(&lines, "lines", "50", "")
	fs.StringVar(&lines, "n", "50", "")
	fs.BoolVar(&follow, "follow", false, "")
	fs.BoolVar(&follow, "f", false, "")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil, err
	} else if err != nil || fs.NArg() != 0 {
		return nil, errors.New("invalid logs options, use -n N or -f")
	}
	count, err := strconv.Atoi(lines)
	if err != nil || count < 0 {
		return nil, errors.New("line count must be a nonnegative integer")
	}
	argv := []string{"--no-pager", "-u", "pylon-game@" + id + ".service",
		"-n", strconv.Itoa(count), "-o", "json", "--output-fields=MESSAGE"}
	if follow {
		argv = append(argv, "-f")
	}
	return argv, nil
}

func runLogs(ctx context.Context, id string, args []string, out, errOut io.Writer) error {
	argv, err := journalArgs(id, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err = io.WriteString(out, logsHelp)
		return err
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/journalctl", argv...)
	cmd.Env = []string{"SYSTEMD_COLORS=0", "SYSTEMD_URLIFY=0", "LC_ALL=C.UTF-8"}
	cmd.Stderr = errOut
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return fmt.Errorf("start journalctl: %w", err)
	}
	if err = writeJournal(pipe, out); err != nil {
		cancel() // Stop --follow if the reader closed its pipe.
	}
	waitErr := cmd.Wait()
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if waitErr != nil {
		return fmt.Errorf("read game journal: %w", waitErr)
	}
	return nil
}

var (
	journalANSI    = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]")
	journalPrivate = regexp.MustCompile(`(?i)launch parameters|command line|/pylon/(?:secrets|keys|config/official|backend/secret)/` +
		`|(?:^|\s)-{1,2}(?:official|pass|config)\b|\b(?:authorization|bearer|cookie)\b` +
		`|\b[\w-]*(?:password|passwd|secret|token|(?:api|official)[ _-]?key)\b`)
	journalConfig = regexp.MustCompile(`(?i)server[ _-]?config|modconfigs?\b|(?:^|:\s*)(?:[{}"]|\[\s*["{]|[a-z_]\w*\s*=)`)
	journalPoll   = regexp.MustCompile(`(?i)\bdebug\b.*(?:web|http|poll|/live/|/admin/)`)
)

func journalMessage(s string) string {
	s = journalANSI.ReplaceAllString(s, "")
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if journalPrivate.MatchString(s) || journalConfig.MatchString(s) || journalPoll.MatchString(s) {
		return ""
	}
	return s
}

func writeJournal(r io.Reader, out io.Writer) error {
	// JSON preserves entry boundaries even for multiline messages. Requesting
	// only MESSAGE keeps the process environment and command line out of scope.
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		var row struct {
			Stamp   string          `json:"__REALTIME_TIMESTAMP"`
			Message json.RawMessage `json:"MESSAGE"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			return errors.New("invalid journalctl JSON entry")
		}
		// journalctl renders binary fields as arrays and oversized fields as null.
		if len(row.Message) == 0 || row.Message[0] != '"' {
			continue
		}
		var message string
		if err := json.Unmarshal(row.Message, &message); err != nil {
			return errors.New("invalid journal message")
		}
		if message = journalMessage(message); message == "" {
			continue
		}
		if micros, err := strconv.ParseInt(row.Stamp, 10, 64); err == nil {
			message = time.UnixMicro(micros).UTC().Format(time.RFC3339) + " " + message
		}
		if _, err := fmt.Fprintln(out, message); err != nil {
			return err
		}
	}
	return scanner.Err()
}
