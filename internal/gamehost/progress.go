package gamehost

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
)

// The game wrapper and controller are separate processes. Publish only a
// milestone, tagged with the systemd invocation that actually produced it.
const progressFile = ".pylon-progress"

func (s *instance) startupStage() string {
	if s.state != "running" || s.invocation == "" {
		return ""
	}
	path := filepath.Join(s.config.WorldDir, progressFile)
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() > 96 {
		return ""
	}
	data, err := os.ReadFile(path)
	id, stage, ok := strings.Cut(strings.TrimSpace(string(data)), " ")
	if err != nil || !ok || id != s.invocation {
		return ""
	}
	switch stage {
	case "preparing", "launching", "mods", "content", "recipes", "world", "liquids", "engine", "listening":
		return stage
	}
	return ""
}

type startupOutput struct {
	report func(string)
	stage  string
	line   []byte
}

func (o *startupOutput) set(stage string) {
	if o.stage != stage {
		o.stage = stage
		o.report(stage)
	}
}

// stdout arrives in arbitrary chunks. Never buffer a long line or interpret
// chat as progress after the console has announced that the server is ready.
func (o *startupOutput) Write(data []byte) (int, error) {
	n := len(data)
	for len(data) > 0 && o.stage != "ready" {
		part, rest, complete := bytes.Cut(data, []byte{'\n'})
		data = rest
		o.line = append(o.line, part[:min(len(part), 512-len(o.line))]...)
		if !complete {
			break
		}
		line := strings.TrimSpace(string(o.line))
		o.line = o.line[:0]
		switch {
		case line == "Finding Mods..." || strings.HasPrefix(line, "Sandboxing: ") || line == "Constructing Mods...":
			o.set("mods")
		case strings.HasPrefix(line, "Adding Content: ") || strings.HasPrefix(line, "Configuring Content: ") || strings.HasPrefix(line, "Finalizing Content: "):
			o.set("content")
		case line == "Adding Recipes...":
			o.set("recipes")
		case strings.HasPrefix(line, "Loading world data"):
			o.set("world")
		case strings.HasPrefix(line, "Settling liquids"):
			o.set("liquids")
		case line == "Running engine preload...":
			o.set("engine")
		case strings.HasPrefix(line, "Listening on port "):
			o.set("listening")
		case line == "Server started":
			o.set("ready")
		}
	}
	return n, nil
}
