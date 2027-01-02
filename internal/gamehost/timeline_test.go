package gamehost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"resin/tavernkeep/internal/worldgen"
)

func operationStep(t *testing.T, op *Operation, id string) OperationStep {
	t.Helper()
	for _, step := range op.Steps {
		if step.ID == id {
			return step
		}
	}
	t.Fatalf("no %q step in %+v", id, op)
	return OperationStep{}
}

func TestOperationGenerationPasses(t *testing.T) {
	op := newOperation("generate", 100)
	op.advance("generate", 150)
	p := worldgen.Progress{Passes: []string{"Caves", "Caves", "Rivers", "Trees", "Chests"}}
	op.generationProgress(p, 200)
	p.PassNumber = 1
	op.generationProgress(p, 300)
	first := op.snapshot()
	op.generationProgress(p, 350)
	p.PassNumber = 2
	op.generationProgress(p, 500)
	p.PassNumber, p.PassRangeEnd = 3, 4
	op.generationProgress(p, 610)
	p.PassNumber, p.PassRangeEnd = 5, 5
	op.generationProgress(p, 850)
	p.PassesComplete = true
	op.generationProgress(p, 900)
	op.advance("verify", 930)
	op.advance("select", 970)
	op.finish("complete", 1000)
	if first.Steps[2].State != "running" || first.Steps[2].EndedAt != 0 || op.Steps[2].StartedAt != 300 ||
		op.Steps[2].EndedAt != 500 || op.Steps[3].StartedAt != 500 || op.Steps[3].Label != op.Steps[2].Label {
		t.Fatalf("mixed repeated names or reset an active timer: %+v", op.Steps)
	}
	estimate := operationStep(t, op, "pass-3")
	if !estimate.Estimated || !strings.Contains(estimate.Label, "3–4") || estimate.EndedAt != 850 ||
		op.Steps[5].State != "skipped" || op.Steps[5].StartedAt != 0 || !op.Steps[6].Estimated ||
		operationStep(t, op, "archive").State != "skipped" {
		t.Fatalf("misrepresented estimates: %+v", op.Steps)
	}
}

func TestOperationReloadRestartAndStop(t *testing.T) {
	h, server := fixture(t)
	slot := h.servers[server.ID]
	launched := require(t, h, server.request("start", waitFor(t, h, server, "stopped")))
	if slot.transitionHint() != "starting" {
		t.Fatal("no starting hint")
	}
	// A fast startup crosses several boundaries before the first host read.
	times := map[string]int64{"preparing": nowMS(), "launching": nowMS(), "world": nowMS()}
	write := func(invocation string) {
		t.Helper()
		data, err := json.Marshal(&runnerClock{Invocation: invocation, Times: times})
		if err != nil {
			t.Fatal(err)
		}
		if err := slot.store(runnerTimeFile, string(data)); err != nil {
			t.Fatal(err)
		}
	}
	write("1")
	now := waitFor(t, h, server, "running")
	reload := waitFor(t, h, server, "running")
	if now.Operation.ID != launched.Operation.ID || now.Operation.ID != reload.Operation.ID || now.Revision != reload.Revision ||
		!reflect.DeepEqual(now.Operation.Steps, reload.Operation.Steps) || operationStep(t, now.Operation, "world").State != "running" ||
		operationStep(t, now.Operation, "launching").EndedAt != times["world"] || operationStep(t, now.Operation, "mods").StartedAt != 0 {
		t.Fatalf("lost launch history on refresh: %+v", now.Operation)
	}
	times["ready"] = nowMS()
	write("1")
	done := waitFor(t, h, server, "running")
	if done.Operation.State != "complete" || done.Operation.EndedAt != times["ready"] || slot.transitionHint() != "" {
		t.Fatalf("wrong readiness: %+v", done.Operation)
	}
	// Simulate the runner responding to SIGTERM while systemctl waits for the save.
	original := h.unit
	h.unit = func(ctx context.Context, id, action string) (unitStatus, error) {
		if action == "stop" {
			clock := runnerClock{Invocation: "1", Times: times}
			clock.mark(slot, "saving")
			clock.mark(slot, "exited")
		}
		return original(ctx, id, action)
	}
	restart := require(t, h, server.request("restart", done))
	restarted := waitFor(t, h, server, "running")
	if restart.Operation.ID == done.Operation.ID || restart.Operation.ID != restarted.Operation.ID ||
		restarted.Operation.Kind != "restart" || restarted.Operation.State != "running" ||
		operationStep(t, restarted.Operation, "saving").State != "complete" || operationStep(t, restarted.Operation, "confirm").State != "complete" ||
		operationStep(t, restarted.Operation, "service").State != "running" {
		t.Fatalf("restart carried stale readiness or lost the save: %+v", restarted.Operation)
	}
	times = map[string]int64{"preparing": nowMS(), "ready": nowMS()}
	write("3")
	restarted = waitFor(t, h, server, "running")
	if restarted.Operation.State != "complete" {
		t.Fatal(restarted.Operation)
	}
	h.unit = original
	require(t, h, server.request("stop", restarted))
	stopped := waitFor(t, h, server, "stopped")
	if stopped.Operation.Kind != "stop" || stopped.Operation.State != "complete" || stopped.Operation.EndedAt == 0 ||
		stopped.Operation.ServerNow < stopped.Operation.EndedAt {
		t.Fatal(stopped.Operation)
	}
}

func TestOperationReadyHint(t *testing.T) {
	h, s := fixture(t)
	slot := h.servers[s.ID]
	require(t, h, s.request("start", waitFor(t, h, s, "stopped")))
	waitFor(t, h, s, "running")
	clock := runnerClock{Invocation: "1", Times: make(map[string]int64)}
	clock.mark(slot, "preparing")
	if runtime.GOOS == "windows" {
		// Windows can expose Unix sockets as reparse points. Exercise
		// the legacy readiness marker when the final clock write failed.
		if err := slot.store(progressFile, "1 ready"); err != nil {
			t.Fatal(err)
		}
	} else {
		listener, err := listenConsole(s.WorldDir)
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		// Linux can stamp a new socket at the previous clock tick. Set
		// both times explicitly so a fast fixture tests the real boundary.
		path := filepath.Join(s.WorldDir, consoleSocket)
		stale := time.UnixMilli(slot.operation.StartedAt - 1)
		if err := os.Chtimes(path, stale, stale); err != nil {
			t.Fatal(err)
		}
		if slot.consoleReadyAt() != 0 {
			t.Fatal("accepted a stale console")
		}
		current := time.Now()
		if err := os.Chtimes(path, current, current); err != nil {
			t.Fatal(err)
		}
		if slot.consoleReadyAt() == 0 {
			t.Fatal("missing current console")
		}
	}
	st := waitFor(t, h, s, "running")
	if st.Operation.State != "complete" || !operationStep(t, st.Operation, "preparing").Estimated {
		t.Fatalf("missed fallback readiness: %+v", st.Operation)
	}
}

func TestOperationCancelStartup(t *testing.T) {
	h, s := fixture(t)
	slot := h.servers[s.ID]
	launch := require(t, h, s.request("start", waitFor(t, h, s, "stopped")))
	if err := slot.store(progressFile, "1 world 42%"); err != nil {
		t.Fatal(err)
	}
	loading := waitFor(t, h, s, "running")
	if !operationStep(t, loading.Operation, "world").Estimated {
		t.Fatal("legacy stage did not report estimated time")
	}
	requested := require(t, h, s.request("stop", loading))
	if requested.State != "stopping" || requested.Operation.State != "running" || requested.Operation.ID != launch.Operation.ID ||
		operationStep(t, requested.Operation, "world").State != "cancelled" {
		t.Fatalf("lost cancelled stage: %+v", requested.Operation)
	}
	done := waitFor(t, h, s, "stopped")
	if done.Operation.State != "cancelled" || operationStep(t, done.Operation, "cancel-confirm").State != "complete" ||
		operationStep(t, done.Operation, "listening").StartedAt != 0 || slot.transitionHint() != "" {
		t.Fatal(done.Operation)
	}
}

func TestOperationStartupFailure(t *testing.T) {
	h, s := fixture(t)
	unit := stub(h)
	st := waitFor(t, h, s, "stopped")
	h.unit = func(ctx context.Context, id, action string) (unitStatus, error) {
		if action == "start" {
			return unitStatus{}, errors.New("private service error")
		}
		return unit.command(ctx, id, action)
	}
	if _, err := h.Apply(s.request("start", st)); err == nil {
		t.Fatal("start should fail")
	}
	refused := waitFor(t, h, s, "stopped")
	if refused.Operation.State != "failed" || refused.Problem == "" || strings.Contains(refused.Problem, "private") {
		t.Fatalf("unexpected service failure: %+v", refused)
	}
	if lines := operationStep(t, refused.Operation, "service").Log; len(lines) != 2 ||
		lines[0].Text != "systemctl start" || lines[1].Text != "Could not start the game service" {
		t.Fatalf("unsafe or missing service failure: %+v", lines)
	}
	h.unit = unit.command
	require(t, h, s.request("start", refused))
	waitFor(t, h, s, "running")
	slot := h.servers[s.ID]
	clock := runnerClock{Invocation: "1", Times: make(map[string]int64)}
	clock.mark(slot, "preparing")
	clock.record(slot, "mods", "Sandboxing Atlas v1.2")
	clock.mark(slot, "failed")
	unit.state = unitStatus{state: "crashed"}
	failure := waitFor(t, h, s, "crashed")
	if failure.Operation.ID == refused.Operation.ID || failure.Operation.State != "failed" ||
		operationStep(t, failure.Operation, "mods").State != "failed" || failure.Operation.EndedAt != clock.Times["failed"] {
		t.Fatalf("lost failure after systemd cleared InvocationID: %+v", failure.Operation)
	}
	if lines := operationStep(t, failure.Operation, "mods").Log; len(lines) != 2 ||
		lines[0].Text != "Sandboxing Atlas v1.2" || lines[1].At != clock.Times["failed"] {
		t.Fatalf("lost last progress line or failure time: %+v", lines)
	}
}

func TestOperationRunnerTimeValidation(t *testing.T) {
	h, s := fixture(t)
	slot := h.servers[s.ID]
	for _, data := range []string{"{", strings.Repeat("x", 1025),
		`{"Invocation":"other","Times":{"world":1}}`,
		`{"Invocation":"1","Times":{"arbitrary text":1}}`,
		`{"Invocation":"1","Times":{"world":-5}}`,
		`{"Invocation":"1","Times":{"world":9223372036854775807}}`} {
		if err := slot.store(runnerTimeFile, data); err != nil {
			t.Fatal(err)
		}
		if events := slot.runnerTimes("1"); events != nil {
			t.Fatalf("accepted malformed event: %q", data)
		}
	}
	slot.mu.Lock()
	hint := slot.transitionHint()
	slot.mu.Unlock()
	if hint != "busy" {
		t.Fatal("busy slot should preserve its previous hint")
	}
	slot.state = "starting"
	slot.operation = newOperation("start", time.Now().Add(-6*time.Minute).UnixMilli())
	if slot.transitionHint() != "" {
		t.Fatal("failed startup left a stale hint")
	}
}
