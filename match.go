package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

type Player struct {
	Name      string `json:"name" binding:"required"`
	AvatarURL string `json:"avatarUrl,omitempty"`
	Team      uint32 `json:"team" binding:"required"`

	Reward uint32 `json:"reward,omitempty" binding:"required"`

	Kills  int32 `json:"kills" binding:"required"`
	Deaths int32 `json:"deaths" binding:"required"`
	Winner bool  `json:"winner,omitempty"`

	Stats     map[string]uint32           `json:"stats,omitempty" binding:"required"`
	ItemStats map[string]map[int32]uint32 `json:"itemStats,omitempty" binding:"required"`

	// Arenas & PvP Adventure
	BossDamage *uint32 `json:"bossDamage,omitempty"`

	// Capture the Gem
	GemCaptures []uint32 `json:"gemCaptures,omitempty"`
}

type Team struct {
	// PvP Adventure
	Points *int32  `json:"points,omitempty"`
	Bosses []int16 `json:"bosses,omitempty"`

	// Capture the Gem
	GemCaptures []uint32 `json:"gemCaptures,omitempty"`

	// Arenas & PvP Adventure
	BossDamage *uint32 `json:"bossDamage,omitempty"`
}

type Match struct {
	Start    time.Time `json:"start" binding:"required"`
	End      time.Time `json:"end" binding:"required"`
	GameMode string    `json:"gameMode" binding:"required"`

	Players map[uint64]Player `json:"players" binding:"required"`
	Metrics map[string]string `json:"metrics,omitempty" binding:"required"`

	Teams []*Team `json:"teams" binding:"required"`

	// Arenas
	Boss *int16 `json:"boss,omitempty"`

	diagnostics    []byte
	mapReplayToken string
}

func (m *Match) UnmarshalJSON(b []byte) error {
	type matchFields Match
	body := struct {
		*matchFields
		Diagnostics    json.RawMessage `json:"diagnostics"`
		MapReplayToken string          `json:"mapReplayToken"`
	}{matchFields: (*matchFields)(m)}
	if err := json.Unmarshal(b, &body); err != nil {
		return fmt.Errorf("%w: %w", ErrMalformedMatch, err)
	}

	if err := m.validate(); err != nil {
		return err
	}
	// Avatar URLs are response-only and always come from Steam.
	for id, p := range m.Players {
		if p.AvatarURL != "" {
			p.AvatarURL = ""
			m.Players[id] = p
		}
	}
	m.mapReplayToken = body.MapReplayToken
	m.diagnostics = canonicalMatchDiagnostics(body.Diagnostics, func(id uint64) bool {
		_, ok := m.Players[id]
		return ok
	})
	return nil
}

func (m *Match) validate() error {
	switch m.GameMode {
	case "pvpa", "arenas", "ctg", "duels":
	default:
		return fmt.Errorf("%w: %w: %s", ErrMalformedMatch, ErrUnsupportedGameMode, m.GameMode)
	}
	if m.Start.After(m.End) {
		return fmt.Errorf("%w: cannot start after end", ErrMalformedMatch)
	}
	if len(m.Players) == 0 {
		return fmt.Errorf("%w: no players", ErrMalformedMatch)
	}
	if len(m.Teams) == 0 {
		return fmt.Errorf("%w: no teams", ErrMalformedMatch)
	}
	if m.Teams[0] != nil {
		return fmt.Errorf("%w: team None must be null", ErrMalformedMatch)
	}
	if m.GameMode != "arenas" && m.Boss != nil {
		return fmt.Errorf("%w: cannot provide boss for this game mode", ErrMalformedMatch)
	}

	allowBossDamage := m.GameMode == "arenas" || m.GameMode == "pvpa"
	for id, p := range m.Players {
		if id == 0 || p.Kills < 0 || p.Deaths < 0 {
			return fmt.Errorf("%w: invalid player ID, kills or deaths", ErrMalformedMatch)
		}
		if uint64(p.Team) >= uint64(len(m.Teams)) || p.Team != 0 && m.Teams[p.Team] == nil {
			return fmt.Errorf("%w: unknown player team", ErrMalformedMatch)
		}
		if !allowBossDamage && p.BossDamage != nil {
			return fmt.Errorf("%w: cannot provide player boss damage for this game mode", ErrMalformedMatch)
		}
		if m.GameMode == "duels" {
			_, hasBossDamageStat := p.Stats["boss_damage_dealt"]
			_, hasBossDamageItemStat := p.ItemStats["boss_damage_dealt"]
			if hasBossDamageStat || hasBossDamageItemStat {
				return fmt.Errorf("%w: cannot provide boss damage stats for Duels", ErrMalformedMatch)
			}
		}
		if m.GameMode != "ctg" && p.GemCaptures != nil {
			return fmt.Errorf("%w: cannot provide player gem captures for this game mode", ErrMalformedMatch)
		}
	}

	for _, t := range m.Teams {
		if t == nil {
			continue
		}
		if t.Points != nil && *t.Points < 0 {
			return fmt.Errorf("%w: negative team points", ErrMalformedMatch)
		}
		seen := make(map[int16]bool)
		for _, boss := range t.Bosses {
			if seen[boss] {
				return fmt.Errorf("%w: duplicate team boss", ErrMalformedMatch)
			}
			seen[boss] = true
		}
		if m.GameMode != "pvpa" && t.Points != nil {
			return fmt.Errorf("%w: cannot provide points for this game mode", ErrMalformedMatch)
		}
		if !allowBossDamage && t.BossDamage != nil {
			return fmt.Errorf("%w: cannot provide team boss damage for this game mode", ErrMalformedMatch)
		}
		if m.GameMode == "duels" && t.Bosses != nil {
			return fmt.Errorf("%w: cannot provide team bosses for Duels", ErrMalformedMatch)
		}
		if m.GameMode != "ctg" && t.GemCaptures != nil {
			return fmt.Errorf("%w: cannot provide team gem captures for this game mode", ErrMalformedMatch)
		}
	}

	return nil
}

type CompletedMatch struct {
	ID               int64     `json:"id" binding:"required"`
	Recorded         time.Time `json:"recorded" binding:"required"`
	OfficialIdentity string    `json:"officialIdentity" binding:"required"`
	ReplayUrl        *string   `json:"replayUrl,omitempty"`
	HasLog           bool      `json:"hasLog,omitempty"`
	HasMapReplay     bool      `json:"hasMapReplay,omitempty"`

	Match
}

func scanMatch(rows *sql.Rows, m *CompletedMatch) error {
	var start, end, recorded int64

	if err := rows.Scan(&m.ID, &start, &end, &m.GameMode, &recorded, &m.ReplayUrl, &m.OfficialIdentity, &m.Boss, &m.HasLog, &m.HasMapReplay); err != nil {
		return fmt.Errorf("%w: %w", ErrDatabase, err)
	}

	m.Start = time.Unix(start, 0)
	m.End = time.Unix(end, 0)
	m.Recorded = time.Unix(recorded, 0)
	return nil
}

func getMatchHandler(c *gin.Context) {
	// Diagnostics moved to an admin route. Do not answer an outdated page
	// with the entire match history.
	if c.Request.URL.Query().Has("diagnosticsFor") {
		c.Header("Cache-Control", "no-store")
		c.AbortWithStatus(http.StatusGone)
		return
	}

	type requestQuery struct {
		ID       *uint64 `form:"id"`
		GameMode *string `form:"gameMode"`
	}
	var query requestQuery

	if err := c.ShouldBindQuery(&query); err != nil {
		abortStatusError(c, http.StatusBadRequest, fmt.Errorf("%w: %w", ErrMalformedQuery, err))
		return
	}

	matches, err := loadMatches(c.Request.Context(), query.GameMode, query.ID)
	if err != nil {
		abortDatabase(c, err)
		return
	}
	c.JSON(http.StatusOK, matches)
}

func loadMatches(ctx context.Context, mode *string, playerID *uint64) ([]CompletedMatch, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var playerFilter any
	if playerID != nil {
		playerFilter = fmt.Sprint(*playerID)
	}
	read := func(stmt *sql.Stmt, scan func(*sql.Rows) error) error {
		return scanRows(tx, stmt, scan, mode, playerFilter)
	}

	matches := []CompletedMatch{}
	byID := make(map[int64]int)
	var hasBosses, hasRounds bool
	err = read(queryMatchStmt, func(row *sql.Rows) error {
		var m CompletedMatch
		if err := scanMatch(row, &m); err != nil {
			return err
		}
		hasBosses = hasBosses || m.GameMode == "pvpa"
		hasRounds = hasRounds || m.GameMode == "ctg"
		m.Players = make(map[uint64]Player)
		byID[m.ID] = len(matches)
		matches = append(matches, m)
		return nil
	})
	if err != nil || len(matches) == 0 {
		return matches, err
	}

	err = read(queryMatchPlayerStmt, func(row *sql.Rows) error {
		var matchID int64
		var id uint64
		var p Player
		var assists *uint32
		if err := row.Scan(&matchID, &id, &p.Name, &p.Team, &p.Reward, &p.Kills, &p.Deaths, &p.Winner, &p.BossDamage, &assists); err != nil {
			return err
		}
		if assists != nil {
			p.Stats = map[string]uint32{"assists": *assists}
		}
		p.AvatarURL = steamAvatars.lookup(id)
		matches[byID[matchID]].Players[id] = p
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Team and round indexes can be sparse. Read the highest index first
	// for each owner so each slice only needs one allocation.
	err = read(queryMatchTeamStmt, func(row *sql.Rows) error {
		var matchID int64
		var number int
		team := new(Team)
		if err := row.Scan(&matchID, &number, &team.Points, &team.BossDamage); err != nil {
			return err
		}
		m := &matches[byID[matchID]]
		if m.Teams == nil {
			m.Teams = make([]*Team, number+1)
		}
		m.Teams[number] = team
		return nil
	})
	if err != nil {
		return nil, err
	}

	if hasBosses {
		err = read(queryMatchTeamBossStmt, func(row *sql.Rows) error {
			var matchID int64
			var number int
			var boss int16
			if err := row.Scan(&matchID, &number, &boss); err != nil {
				return err
			}
			m := &matches[byID[matchID]]
			if m.GameMode == "pvpa" && number < len(m.Teams) && m.Teams[number] != nil {
				team := m.Teams[number]
				team.Bosses = append(team.Bosses, boss)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	if !hasRounds {
		return matches, nil
	}

	err = read(queryMatchPlayerRoundStmt, func(row *sql.Rows) error {
		var matchID int64
		var id uint64
		var round int
		var captures uint32
		if err := row.Scan(&matchID, &id, &round, &captures); err != nil {
			return err
		}
		players := matches[byID[matchID]].Players
		p, ok := players[id]
		if !ok || round < 0 {
			return nil
		}
		if p.GemCaptures == nil {
			p.GemCaptures = make([]uint32, round+1)
		}
		p.GemCaptures[round] = captures
		players[id] = p
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = read(queryMatchTeamRoundStmt, func(row *sql.Rows) error {
		var matchID int64
		var number, round int
		var captures uint32
		if err := row.Scan(&matchID, &number, &round, &captures); err != nil {
			return err
		}
		teams := matches[byID[matchID]].Teams
		if number < 0 || number >= len(teams) || teams[number] == nil || round < 0 {
			return nil
		}
		team := teams[number]
		if team.GemCaptures == nil {
			team.GemCaptures = make([]uint32, round+1)
		}
		team.GemCaptures[round] = captures
		return nil
	})
	return matches, err
}
