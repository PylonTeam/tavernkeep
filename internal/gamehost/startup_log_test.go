package gamehost

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"resin/tavernkeep/internal/worldgen"
)

func TestStartupLogAcrossPollsAndRestart(t *testing.T) {
	h, server := fixture(t)
	slot := h.servers[server.ID]
	started := require(t, h, server.request("start", waitFor(t, h, server, "stopped")))
	check := func(status Status, stage string, want ...string) {
		t.Helper()
		step := operationStep(t, status.Operation, stage)
		text := []string{}
		at := step.StartedAt
		for _, line := range step.Log {
			if line.At < at || line.At > status.Operation.ServerNow || step.EndedAt > 0 && line.At > step.EndedAt {
				t.Fatalf("out-of-bounds observation for %+v", step)
			}
			at = line.At
			text = append(text, line.Text)
		}
		if !slices.Equal(text, want) {
			t.Fatalf("%s log %q, want %q", stage, text, want)
		}
	}
	check(started, "service", "systemctl start")
	clock := runnerClock{Invocation: "1", Times: make(map[string]int64)}
	output := startupOutput{report: func(step startupStep) {
		clock.record(slot, step.stage, step.logText())
	}}
	output.set("preparing", "")
	clock.record(slot, "preparing", filesReady)
	output.set("launching", "")
	output.Write([]byte("Finding Mods...\nSandboxing: Atlas v1.2\nConstructing Mods...\nAdding Content: Pylon v1.3\n"))
	first := waitFor(t, h, server, "running")
	check(first, "content", "Adding Pylon v1.3")
	// Most tasks can finish before the next browser poll.
	output.Write([]byte("Configuring Content: Pylon v1.3\nConfiguring Content: Pylon v1.3\nFinalizing Content: Pylon v1.3\n" +
		"Adding Recipes...\nLoading world data: 2%\nLoading world data: 82%\nSettling liquids 98%\n" +
		"Running engine preload...\nListening on port 7777\nServer started\nAdding Content: Chat v1.1\n"))
	done := waitFor(t, h, server, "running")
	if done.Operation.State != "complete" || done.Operation.EndedAt != clock.Times["ready"] {
		t.Fatal(done.Operation)
	}
	check(done, "preparing", "Check assigned mod pack", "Server files prepared")
	check(done, "mods", "Finding mods", "Sandboxing Atlas v1.2", "Constructing mods")
	check(done, "content", "Adding Pylon v1.3", "Configuring Pylon v1.3", "Finalizing Pylon v1.3")
	check(done, "recipes", "Adding recipes")
	check(done, "world", "Loading world data 2%", "Loading world data 82%")
	check(done, "liquids", "Settling liquids 98%")
	check(done, "engine", "Running engine preload")
	check(done, "listening", "Listening on server port", "Server started")
	check(first, "content", "Adding Pylon v1.3")
	if err := slot.store(runnerTimeFile, "{}"); err != nil {
		t.Fatal(err)
	}
	reload := waitFor(t, h, server, "running")
	if !reflect.DeepEqual(done.Operation.Steps, reload.Operation.Steps) {
		t.Fatal("terminal logs were not retained")
	}
	operationStep(t, reload.Operation, "content").Log[0].Text = "edited by caller"
	check(waitFor(t, h, server, "running"), "content", "Adding Pylon v1.3", "Configuring Pylon v1.3", "Finalizing Pylon v1.3")
	require(t, h, server.request("restart", done))
	restart := waitFor(t, h, server, "running")
	check(restart, "stop")
	check(restart, "service", "systemctl start")
	check(restart, "content")
	clock2 := runnerClock{Invocation: "3", Times: make(map[string]int64)}
	clock2.record(slot, "mods", "Finding mods")
	clock2.mark(slot, "ready")
	restarted := waitFor(t, h, server, "running")
	check(restarted, "mods", "Finding mods", "Server started")
	check(restarted, "listening")
}

func TestStartupLogSystemdRetry(t *testing.T) {
	h, server := fixture(t)
	slot := h.servers[server.ID]
	unit := stub(h)
	require(t, h, server.request("start", waitFor(t, h, server, "stopped")))
	first := runnerClock{Invocation: "1", Times: make(map[string]int64)}
	first.record(slot, "content", "Configuring Atlas v1.2")
	first.record(slot, "world", "Loading world data 82%")
	before := waitFor(t, h, server, "running")
	if len(operationStep(t, before.Operation, "world").Log) != 1 {
		t.Fatal("missing initial launch")
	}
	unit.state = unitStatus{state: "starting"}
	waitFor(t, h, server, "starting")
	unit.state = unitStatus{state: "running", invocation: "2"}
	retry := waitFor(t, h, server, "running")
	if retry.Operation.ID != before.Operation.ID || operationStep(t, retry.Operation, "service").State != "running" ||
		len(operationStep(t, retry.Operation, "world").Log) != 0 {
		t.Fatal("retry retained the first runner's progress", retry.Operation)
	}
	second := runnerClock{Invocation: "2", Times: make(map[string]int64)}
	second.record(slot, "mods", "Sandboxing Pylon v1.2")
	second.mark(slot, "ready")
	done := waitFor(t, h, server, "running")
	mods := operationStep(t, done.Operation, "mods")
	if done.Operation.State != "complete" || mods.StartedAt != second.Times["mods"] || mods.EndedAt != second.Times["ready"] ||
		len(mods.Log) != 2 || mods.Log[0].Text != "Sandboxing Pylon v1.2" || operationStep(t, done.Operation, "world").State != "skipped" ||
		len(operationStep(t, done.Operation, "content").Log) != 0 {
		t.Fatal("combined automatic retry with failed launch", done.Operation)
	}
}

func TestStartupLogValidationAndLimits(t *testing.T) {
	h, server := fixture(t)
	slot := h.servers[server.ID]
	clock := runnerClock{Invocation: "1", Times: make(map[string]int64)}
	for n := 0; n <= 100; n++ {
		clock.record(slot, "world", fmt.Sprintf("Loading world data %d%%", n))
	}
	clock.mark(slot, "ready")
	times, logs := slot.runnerSnapshot("1")
	if lines := logs["world"]; times["ready"] == 0 || len(lines) != runnerLineLimit ||
		lines[0].Text != "Loading world data 0%" || lines[len(lines)-1].Text != "Loading world data 100%" {
		t.Fatalf("missing first, latest or terminal event: %+v", times)
	}
	if _, stale := slot.runnerSnapshot("2"); stale != nil {
		t.Fatal("accepted log of a different invocation")
	}
	for _, line := range []StepLog{
		{10, "Adding /private/path v1.0"}, {10, "Adding Example -password bad v1.0"},
		{10, "Adding 76561198000000001 v1.0"}, {10, "Adding 127.0.0.1 v1.0"},
		{10, "Server started"}, {9, "Adding Atlas v1.2"}, {15, "Configuring Atlas v1.2"},
	} {
		data, err := json.Marshal(&runnerClock{Invocation: "1", Times: map[string]int64{"content": 10, "world": 12},
			Log: map[string][]StepLog{"content": {line}}})
		if err != nil || slot.store(runnerTimeFile, string(data)) != nil {
			t.Fatal("write fake runner data")
		}
		if times, logs := slot.runnerSnapshot("1"); times != nil || logs != nil {
			t.Fatalf("accepted forged observation %+v", line)
		}
	}
	if err := slot.store(runnerTimeFile, strings.Repeat(" ", runnerFileLimit)+`{"Invocation":"1","Times":{"world":10}}`); err != nil {
		t.Fatal(err)
	}
	if slot.runnerTimes("1") != nil {
		t.Fatal("accepted an oversized snapshot")
	}
}

func TestStartupLaunchDescription(t *testing.T) {
	for _, cmd := range []worldgen.Host{
		{Executable: "/private/dotnet", Args: []string{"tModLoader.dll", "-password", "private"}},
		{Executable: "/usr/bin/env", Args: []string{"SECRET=private", "/private/dotnet", "tModLoader.dll", "-password", "private"}},
	} {
		if got := launchDescription(cmd); got != dotnetLaunch {
			t.Fatalf("unexpected launcher label: %q", got)
		}
	}
	if got := launchDescription(worldgen.Host{Executable: "/bin/other", Args: []string{"dotnet", "tModLoader.dll"}}); got != "Launch dedicated server" {
		t.Fatalf("ascribed an unobserved command: %q", got)
	}
}
