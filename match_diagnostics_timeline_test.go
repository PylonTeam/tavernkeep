package main

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

const diagnosticsFixtureTimeline = `{
	"durationMs":4200,"stepMs":2000,
	"server":{
		"updateMs":[1.25,null,0],"updatesPerSecond":[59.8,1001,58],
		"cpuPercent":[null,null,null],"memoryMiB":[4096,4097,16777217],
		"host":"private-address"
	},
	"players":{
		"76561198000000011":[0,null,95],
		"76561198000000022":[1,2,3]
	},
	"archive":"private-path"
}`

func assertDiagnosticsFixtureTimeline(t *testing.T, data []byte) {
	t.Helper()
	var response struct {
		Timeline json.RawMessage `json:"timeline"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		t.Fatal(err)
	}
	const want = `{"durationMs":4200,"stepMs":2000,"server":{"updateMs":[1.25,null,0],"updatesPerSecond":[59.8,null,58],"memoryMiB":[4096,4097,null]},"players":{"76561198000000011":[0,null,95]}}`
	if string(response.Timeline) != want {
		t.Fatalf("timeline = %s, want %s", response.Timeline, want)
	}
}

func TestMatchDiagnosticsOptionalTimeline(t *testing.T) {
	inRoster := func(id uint64) bool { return id == 76561198000000011 }
	legacy := canonicalMatchDiagnostics([]byte(diagnosticsFixtureSummary), inRoster)
	if len(legacy) == 0 || bytes.Contains(legacy, []byte(`"timeline"`)) {
		t.Fatalf("legacy diagnostics changed: %s", legacy)
	}

	onlyTimeline := canonicalMatchDiagnostics([]byte(`{"timeline":`+diagnosticsFixtureTimeline+`}`), inRoster)
	assertDiagnosticsFixtureTimeline(t, onlyTimeline)
	if !bytes.Equal(onlyTimeline, canonicalMatchDiagnostics(onlyTimeline, inRoster)) {
		t.Fatal("canonical diagnostics changed on a second pass")
	}

	cases := map[string]string{
		"wrong type":          `["broken"]`,
		"zero duration":       `{"durationMs":0,"stepMs":1000,"server":{"updateMs":[1]}}`,
		"unsafe time":         `{"durationMs":10,"stepMs":9007199254740992,"server":{"updateMs":[1]}}`,
		"small step":          `{"durationMs":2000,"stepMs":999,"server":{"updateMs":[1,null,1]}}`,
		"fractional step":     `{"durationMs":2000,"stepMs":1000.5,"server":{"updateMs":[1,null]}}`,
		"too many points":     `{"durationMs":721000,"stepMs":1000,"server":{"updateMs":[1]}}`,
		"array length":        `{"durationMs":2000,"stepMs":1000,"server":{"updateMs":[1,2]}}`,
		"array element type":  `{"durationMs":2000,"stepMs":1000,"server":{"updateMs":[1,"two",3]}}`,
		"no valid values":     `{"durationMs":2000,"stepMs":1000,"server":{"updateMs":[900001,null,-1]},"players":{"76561198000000011":[null,null,3001]}}`,
		"no rostered players": `{"durationMs":2000,"stepMs":1000,"players":{"76561198000000022":[3,2,1],"076561198000000011":[1,2,3]}}`,
	}
	for name, timeline := range cases {
		t.Run(name, func(t *testing.T) {
			payload := strings.TrimSuffix(diagnosticsFixtureSummary, "}") + `,"timeline":` + timeline + "}"
			if actual := canonicalMatchDiagnostics([]byte(payload), inRoster); !bytes.Equal(actual, legacy) {
				t.Fatalf("invalid optional timeline altered the legacy summary: %s", actual)
			}
		})
	}
}

func TestMatchDiagnosticsTimelineBudget(t *testing.T) {
	const (
		pointCount  = 45
		playerCount = maxDiagnosticTimelineValues / pointCount
	)
	allRostered := func(uint64) bool { return true }
	series := make([]json.Number, pointCount)
	for i := range series {
		series[i] = "1e-6"
	}
	players := make(map[string][]json.Number, playerCount)
	hardware := make(map[string]matchPlayerHardware, playerCount)
	for i := range playerCount {
		id := strconv.FormatUint(76561198000000000+uint64(i), 10)
		players[id] = series
		hardware[id] = matchPlayerHardware{CPU: strings.Repeat("c", 146), GPU: strings.Repeat("g", 146), RamMiB: 8192}
	}
	timeline := map[string]any{
		"durationMs": (pointCount - 1) * minDiagnosticTimelineStepMs,
		"stepMs":     minDiagnosticTimelineStepMs,
		"players":    players,
	}
	rawTimeline, err := json.Marshal(timeline)
	if err != nil {
		t.Fatal(err)
	}
	if valid := readMatchDiagnosticsTimeline(rawTimeline, allRostered); valid == nil || len(valid.Players) != playerCount {
		t.Fatal("a timeline at the value limit was rejected")
	}

	// Numeric canonicalization expands the values beyond the byte cap with hardware.
	rawSummary, err := json.Marshal(map[string]any{"timeline": timeline, "hardware": hardware})
	if err != nil {
		t.Fatal(err)
	}
	if len(rawSummary) > maxMatchDiagnosticsBytes {
		t.Fatal("expected the incoming fixture to fit within the byte cap")
	}
	canonical := canonicalMatchDiagnostics(rawSummary, allRostered)
	var summary matchDiagnosticsSummary
	if err := json.Unmarshal(canonical, &summary); err != nil || summary.Timeline != nil || len(summary.Hardware) != playerCount {
		t.Fatalf("expected all hardware and no oversized timeline, got %d hardware rows and timeline=%v (%v)", len(summary.Hardware), summary.Timeline != nil, err)
	}

	players["76561198000000999"] = series
	rawTimeline, err = json.Marshal(timeline)
	if err != nil {
		t.Fatal(err)
	}
	if readMatchDiagnosticsTimeline(rawTimeline, allRostered) != nil {
		t.Fatal("a timeline over the value limit was accepted")
	}
}
