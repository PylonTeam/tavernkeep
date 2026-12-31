package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/gin-gonic/gin"
)

const (
	matchDiagnosticsMetric   = "diagnostics"
	maxMatchDiagnosticsBytes = 256 * 1024
	maxDiagnosticsPlayers    = 512
	maxHardwareNameBytes     = 160
	maxDiagnosticRttMs       = 3000
	maxJSONSafeInteger       = 1<<53 - 1
)

type matchDiagnosticsSummary struct {
	Timeline *matchDiagnosticsTimeline         `json:"timeline,omitempty"`
	Server   *matchServerDiagnostics           `json:"server,omitempty"`
	Players  map[uint64]matchPlayerDiagnostics `json:"players,omitempty"`
	Hardware map[uint64]matchPlayerHardware    `json:"hardware,omitempty"`
}

type matchServerDiagnostics struct {
	SampleCount             int32    `json:"sampleCount"`
	PeakUpdateMs            *float64 `json:"peakUpdateMs"`
	AverageUpdatesPerSecond *float64 `json:"averageUpdatesPerSecond"`
	PeakCPUPercent          *float64 `json:"peakCpuPercent,omitempty"`
	PeakWorkingSetBytes     *int64   `json:"peakWorkingSetBytes,omitempty"`
}

type matchPlayerDiagnostics struct {
	SampleCount int32    `json:"sampleCount"`
	MedianRttMs *float64 `json:"medianRttMs"`
	P95RttMs    *int32   `json:"p95RttMs"`
	PeakRttMs   *int32   `json:"peakRttMs"`
}

type matchPlayerHardware struct {
	CPU    string `json:"cpu,omitempty"`
	GPU    string `json:"gpu,omitempty"`
	RamMiB int32  `json:"ramMiB,omitempty"`
}

func canonicalMatchDiagnostics(data []byte, inRoster func(uint64) bool) []byte {
	if len(data) == 0 || len(data) > maxMatchDiagnosticsBytes {
		return nil
	}

	var input struct {
		Timeline json.RawMessage            `json:"timeline"`
		Server   json.RawMessage            `json:"server"`
		Players  map[string]json.RawMessage `json:"players"`
		Hardware map[string]json.RawMessage `json:"hardware"`
	}
	if err := json.Unmarshal(data, &input); err != nil {
		return nil
	}

	summary := matchDiagnosticsSummary{
		Players:  diagnosticsByPlayer(input.Players, inRoster, validMatchPlayerDiagnostics),
		Hardware: diagnosticsByPlayer(input.Hardware, inRoster, cleanMatchPlayerHardware),
	}
	if input.Server != nil {
		var server matchServerDiagnostics
		if err := json.Unmarshal(input.Server, &server); err == nil && cleanMatchServerDiagnostics(&server) {
			summary.Server = &server
		}
	}
	if input.Timeline != nil {
		summary.Timeline = readMatchDiagnosticsTimeline(input.Timeline, inRoster)
	}
	canonical := marshalMatchDiagnostics(summary)
	if canonical == nil && summary.Timeline != nil {
		summary.Timeline = nil
		return marshalMatchDiagnostics(summary)
	}
	return canonical
}

func marshalMatchDiagnostics(summary matchDiagnosticsSummary) []byte {
	if summary.Server == nil && len(summary.Players) == 0 && len(summary.Hardware) == 0 && summary.Timeline == nil {
		return nil
	}
	canonical, err := json.Marshal(summary)
	if err != nil || len(canonical) > maxMatchDiagnosticsBytes {
		return nil
	}
	return canonical
}

func diagnosticsByPlayer[T any](input map[string]json.RawMessage, inRoster func(uint64) bool, valid func(*T) bool) map[uint64]T {
	if len(input) == 0 || len(input) > maxDiagnosticsPlayers {
		return nil
	}
	result := make(map[uint64]T)
	for key, raw := range input {
		id, err := strconv.ParseUint(key, 10, 64)
		if err != nil || id == 0 || strconv.FormatUint(id, 10) != key || !inRoster(id) {
			continue
		}

		var item T
		if err := json.Unmarshal(raw, &item); err == nil && valid(&item) {
			result[id] = item
		}
	}
	return result
}

func cleanMatchServerDiagnostics(server *matchServerDiagnostics) bool {
	if server.SampleCount <= 0 ||
		!validDiagnosticNumber(server.PeakUpdateMs) ||
		!validDiagnosticNumber(server.AverageUpdatesPerSecond) {
		return false
	}
	if !validDiagnosticNumber(server.PeakCPUPercent) || *server.PeakCPUPercent > 100 {
		server.PeakCPUPercent = nil
	}
	if value := server.PeakWorkingSetBytes; value != nil && (*value < 0 || *value > maxJSONSafeInteger) {
		server.PeakWorkingSetBytes = nil
	}
	return true
}

func validMatchPlayerDiagnostics(player *matchPlayerDiagnostics) bool {
	return player.SampleCount > 0 && validDiagnosticNumber(player.MedianRttMs) &&
		player.P95RttMs != nil && player.PeakRttMs != nil &&
		*player.P95RttMs >= 0 && *player.P95RttMs <= *player.PeakRttMs &&
		*player.PeakRttMs <= maxDiagnosticRttMs && *player.MedianRttMs <= float64(*player.P95RttMs)
}

func validDiagnosticNumber(value *float64) bool {
	return value != nil && !math.IsNaN(*value) && !math.IsInf(*value, 0) && *value >= 0
}

func cleanMatchPlayerHardware(player *matchPlayerHardware) bool {
	player.CPU = cleanHardwareName(player.CPU)
	player.GPU = cleanHardwareName(player.GPU)
	if player.RamMiB < 0 || player.RamMiB > 16*1024*1024 {
		player.RamMiB = 0
	}
	return player.CPU != "" || player.GPU != "" || player.RamMiB > 0
}

func cleanHardwareName(name string) string {
	name = strings.TrimSpace(name)
	if len(name) > maxHardwareNameBytes || strings.ContainsFunc(name, unicode.IsControl) {
		return ""
	}
	return name
}

type matchDiagnosticsQueries interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readMatchDiagnosticsMetric(ctx context.Context, conn matchDiagnosticsQueries, matchID int64) (sql.NullString, error) {
	var value sql.NullString
	// Treat an oversized existing metric as invalid, without bringing it into memory.
	err := conn.QueryRowContext(ctx, `SELECT CASE
		WHEN length(CAST(metric.value AS BLOB)) <= ? THEN metric.value
		WHEN metric.value IS NOT NULL THEN '' END
		FROM match AS m
		LEFT JOIN match_metric AS metric ON metric.match_id = m.id AND metric."key" = ?
		WHERE m.id = ?`, maxMatchDiagnosticsBytes, matchDiagnosticsMetric, matchID).Scan(&value)
	return value, err
}

func readMatchDiagnosticsRoster(ctx context.Context, conn matchDiagnosticsQueries, matchID int64) (func(uint64) bool, error) {
	rows, err := conn.QueryContext(ctx, "SELECT id FROM match_player WHERE match_id = ?", matchID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	roster := make(map[uint64]struct{})
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		roster[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return func(id uint64) bool {
		_, exists := roster[id]
		return exists
	}, nil
}

func parseMatchDiagnosticsID(value string) (int64, bool) {
	id, err := strconv.ParseInt(value, 10, 64)
	return id, err == nil && id > 0 && strings.Trim(value, "0123456789") == ""
}

func serveMatchDiagnosticsQuery(c *gin.Context) bool {
	// URL.Query drops malformed values and GetQuery treats an empty value as absent.
	rawQuery := c.Request.URL.RawQuery
	for parameter := range strings.SplitSeq(rawQuery, "&") {
		name, _, _ := strings.Cut(parameter, "=")
		name, _ = url.QueryUnescape(name)
		if name != "diagnosticsFor" {
			continue
		}

		params, err := url.ParseQuery(rawQuery)
		ids := params["diagnosticsFor"]
		if err != nil || len(ids) != 1 || params.Has("id") || params.Has("gameMode") {
			abortStatusError(c, http.StatusBadRequest, ErrMalformedQuery)
			return true
		}

		id, valid := parseMatchDiagnosticsID(ids[0])
		if !valid {
			abortStatusError(c, http.StatusBadRequest, ErrMalformedQuery)
			return true
		}
		getMatchDiagnostics(c, id)
		return true
	}
	return false
}

func adminMatchDiagnosticsHandler(c *gin.Context) {
	if id, ok := matchLogID(c); ok {
		getMatchDiagnostics(c, id)
	}
}

func getMatchDiagnostics(c *gin.Context, matchID int64) {
	// Recheck immediately after an import, even if a visitor previously received a 404.
	c.Header("Cache-Control", "no-store")
	ctx := c.Request.Context()
	value, err := readMatchDiagnosticsMetric(ctx, db, matchID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !value.Valid) {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if err == nil {
		var inRoster func(uint64) bool
		inRoster, err = readMatchDiagnosticsRoster(ctx, db, matchID)
		if err == nil {
			diagnostics := canonicalMatchDiagnostics([]byte(value.String), inRoster)
			if diagnostics == nil {
				c.AbortWithStatus(http.StatusNotFound)
				return
			}
			c.Data(http.StatusOK, "application/json", diagnostics)
			return
		}
	}
	c.Error(fmt.Errorf("%w: read match diagnostics: %w", ErrDatabase, err))
	abortStatusError(c, http.StatusInternalServerError, ErrDatabase)
}
