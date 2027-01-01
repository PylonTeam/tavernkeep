package gamehost

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"resin/tavernkeep/internal/worldgen"
)

const (
	consoleSocket = ".pylon-console.sock"
	// Leave room for JSON escaping in /control and keep each Linux pipe
	// write, including the newline, smaller than PIPE_BUF.
	maxConsoleBytes = 1024
)

// ValidateConsole accepts one literal tML console line. Shutdown goes through
// the normal stop flow so systemd won't treat a clean exit as a crash.
func ValidateConsole(line string) error {
	if len(line) > maxConsoleBytes || !utf8.ValidString(line) || strings.TrimSpace(line) == "" ||
		strings.IndexFunc(line, unicode.IsControl) >= 0 || strings.ContainsAny(line, "\u2028\u2029") {
		return errors.New("Expected one nonempty console line of up to 1024 bytes without control characters.")
	}
	switch strings.ToLower(strings.Fields(line)[0]) {
	case "exit", "exit-nosave":
		return errors.New("Use pylon stop or pylon restart to shut down the game.")
	}
	return nil
}

// The controller holds the instance lock through the acknowledgement. Never
// retry a command after writing it. A second admin command can undo the first.
func (s *instance) sendConsole(ctx context.Context, line string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidateConsole(line); err != nil {
		return err
	}
	if s.pending || s.state != "running" || s.invocation == "" || s.startup().stage != "" {
		return errors.New("Wait until the game is running and ready for console commands.")
	}
	deadline := time.Now().Add(1500 * time.Millisecond)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	dialer := net.Dialer{Deadline: deadline}
	conn, err := dialer.DialContext(ctx, "unix", filepath.Join(s.config.WorldDir, consoleSocket))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Game console unavailable. Check startup and whether the game is using the updated pylon-host.")
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	// DialContext no longer watches the request once the connection opens.
	// From the first write onward a lost reply must remain unconfirmed.
	if err := ctx.Err(); err != nil {
		return err
	}
	// One complete line followed by EOF. An interrupted writer must never
	// turn a partial player name into a command.
	_, err = io.WriteString(conn, s.invocation+" "+line+"\n")
	if err == nil {
		err = conn.(*net.UnixConn).CloseWrite()
	}
	if err == nil {
		var ack [1]byte
		if _, err := io.ReadFull(conn, ack[:]); err == nil && ack[0] == 1 {
			return nil
		}
	}
	return errors.New("Console delivery unconfirmed. Check the game logs before trying again.")
}

// The game wrapper holds the world lock. A socket left by a crashed wrapper
// can be replaced, but never unlink a regular file or symlink in its place.
func listenConsole(dir string) (net.Listener, error) {
	path := filepath.Join(dir, consoleSocket)
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	// pylon-game runs as pylon:pylon-worlds with UMask=0007. The controller
	// is a member of pylon-worlds. The website service is not.
	if err := os.Chmod(path, 0660); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

// Only start accepting commands after tML reports "Server started". Serialize
// clients and join the writer before the wrapper writes its final exit line.
func (s *instance) startConsole(ctx context.Context, id string, input *os.File) func() {
	listener, err := listenConsole(s.config.WorldDir)
	if err != nil {
		log.Printf("%s: game console unavailable: %v", s.config.ID, err)
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			writeConsole(ctx, conn, id, input)
			conn.Close()
		}
	}()
	return func() {
		listener.Close()
		<-done
	}
}

func writeConsole(ctx context.Context, conn net.Conn, id string, input *os.File) {
	deadline := time.Now().Add(time.Second)
	if conn.SetDeadline(deadline) != nil {
		return
	}
	// Include the separator, newline and one extra byte to detect overflow.
	request, err := io.ReadAll(io.LimitReader(conn, int64(len(id)+maxConsoleBytes+3)))
	payload, complete := strings.CutSuffix(string(request), "\n")
	line, current := strings.CutPrefix(payload, id+" ")
	if err != nil || !complete || !current || ValidateConsole(line) != nil || ctx.Err() != nil {
		return
	}
	// Linux anonymous pipes support deadlines. Some non-Linux test fixtures
	// use synchronous pipes instead.
	if err := input.SetWriteDeadline(deadline); err != nil && (runtime.GOOS == "linux" || !errors.Is(err, os.ErrNoDeadline)) {
		return
	}
	defer input.SetWriteDeadline(time.Time{})
	if _, err := input.Write(worldgen.ConsoleInput(line + "\n")); err == nil {
		conn.Write([]byte{1})
	}
}
