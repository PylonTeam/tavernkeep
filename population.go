package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
)

type populationHistory struct {
	db         *sql.DB
	lastMinute int64 // Used only by the server monitor.
}

type populationSample struct {
	At      int64 `json:"at"`
	Players *int  `json:"players"`
}

func (p *populationHistory) register(r *gin.Engine, auth *webAuth) {
	r.GET("/population/:v", corsPublic, requireVersionHandler, p.handle)
	r.PUT("/population/v1/activity", officialAuthHandler, requireContentTypeJson, p.receiveActivity)
	r.GET("/admin/population/:v/activity", auth.requireAdmin, requireVersionHandler, p.activity)
}

func newPopulationHistory(db *sql.DB) (*populationHistory, error) {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS population_history (
		server_id TEXT NOT NULL,
		at INTEGER NOT NULL,
		players INTEGER,
		PRIMARY KEY (server_id, at)
	) WITHOUT ROWID;
	CREATE INDEX IF NOT EXISTS population_expiry ON population_history (at);
	CREATE TABLE IF NOT EXISTS player_activity (
		server_id TEXT NOT NULL,
		event_id TEXT NOT NULL,
		at_ms INTEGER NOT NULL,
		steam_id TEXT NOT NULL,
		name TEXT NOT NULL,
		action TEXT NOT NULL CHECK(action IN ('joined','left')),
		PRIMARY KEY (server_id, event_id)
	);
	CREATE INDEX IF NOT EXISTS activity_server_time ON player_activity (server_id, at_ms);
	CREATE INDEX IF NOT EXISTS activity_expiry ON player_activity (at_ms);`)
	if err != nil {
		return nil, err
	}
	return &populationHistory{db: db}, nil
}

// Take the first snapshot of each minute after it is visible to status readers.
// The primary key also preserves that sample across a mid-minute restart.
func (p *populationHistory) record(ctx context.Context, rows []serverRow, now time.Time) {
	minute := now.Truncate(time.Minute).Unix()
	if minute == p.lastMinute {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := p.save(ctx, rows, minute); err != nil {
		log.Printf("Failed to record server population: %v", err)
		return // Try again on the next monitor tick.
	}
	p.lastMinute = minute
}

func (p *populationHistory) save(ctx context.Context, rows []serverRow, minute int64) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, row := range rows {
		players := row.Players
		if row.State != "online" || row.Stale {
			players = nil
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO population_history (server_id, at, players)
			VALUES (?, ?, ?) ON CONFLICT (server_id, at) DO NOTHING`, row.ID, minute, players)
		if err != nil {
			return err
		}
	}
	cutoff := minute - 7*24*3600
	if _, err := tx.ExecContext(ctx, "DELETE FROM population_history WHERE at <= ?", cutoff); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM player_activity WHERE at_ms <= ?", cutoff*1000); err != nil {
		return err
	}
	return tx.Commit()
}

func populationRange(c *gin.Context) (string, int, bool) {
	if c.GetUint32("version") != 1 || c.Param("v") != "v1" {
		abortStatusError(c, http.StatusBadRequest, ErrVersion)
		return "", 0, false
	}
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	id := query.Get("id")
	hours := 24
	if query.Has("hours") {
		if len(query["hours"]) != 1 || (query.Get("hours") != "24" && query.Get("hours") != "168") {
			abortStatusError(c, http.StatusBadRequest, ErrMalformedQuery)
			return "", 0, false
		}
		if query.Get("hours") == "168" {
			hours = 168
		}
		query.Del("hours")
	}
	if err != nil || len(query) != 1 || len(query["id"]) != 1 || id == "" {
		abortStatusError(c, http.StatusBadRequest, ErrMalformedQuery)
		return "", 0, false
	}
	if !slices.ContainsFunc(communityServers[:], func(s communityServer) bool { return s.ID == id }) {
		abortStatusError(c, http.StatusNotFound, errors.New("unknown server"))
		return "", 0, false
	}
	return id, hours, true
}

func (p *populationHistory) handle(c *gin.Context) {
	id, hours, ok := populationRange(c)
	if !ok {
		return
	}
	samples, err := p.samples(c.Request.Context(), id, hours, time.Now())
	if err != nil {
		c.Error(err)
		abortStatusError(c, http.StatusInternalServerError, ErrDatabase)
		return
	}
	c.Header("Cache-Control", "public, max-age=15")
	c.JSON(http.StatusOK, gin.H{"id": id, "hours": hours, "samples": samples})
}

func (p *populationHistory) samples(ctx context.Context, id string, hours int, now time.Time) ([]populationSample, error) {
	end := now.Truncate(time.Minute).Unix()
	rows, err := p.db.QueryContext(ctx, `SELECT at, players FROM population_history
		WHERE server_id = ? AND at > ? AND at <= ? ORDER BY at`, id, end-int64(hours)*3600, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	samples := []populationSample{}
	for rows.Next() {
		var sample populationSample
		if err := rows.Scan(&sample.At, &sample.Players); err != nil {
			return nil, err
		}
		samples = append(samples, sample)
	}
	return samples, rows.Err()
}
