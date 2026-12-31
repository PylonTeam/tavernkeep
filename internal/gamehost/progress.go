package gamehost

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The wrapper and controller exchange one invocation-scoped snapshot. Old
// wrappers write just the stage. A new one may append a measured percentage
// or one of the known loading tasks, never a free-form console message.
const progressFile = ".pylon-progress"

var startupOrder = []string{"preparing", "launching", "mods", "content", "recipes", "world", "liquids", "engine", "listening", "ready"}

type startupStep struct {
	stage   string
	percent *int
	detail  string
}

func (step startupStep) marker() string {
	if step.percent != nil {
		return step.stage + " " + strconv.Itoa(*step.percent) + "%"
	}
	if step.detail != "" {
		return step.stage + " " + step.detail
	}
	return step.stage
}

// UILoadMods.SetCurrentMod prints the display name and version, but not the
// mod count. Keep the task indeterminate and drop unrecognized labels.
const modLabel = `[A-Za-z0-9][A-Za-z0-9 _-]{0,47} v[0-9]{1,6}(\.[0-9]{1,6}){1,3}`

var startupLabels = map[string]*regexp.Regexp{
	"mods":    regexp.MustCompile(`^(Finding mods|Constructing mods|Sandboxing ` + modLabel + `)$`),
	"content": regexp.MustCompile(`^(Resizing content|(Adding|Configuring|Finalizing) ` + modLabel + `)$`),
}

func startupTask(stage, value string) startupStep {
	step := startupStep{stage: stage}
	if labels := startupLabels[stage]; labels != nil && labels.MatchString(value) {
		step.detail = value
	}
	if stage == "world" || stage == "liquids" {
		if digits, ok := strings.CutSuffix(value, "%"); ok {
			if n, err := strconv.Atoi(digits); err == nil && n >= 0 && n <= 100 && digits == strconv.Itoa(n) {
				step.percent = &n
			}
		}
	}
	return step
}

func (s *instance) startup() startupStep {
	if s.state != "running" || s.invocation == "" {
		return startupStep{}
	}
	path := filepath.Join(s.config.WorldDir, progressFile)
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() > 160 {
		return startupStep{}
	}
	data, err := os.ReadFile(path)
	id, marker, ok := strings.Cut(strings.TrimSpace(string(data)), " ")
	if err != nil || !ok || id != s.invocation {
		return startupStep{}
	}
	stage, value, _ := strings.Cut(marker, " ")
	step := startupTask(stage, value)
	if stage == "ready" || !slices.Contains(startupOrder, stage) || step.marker() != marker {
		return startupStep{}
	}
	return step
}

type startupOutput struct {
	report  func(startupStep)
	last    startupStep
	line    []byte
	tooLong bool
}

func (o *startupOutput) set(stage, value string) {
	step := startupTask(stage, value)
	if stage == o.last.stage {
		if step.percent != nil {
			if o.last.percent != nil && *step.percent <= *o.last.percent {
				return
			}
		} else if step.detail == "" || step.detail == o.last.detail {
			return
		}
	} else if slices.Index(startupOrder, stage) < slices.Index(startupOrder, o.last.stage) {
		return
	}
	o.last = step
	o.report(step)
}

// stdout arrives in arbitrary chunks. Never buffer a long line or interpret
// chat as progress after the console has announced that the server is ready.
func (o *startupOutput) Write(data []byte) (int, error) {
	n := len(data)
	for len(data) > 0 && o.last.stage != "ready" {
		part, rest, complete := bytes.Cut(data, []byte{'\n'})
		data = rest
		if len(o.line)+len(part) > 512 {
			o.tooLong = true
		} else if !o.tooLong {
			o.line = append(o.line, part...)
		}
		if !complete {
			break
		}
		if o.tooLong {
			o.line, o.tooLong = o.line[:0], false
			continue
		}
		line := strings.TrimSpace(string(o.line))
		o.line = o.line[:0]
		switch {
		case line == "Finding Mods...":
			o.set("mods", "Finding mods")
		case strings.HasPrefix(line, "Sandboxing: "):
			o.set("mods", "Sandboxing "+strings.TrimPrefix(line, "Sandboxing: "))
		case line == "Constructing Mods...":
			o.set("mods", "Constructing mods")
		case line == "Resizing...":
			o.set("content", "Resizing content")
		case strings.HasPrefix(line, "Adding Content: "), strings.HasPrefix(line, "Configuring Content: "), strings.HasPrefix(line, "Finalizing Content: "):
			o.set("content", strings.Replace(line, " Content: ", " ", 1))
		case line == "Adding Recipes...":
			o.set("recipes", "")
		case line == "Loading world data", strings.HasPrefix(line, "Loading world data:"):
			o.set("world", strings.TrimSpace(strings.TrimPrefix(line, "Loading world data:")))
		case line == "Settling liquids", strings.HasPrefix(line, "Settling liquids "):
			o.set("liquids", strings.TrimPrefix(line, "Settling liquids "))
		case line == "Running engine preload...":
			o.set("engine", "")
		case strings.HasPrefix(line, "Listening on port "):
			o.set("listening", "")
		case line == "Server started":
			o.set("ready", "")
		}
	}
	return n, nil
}
