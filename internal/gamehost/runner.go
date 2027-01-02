package gamehost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"resin/tavernkeep/internal/worldgen"
)

// RunGame runs one systemd instance. A missing world directory on a different
// server must not prevent this instance from starting.
func RunGame(ctx context.Context, cfg Config, id string) error {
	return withWorld(cfg, id, func(s *instance, file string) error {
		return s.runGame(ctx, cfg.PackRoot, file)
	})
}

// PreparePack installs a stopped slot's assignment without launching tML.
func PreparePack(cfg Config, id string) error {
	return withWorld(cfg, id, func(s *instance, file string) error {
		return installAssigned(cfg.PackRoot, s.config, file)
	})
}

func withWorld(cfg Config, id string, use func(*instance, string) error) error {
	var target *Server
	for i := range cfg.Servers {
		if cfg.Servers[i].ID == id {
			if target != nil {
				return fmt.Errorf("duplicate game server %q", id)
			}
			target = &cfg.Servers[i]
		}
	}
	if target == nil || id == "" {
		return fmt.Errorf("unknown game server %q", id)
	}
	// The selection must stay fixed from the first read until tML finishes
	// saving the world and exits.
	release, err := lockWorld(target.WorldDir)
	if err != nil {
		return err
	}
	defer release()
	s, err := configuredInstance(*target)
	if err != nil {
		return err
	}
	list, err := worlds(s.config.WorldDir)
	if err != nil {
		return err
	}
	if err := s.refreshSelection(list); err != nil {
		return err
	}
	var file string
	for _, w := range list {
		if w.ID == s.selected {
			file = w.file
			break
		}
	}
	return use(s, file)
}

// Recognize only the direct or env-wrapped tML command. Never display
// executable paths, environment variables, credentials or other arguments.
func launchDescription(launch worldgen.Host) string {
	exe, args := launch.Executable, launch.Args
	if filepath.Base(exe) == "env" {
		for len(args) > 0 && strings.Contains(args[0], "=") {
			args = args[1:]
		}
		if len(args) > 0 {
			exe, args = args[0], args[1:]
		}
	}
	if filepath.Base(exe) == "dotnet" && len(args) > 0 && filepath.Base(args[0]) == "tModLoader.dll" {
		return dotnetLaunch
	}
	return startupMessages["launching"]
}

func (s *instance) runGame(ctx context.Context, packRoot, file string) (result error) {
	if file == "" {
		return errors.New("select an available world before starting")
	}
	if !s.portFree() {
		return fmt.Errorf("game port %d is in use", s.config.Port)
	}
	id := os.Getenv("INVOCATION_ID")
	clock := runnerClock{Invocation: id, Times: make(map[string]int64)}
	defer func() {
		if result != nil {
			clock.mark(s, "failed")
		} else {
			clock.mark(s, "exited")
		}
	}()
	ready := make(chan struct{}, 1)
	launch := s.config.Launch
	output := &startupOutput{report: func(step startupStep) {
		if id != "" {
			// Progress is advisory. It must never prevent starting or saving.
			text := step.logText()
			if step.stage == "launching" {
				text = launchDescription(launch)
			}
			clock.record(s, step.stage, text)
			_ = s.store(progressFile, id+" "+step.marker())
			if step.stage == "ready" {
				ready <- struct{}{}
			}
		}
	}}
	output.set("preparing", "")
	if err := installAssigned(packRoot, s.config, file); err != nil {
		return fmt.Errorf("prepare assigned game files: %w", err)
	}
	clock.record(s, "preparing", filesReady)

	args := append([]string{}, launch.Args...)
	args = append(args, "-server", "-port", strconv.Itoa(s.config.Port), "-world", file)
	// CommandContext would kill tML on SIGTERM, skipping the world save.
	cmd := exec.Command(launch.Executable, args...)
	cmd.Dir = launch.Dir
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if id != "" {
		cmd.Stdout = io.MultiWriter(os.Stdout, output)
		cmd.WaitDelay = 2 * time.Second // a descendant may inherit stdout
	}
	if ctx.Err() != nil {
		return nil
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	output.set("launching", "")
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", s.config.ID, err)
	}

	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		if errors.Is(err, exec.ErrWaitDelay) {
			// tML itself exited successfully. An inherited stdout descriptor
			// must not turn a clean save into a failed restart.
			err = nil
		}
		done <- err
	}()
	closeConsole := func() {}
	for {
		select {
		case <-ready:
			if pipe, ok := input.(*os.File); ok {
				closeConsole = s.startConsole(ctx, id, pipe)
			}
		case err := <-done:
			closeConsole()
			if err != nil {
				return fmt.Errorf("%s exited unexpectedly: %w", s.config.ID, err)
			}
			return fmt.Errorf("%s exited unexpectedly", s.config.ID)
		case <-ctx.Done():
			closeConsole()
			clock.mark(s, "saving")
			_, writeErr := input.Write(worldgen.ConsoleInput("exit\n"))
			// Even a failed write must not release the world while tML is alive.
			if err := <-done; err != nil {
				return fmt.Errorf("stop %s: %w", s.config.ID, err)
			}
			if writeErr != nil {
				return fmt.Errorf("request save and exit for %s: %w", s.config.ID, writeErr)
			}
			return nil
		}
	}
}
