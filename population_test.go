package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func testPopulationHistory(t *testing.T, path string) *populationHistory {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	p, err := newPopulationHistory(db)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPopulationHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.db")
	p := testPopulationHistory(t, path)
	now := time.Now().Truncate(time.Minute)
	n, zero := 7, 0
	row := serverRow{communityServer: communityServers[0], State: "online", Players: &n}
	p.record(t.Context(), []serverRow{row}, now.Add(-7*24*time.Hour))
	p.record(t.Context(), []serverRow{row}, now.Add(-25*time.Hour))
	row.Stale = true
	p.record(t.Context(), []serverRow{row}, now.Add(-2*time.Minute))
	row.Stale, row.State = false, "offline"
	p.record(t.Context(), []serverRow{row}, now.Add(-time.Minute))
	row.State, row.Players = "online", &zero
	p.record(t.Context(), []serverRow{row}, now)
	row.Players = &n
	p.record(t.Context(), []serverRow{row}, now.Add(time.Second))
	if err := p.db.Close(); err != nil {
		t.Fatal(err)
	}
	p = testPopulationHistory(t, path)
	p.record(t.Context(), []serverRow{row}, now.Add(30*time.Second))
	var count int
	if err := p.db.QueryRow("SELECT count(*) FROM population_history").Scan(&count); err != nil || count != 4 {
		t.Fatalf("stored %d rows, want 4 after expiry and restart: %v", count, err)
	}

	r := gin.New()
	r.GET("/population/:v", corsPublic, requireVersionHandler, p.handle)
	get := func(path string, status int) string {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/population/"+path, nil))
		if w.Code != status {
			t.Fatalf("%s: got %d, want %d", path, w.Code, status)
		}
		return w.Body.String()
	}
	recent := fmt.Sprintf(`{"at":%d,"players":null},{"at":%d,"players":null},{"at":%d,"players":0}`,
		now.Unix()-120, now.Unix()-60, now.Unix())
	for _, tc := range []struct {
		id, query string
		hours     int
		want      string
	}{
		{row.ID, "", 24, "[" + recent + "]"},
		{row.ID, "&hours=24", 24, "[" + recent + "]"},
		{row.ID, "&hours=168", 168, fmt.Sprintf(`[{"at":%d,"players":7},%s]`, now.Add(-25*time.Hour).Unix(), recent)},
		{"duels-1", "", 24, "[]"},
	} {
		body := get("v1?id="+tc.id+tc.query, 200)
		var got struct {
			ID      string
			Hours   int
			Samples json.RawMessage
		}
		if err := json.Unmarshal([]byte(body), &got); err != nil || got.ID != tc.id || got.Hours != tc.hours || string(got.Samples) != tc.want {
			t.Errorf("%s returned %s", tc.query, body)
		}
	}
	get("v1?id=unlisted", 404)
	for _, path := range []string{"v2?id=duels-1", "v1", "v1?id=", "v1?id=duels-1&id=duels-1",
		"v1?id=duels-1&hours=1", "v1?id=duels-1&hours=", "v1?id=duels-1&hours=24&hours=24",
		"v1?id=duels-1&port=7777", "v1?id=duels-1&bad=%xx"} {
		get(path, 400)
	}
}

func TestPopulationMonitorSharesProbes(t *testing.T) {
	b := newServerBrowser("", nil)
	b.population = testPopulationHistory(t, ":memory:")
	var probes atomic.Int32
	b.probe = func(context.Context, string, string) serverProbeResult {
		probes.Add(1)
		return serverProbeResult{State: "full"} // Count unavailable.
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	done := make(chan struct{})
	go func() { b.monitor(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	for {
		var total, known int
		err := b.population.db.QueryRowContext(ctx, "SELECT count(*), count(players) FROM population_history").Scan(&total, &known)
		if err != nil {
			t.Fatal(err)
		}
		if total > 0 {
			if total != len(communityServers) || known != 0 || int(probes.Load()) != total {
				t.Fatalf("samples %d, known %d, probes %d", total, known, probes.Load())
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
}
