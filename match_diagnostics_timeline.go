package main

import "encoding/json"

const (
	maxDiagnosticTimelinePoints = 721
	maxDiagnosticTimelineValues = 18000
	minDiagnosticTimelineStepMs = 1000
)

type diagnosticTimelineSeries []*float64

type matchDiagnosticsTimeline struct {
	DurationMs int64                               `json:"durationMs"`
	StepMs     int64                               `json:"stepMs"`
	Server     *matchDiagnosticsTimelineServer     `json:"server,omitempty"`
	Players    map[uint64]diagnosticTimelineSeries `json:"players,omitempty"`
}

type matchDiagnosticsTimelineServer struct {
	UpdateMs         diagnosticTimelineSeries `json:"updateMs,omitempty"`
	UpdatesPerSecond diagnosticTimelineSeries `json:"updatesPerSecond,omitempty"`
	CPUPercent       diagnosticTimelineSeries `json:"cpuPercent,omitempty"`
	MemoryMiB        diagnosticTimelineSeries `json:"memoryMiB,omitempty"`
}

func readMatchDiagnosticsTimeline(raw json.RawMessage, inRoster func(uint64) bool) *matchDiagnosticsTimeline {
	if len(raw) == 0 {
		return nil
	}
	var input struct {
		DurationMs int64           `json:"durationMs"`
		StepMs     int64           `json:"stepMs"`
		Server     json.RawMessage `json:"server"`
		Players    json.RawMessage `json:"players"`
	}
	if err := json.Unmarshal(raw, &input); err != nil ||
		input.DurationMs <= 0 || input.DurationMs > maxJSONSafeInteger ||
		input.StepMs < minDiagnosticTimelineStepMs || input.StepMs > maxJSONSafeInteger {
		return nil
	}
	pointCount := input.DurationMs/input.StepMs + 1
	if pointCount > maxDiagnosticTimelinePoints {
		return nil
	}

	count := int(pointCount)
	timeline := matchDiagnosticsTimeline{DurationMs: input.DurationMs, StepMs: input.StepMs}
	if len(input.Players) != 0 {
		var players map[string]json.RawMessage
		if err := json.Unmarshal(input.Players, &players); err == nil {
			timeline.Players = diagnosticsByPlayer(players, inRoster, func(series *diagnosticTimelineSeries) bool {
				return cleanDiagnosticTimelineSeries(*series, count, maxDiagnosticRttMs)
			})
		}
	}
	values := len(timeline.Players) * count
	if len(input.Server) != 0 {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(input.Server, &fields); err == nil {
			server := matchDiagnosticsTimelineServer{
				UpdateMs:         readDiagnosticTimelineSeries(fields["updateMs"], count, 900000),
				UpdatesPerSecond: readDiagnosticTimelineSeries(fields["updatesPerSecond"], count, 1000),
				CPUPercent:       readDiagnosticTimelineSeries(fields["cpuPercent"], count, 100),
				MemoryMiB:        readDiagnosticTimelineSeries(fields["memoryMiB"], count, 16*1024*1024),
			}
			serverValues := len(server.UpdateMs) + len(server.UpdatesPerSecond) + len(server.CPUPercent) + len(server.MemoryMiB)
			if serverValues > 0 {
				timeline.Server = &server
				values += serverValues
			}
		}
	}
	if values == 0 || values > maxDiagnosticTimelineValues {
		return nil
	}
	return &timeline
}

func readDiagnosticTimelineSeries(raw json.RawMessage, count int, maximum float64) diagnosticTimelineSeries {
	if len(raw) == 0 {
		return nil
	}
	var series diagnosticTimelineSeries
	if err := json.Unmarshal(raw, &series); err != nil || !cleanDiagnosticTimelineSeries(series, count, maximum) {
		return nil
	}
	return series
}

func cleanDiagnosticTimelineSeries(series diagnosticTimelineSeries, count int, maximum float64) bool {
	if len(series) != count {
		return false
	}
	hasReading := false
	for index, value := range series {
		if !validDiagnosticNumber(value) || *value > maximum {
			series[index] = nil
		} else {
			hasReading = true
		}
	}
	return hasReading
}
