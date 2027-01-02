package gamehost

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// Never treat command switches or long account identifiers as mod names.
var privateLabel = regexp.MustCompile(`(?i)([0-9]{12,}|(^| )-|\b(password|token|steamid|secret|authorization)\b)`)

func startupTask(stage, value string) startupStep {
	step := startupStep{stage: stage}
	if labels := startupLabels[stage]; labels != nil && labels.MatchString(value) && !privateLabel.MatchString(value) {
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

const (
	filesReady   = "Server files prepared"
	dotnetLaunch = "dotnet tModLoader.dll -server"
)

var startupMessages = map[string]string{
	"preparing": "Check assigned mod pack",
	"launching": "Launch dedicated server",
	"recipes":   "Adding recipes",
	"world":     "Loading world data",
	"liquids":   "Settling liquids",
	"engine":    "Running engine preload",
	"listening": "Listening on server port",
}

func (step startupStep) logText() string {
	if step.detail != "" {
		return step.detail
	}
	text := startupMessages[step.stage]
	if step.percent != nil {
		text += " " + strconv.Itoa(*step.percent) + "%"
	}
	return text
}

func validStartupLine(stage, text string) bool {
	if text == "" {
		return false
	}
	if stage == "preparing" && text == filesReady || stage == "launching" && text == dotnetLaunch {
		return true
	}
	value := strings.TrimPrefix(text, startupMessages[stage]+" ")
	return startupTask(stage, value).logText() == text
}

func (s *instance) startup() startupStep {
	step := s.startupMarker()
	if step.stage == "ready" {
		return startupStep{}
	}
	return step
}

func (s *instance) startupMarker() startupStep {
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
	if !slices.Contains(startupOrder, stage) || step.marker() != marker {
		return startupStep{}
	}
	return step
}

// Keep the legacy current-stage marker. One atomic snapshot contains both
// the first time of each stage and the observed details between transitions.
const runnerTimeFile = ".pylon-step-times"

// Leave space for a final ready or failed line from the controller.
const runnerLineLimit = 95
const runnerFileLimit = 64 << 10

type runnerClock struct {
	mu         sync.Mutex
	Invocation string
	Times      map[string]int64
	Log        map[string][]StepLog `json:",omitempty"`
}

// Startup output is read concurrently with a shutdown request.
func (clock *runnerClock) mark(s *instance, event string) {
	clock.record(s, event, "")
}

func (clock *runnerClock) record(s *instance, event, text string) {
	if clock.Invocation == "" {
		return
	}
	clock.mu.Lock()
	defer clock.mu.Unlock()
	if clock.Times["saving"] != 0 && slices.Contains(startupOrder, event) {
		return
	}
	at := nowMS()
	if clock.Times[event] == 0 {
		clock.Times[event] = at
	} else if text == "" {
		return
	}
	if text != "" {
		if clock.Log == nil {
			clock.Log = make(map[string][]StepLog)
		}
		lines := clock.Log[event]
		if len(lines) > 0 && lines[len(lines)-1].Text == text {
			return
		}
		// Preserve the first events and the most recent observation if full.
		clock.Log[event] = append(lines[:min(len(lines), runnerLineLimit-1)], StepLog{At: at, Text: text})
	}
	if data, err := json.Marshal(clock); err == nil && len(data) < runnerFileLimit {
		_ = s.store(runnerTimeFile, string(data))
	}
}

func (s *instance) runnerTimes(invocation string) map[string]int64 {
	times, _ := s.runnerSnapshot(invocation)
	return times
}

func (s *instance) runnerSnapshot(invocation string) (map[string]int64, map[string][]StepLog) {
	if invocation == "" {
		return nil, nil
	}
	path := filepath.Join(s.config.WorldDir, runnerTimeFile)
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() || info.Size() > runnerFileLimit {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, runnerFileLimit+1))
	var clock runnerClock
	if err != nil || len(data) > runnerFileLimit || json.Unmarshal(data, &clock) != nil || clock.Invocation != invocation {
		return nil, nil
	}
	now := nowMS()
	for id, at := range clock.Times {
		if at <= 0 || at > now || (!slices.Contains(startupOrder, id) && id != "saving" && id != "exited" && id != "failed") {
			return nil, nil
		}
	}
	// The game account owns this file. Never trust raw strings or timestamps
	// from it, even when the file belongs to the expected invocation.
	for id := range clock.Log {
		if !slices.Contains(startupOrder, id) || id == "ready" || clock.Times[id] == 0 {
			return nil, nil
		}
	}
	last := int64(0)
	for _, id := range startupOrder {
		if clock.Times[id] == 0 {
			continue
		}
		if clock.Times[id] < last || len(clock.Log[id]) > runnerLineLimit {
			return nil, nil
		}
		last = clock.Times[id]
		for _, line := range clock.Log[id] {
			if line.At < last || line.At > now || !validStartupLine(id, line.Text) {
				return nil, nil
			}
			last = line.At
		}
	}
	if failed := clock.Times["failed"]; failed != 0 && failed < last {
		return nil, nil
	}
	return clock.Times, clock.Log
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
