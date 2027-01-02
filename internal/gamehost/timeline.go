package gamehost

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"resin/tavernkeep/internal/worldgen"
)

// Operation records observed transitions, independently of status reads or
// revision changes. All timestamps, including the clock sample, are Unix ms.
// Keep only the current or most recently finished operation per instance.
type Operation struct {
	ID         string          `json:"id"`
	Kind       string          `json:"kind"`
	State      string          `json:"state"`
	StartedAt  int64           `json:"startedAt"`
	EndedAt    int64           `json:"endedAt,omitempty"`
	ServerNow  int64           `json:"serverNow"`
	Steps      []OperationStep `json:"steps"`
	active     int
	cancelling bool
	runner     string
}

type OperationStep struct {
	ID        string    `json:"id"`
	Label     string    `json:"label"`
	State     string    `json:"state"`
	StartedAt int64     `json:"startedAt,omitempty"`
	EndedAt   int64     `json:"endedAt,omitempty"`
	Estimated bool      `json:"estimated,omitempty"`
	Log       []StepLog `json:"log,omitempty"`
}

// StepLog only contains allowlisted events. At is the observation time in Unix milliseconds.
type StepLog struct {
	At   int64  `json:"at"`
	Text string `json:"text"`
}

func (op *Operation) log(at int64, text string) {
	step := &op.Steps[op.active]
	step.Log = append(step.Log, StepLog{At: max(at, step.StartedAt), Text: text})
}

func nowMS() int64 { return time.Now().UnixMilli() }

func (op *Operation) snapshot() *Operation {
	if op == nil {
		return nil
	}
	result := *op
	result.Steps = slices.Clone(op.Steps)
	for i := range result.Steps {
		result.Steps[i].Log = slices.Clone(result.Steps[i].Log)
	}
	result.ServerNow = max(nowMS(), op.EndedAt, op.Steps[op.active].StartedAt)
	return &result
}

func (op *Operation) add(id, label string) {
	op.Steps = append(op.Steps, OperationStep{ID: id, Label: label, State: "pending"})
}

func (op *Operation) addStart() {
	op.add("service", "Start game service")
	op.add("preparing", "Prepare server files")
	op.add("launching", "Launch tModLoader")
	op.add("mods", "Load mods")
	op.add("content", "Load mod content")
	op.add("recipes", "Add recipes")
	op.add("world", "Load world")
	op.add("liquids", "Settle liquids")
	op.add("engine", "Start game engine")
	op.add("listening", "Open server port")
}

func (op *Operation) addStop(prefix string) {
	op.add(prefix+"stop", "Request shutdown")
	op.add(prefix+"saving", "Save world and exit")
	op.add(prefix+"confirm", "Confirm shutdown")
}

func newOperation(kind string, at int64) *Operation {
	op := &Operation{ID: rand.Text(), Kind: kind, State: "running", StartedAt: at}
	switch kind {
	case "stop", "restart":
		op.addStop("")
		if kind == "restart" {
			op.addStart()
		}
	case "start":
		op.addStart()
	case "generate":
		op.add("prepare", "Prepare world generator")
		op.add("generate", "Generate world")
		op.add("save", "Save world")
		op.add("verify", "Check world files")
		op.add("archive", "Archive previous worlds")
		op.add("select", "Publish and select world")
	}
	op.Steps[0].State, op.Steps[0].StartedAt = "running", at
	return op
}

func (op *Operation) running() bool { return op != nil && op.State == "running" }

// Unknown or missed stages never receive an invented duration. Repeated
// percentages and details within a stage do not restart its timer.
func (op *Operation) advance(id string, at int64) {
	if !op.running() || at == 0 {
		return
	}
	for i := op.active + 1; i < len(op.Steps); i++ {
		if op.Steps[i].ID != id {
			continue
		}
		current := &op.Steps[op.active]
		at = max(at, current.StartedAt)
		if current.State == "running" {
			current.State, current.EndedAt = "complete", at
		}
		for j := op.active + 1; j < i; j++ {
			op.Steps[j].State = "skipped"
		}
		op.active = i
		op.Steps[i].State, op.Steps[i].StartedAt = "running", at
		return
	}
}

func (op *Operation) finish(state string, at int64) {
	if !op.running() {
		return
	}
	step := &op.Steps[op.active]
	at = max(at, step.StartedAt)
	step.State, step.EndedAt = state, at
	for i := op.active + 1; i < len(op.Steps); i++ {
		op.Steps[i].State = "skipped"
	}
	if op.cancelling && state == "complete" {
		state = "cancelled"
	}
	op.State, op.EndedAt = state, at
}

func (s *instance) beginStop(restart bool) {
	at := nowMS()
	if restart {
		s.operation = newOperation("restart", at)
		return
	}
	op := s.operation
	if op.running() && (op.Kind == "start" || op.Kind == "restart") {
		op.cancelling = true
		op.Steps[op.active].State, op.Steps[op.active].EndedAt = "cancelled", at
		op.addStop("cancel-")
		op.advance("cancel-stop", at)
		return
	}
	s.operation = newOperation("stop", at)
}

func (s *instance) observeStop(verify bool) {
	op := s.operation
	prefix := ""
	if op.cancelling {
		prefix = "cancel-"
	}
	events := s.runnerTimes(s.invocation)
	op.advance(prefix+"saving", events["saving"])
	// systemctl may complete its job even when the child failed to save.
	// Do not display a successful save while awaiting the unit result.
	if failed := events["failed"]; events["saving"] >= op.StartedAt && failed >= events["saving"] {
		return
	}
	op.advance(prefix+"confirm", events["exited"])
	if verify {
		op.advance(prefix+"confirm", nowMS())
	}
}

// A read can be the first since launch. Replay every recorded transition,
// even if several stages passed before the browser opened the Host panel.
func (s *instance) observeStartup(invocation string) {
	op := s.operation
	if !op.running() || op.cancelling || (op.Kind != "start" && op.Kind != "restart") {
		return
	}
	// systemd may retry a failed launch without a new controller request.
	// Keep the request and a manual restart's shutdown, but replay only
	// the replacement runner's stages. Its ID can be blank between tries.
	if invocation != "" {
		if op.runner != "" && op.runner != invocation {
			op.active = slices.IndexFunc(op.Steps, func(step OperationStep) bool { return step.ID == "service" })
			service := &op.Steps[op.active]
			service.State, service.EndedAt, service.Estimated = "running", 0, false
			for i := op.active + 1; i < len(op.Steps); i++ {
				step := &op.Steps[i]
				*step = OperationStep{ID: step.ID, Label: step.Label, State: "pending"}
			}
		}
		op.runner = invocation
	}
	events, logs := s.runnerSnapshot(invocation)
	for _, id := range startupOrder {
		if at := events[id]; at >= op.StartedAt {
			if id == "ready" {
				op.log(at, "Server started")
				op.finish("complete", at)
				return
			}
			op.advance(id, at)
			// A snapshot includes the entire stage, even when it spanned
			// several polls. Never append a previously observed line twice.
			if step := &op.Steps[op.active]; step.ID == id && len(logs[id]) > 0 {
				step.Log = logs[id]
			}
		}
	}
	if IsStopped(s.state) {
		at := events["failed"]
		if at < op.StartedAt {
			at = nowMS()
		}
		op.log(at, "Game service stopped before startup completed")
		op.finish("failed", at)
	} else if s.state == "running" {
		// Older wrappers only publish the current stage. Mark observations
		// as estimates and never claim earlier stages were timed.
		step := s.startupMarker()
		if at := s.consoleReadyAt(); at != 0 {
			op.Steps[op.active].Estimated = true
			op.log(at, "Game console ready")
			op.finish("complete", at)
		} else if step.stage == "ready" {
			op.Steps[op.active].Estimated = true
			at := nowMS()
			op.log(at, "Server started")
			op.finish("complete", at)
		} else if step.stage != "" && len(events) == 0 {
			op.Steps[op.active].Estimated = true
			op.advance(step.stage, nowMS())
			op.Steps[op.active].Estimated = true
		}
	}
}

// Use pass numbers for identity because names can repeat. Vanilla's rounded
// readings can cover several passes. Time that range as one estimate.
func (op *Operation) generationProgress(p worldgen.Progress, at int64) {
	if len(p.Passes) > 0 && op.Steps[2].ID == "save" {
		op.Steps[1].Label = "Start world generator"
		passes := make([]OperationStep, len(p.Passes))
		for i, name := range p.Passes {
			passes[i] = OperationStep{ID: fmt.Sprintf("pass-%d", i+1), Label: name, State: "pending"}
		}
		op.Steps = slices.Insert(op.Steps, 2, passes...)
	}
	if p.PassesComplete {
		op.advance("save", at)
		return
	}
	n, end := p.PassNumber, p.PassRangeEnd
	if n < 1 || n > len(p.Passes) || n+1 < op.active {
		return
	}
	if n+1 != op.active {
		op.advance(fmt.Sprintf("pass-%d", n), at)
	}
	if end >= n && end <= len(p.Passes) {
		step := &op.Steps[n+1]
		step.Estimated = true
		if end > n {
			step.Label = fmt.Sprintf("Passes %d–%d · %s … %s", n, end, p.Passes[n-1], p.Passes[end-1])
		}
	}
}

func (s *instance) generationStep(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.operation.advance(id, nowMS())
}

// The wrapper creates the console only after "Server started". A crash
// can leave a stale socket, so ignore timestamps predating this operation.
// This fallback is for display only and never authorizes a console command.
func (s *instance) consoleReadyAt() int64 {
	fi, err := os.Lstat(filepath.Join(s.config.WorldDir, consoleSocket))
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return 0
	}
	at := fi.ModTime().UnixMilli()
	if (s.operation != nil && at < s.operation.StartedAt) || at > nowMS() {
		return 0
	}
	return at
}

// Readiness is an inexpensive hint. Never block all slots on systemctl or
// generation, and never expose operation contents on a public server list.
func (s *instance) transitionHint() string {
	if !s.mu.TryLock() {
		return "busy"
	}
	defer s.mu.Unlock()
	if s.operation != nil && !s.operation.running() {
		return ""
	}
	switch s.state {
	case "stopping", "restarting":
		return s.state
	case "starting", "running":
		if s.state == "running" && !s.operation.running() {
			return ""
		}
		// A CLI caller may disconnect after starting the service, before a
		// host.read ever learns the new invocation. Bound hints even if
		// the service fails without publishing a progress file.
		if s.operation != nil && nowMS()-s.operation.StartedAt > (5*time.Minute).Milliseconds() {
			return ""
		}
		if s.consoleReadyAt() != 0 {
			return ""
		}
		if events := s.runnerTimes(s.invocation); events["ready"] != 0 || events["failed"] != 0 {
			return ""
		}
		return "starting"
	}
	return ""
}
