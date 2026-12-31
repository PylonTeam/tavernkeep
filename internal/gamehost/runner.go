package gamehost

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"

	"resin/tavernkeep/internal/worldgen"
)

// RunGame runs one systemd instance. A missing world directory on a different
// server must not prevent this instance from starting.
func RunGame(ctx context.Context, cfg Config, id string) error {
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
	return s.runGame(ctx, cfg.PackRoot)
}

func (s *instance) runGame(ctx context.Context, packRoot string) error {
	if s.problem != "" {
		return errors.New(s.problem)
	}
	list, err := worlds(s.config.WorldDir)
	if err != nil {
		return err
	}
	var file string
	for _, w := range list {
		if w.ID == s.selected {
			file = w.file
			break
		}
	}
	if file == "" {
		return errors.New("select an available world before starting")
	}
	if !s.portFree() {
		return fmt.Errorf("game port %d is in use", s.config.Port)
	}
	if err := installAssigned(packRoot, s.config, file); err != nil {
		return fmt.Errorf("prepare assigned game files: %w", err)
	}

	launch := s.config.Launch
	args := append([]string{}, launch.Args...)
	args = append(args, "-server", "-port", strconv.Itoa(s.config.Port), "-world", file)
	// CommandContext would kill tML on SIGTERM, skipping the world save.
	cmd := exec.Command(launch.Executable, args...)
	cmd.Dir = launch.Dir
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if ctx.Err() != nil {
		return nil
	}
	input, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", s.config.ID, err)
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("%s exited unexpectedly: %w", s.config.ID, err)
		}
		return fmt.Errorf("%s exited unexpectedly", s.config.ID)
	case <-ctx.Done():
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
