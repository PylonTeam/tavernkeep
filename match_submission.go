package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"mime/multipart"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

func recordMatchHandler(c *gin.Context) {
	value, _ := c.Get("official")
	official, ok := value.(OfficialIdentity)
	if !ok {
		abortStatusError(c, http.StatusUnauthorized, ErrNoOfficialAuth)
		return
	}

	var m Match
	replayHeader, ok := readMatchSubmission(c, &m)
	if !ok {
		return
	}
	saved, created, err := recordMatch(m, official)
	if errors.Is(err, errMatchConflict) {
		abortStatusError(c, http.StatusConflict, err)
		return
	}
	if err != nil {
		abortDatabase(c, err)
		return
	}
	if created {
		if pylonGUID.MatchString(m.mapReplayToken) {
			publishMapReplay(saved.ID, official, m.mapReplayToken, m.Start, m.End)
		}
		invalidateStatsSummary()
		for id := range saved.Players {
			steamAvatars.lookup(id)
		}
	}
	if replayHeader != nil && saved.ReplayUrl == nil {
		queueReplay(saved.ID, m.GameMode, replayHeader)
	}
	if created {
		c.JSON(http.StatusCreated, saved)
	} else {
		c.JSON(http.StatusOK, saved)
	}
}

// V1 uses Gin's JSON binding rules. V2 validates the multipart form and
// decodes its embedded JSON directly, without requiring metrics.
func readMatchSubmission(c *gin.Context, m *Match) (*multipart.FileHeader, bool) {
	var err error
	var replay *multipart.FileHeader
	switch c.GetUint32("version") {
	case 1:
		if c.ContentType() != "application/json" {
			c.AbortWithStatus(http.StatusUnsupportedMediaType)
			return nil, false
		}
		err = c.ShouldBind(m)
	case 2:
		if c.ContentType() != "multipart/form-data" {
			c.AbortWithStatus(http.StatusUnsupportedMediaType)
			return nil, false
		}
		type requestBody struct {
			Replay  *multipart.FileHeader `form:"replay" binding:"omitempty"`
			Payload string                `form:"payload" binding:"required"`
		}
		var body requestBody
		if err = c.ShouldBind(&body); err == nil {
			err = json.Unmarshal([]byte(body.Payload), m)
		}
		replay = body.Replay
	default:
		abortStatusError(c, http.StatusBadRequest, ErrVersion)
		return nil, false
	}
	if err == nil {
		err = m.validateSubmittedStats()
	}
	if err == nil && c.GetUint32("version") == 2 && replay == nil {
		err = errors.New("must include replay")
	}
	if err != nil {
		abortStatusError(c, http.StatusBadRequest, fmt.Errorf("%w: %w", ErrMalformedBody, err))
		return nil, false
	}
	return replay, true
}

// Only submissions use sparse, positive counters. History can explicitly
// return zero assists to distinguish tracked games from untracked ones.
func (m *Match) validateSubmittedStats() error {
	for _, p := range m.Players {
		for _, value := range p.Stats {
			if value == 0 {
				return fmt.Errorf("%w: stats must be positive", ErrMalformedMatch)
			}
		}
		for _, items := range p.ItemStats {
			for _, value := range items {
				if value == 0 {
					return fmt.Errorf("%w: item stats must be positive", ErrMalformedMatch)
				}
			}
		}
	}
	return nil
}

var errMatchConflict = errors.New("match token already used for a different result")

// Match reports can be retried after a lost response, with or without a
// replay or diagnostics. Hash only the normalized game result. JSON sorts
// map keys and omits the private recording and diagnostics fields.
func recordMatch(m Match, official OfficialIdentity) (CompletedMatch, bool, error) {
	if _, reserved := m.Metrics[matchDiagnosticsMetric]; reserved {
		m.Metrics = maps.Clone(m.Metrics)
		delete(m.Metrics, matchDiagnosticsMetric)
	}
	m.Start, m.End = m.Start.UTC(), m.End.UTC()
	data, err := json.Marshal(m)
	if err != nil {
		return CompletedMatch{}, false, err
	}
	hash := sha256.Sum256(data)
	token := m.Metrics["match_token"]
	if token == "" && pylonGUID.MatchString(m.mapReplayToken) {
		token = m.mapReplayToken
	}

	// BEGIN IMMEDIATE serializes the receipt check and the complete write,
	// including rewards. A rollback leaves the report safe to submit again.
	tx, err := db.Begin()
	if err != nil {
		return CompletedMatch{}, false, err
	}
	defer tx.Rollback()
	saved := CompletedMatch{Match: m, OfficialIdentity: official.Subject}
	var recorded int64
	var same, unbound bool
	err = tx.QueryRow(`SELECT m.id, m.recorded, m.replay_url, r.digest = ?1, r.token = ''
		FROM match_receipt r JOIN match m ON m.id = r.match_id
		WHERE ((r.digest = ?1 AND (r.token = '' OR ?2 = '')) OR (r.token = ?2 AND ?2 <> ''))
		AND m.official_identity_fingerprint = ?3 AND m.game_mode = ?4
		ORDER BY r.token = ?2 DESC, m.id LIMIT 1`,
		hash[:], token, official.Fingerprint, m.GameMode).Scan(&saved.ID, &recorded, &saved.ReplayUrl, &same, &unbound)
	if err == nil {
		if !same {
			return CompletedMatch{}, false, errMatchConflict
		}
		// An Adventure backup may arrive before the full report. Bind
		// its token once so later conflicts also return 409.
		if unbound && token != "" {
			if _, err := tx.Exec("UPDATE match_receipt SET token = ? WHERE match_id = ?", token, saved.ID); err != nil {
				return CompletedMatch{}, false, err
			}
			if err := tx.Commit(); err != nil {
				return CompletedMatch{}, false, err
			}
		}
		saved.Recorded = time.Unix(recorded, 0)
		return saved, false, nil
	}
	if err != sql.ErrNoRows {
		return CompletedMatch{}, false, err
	}
	if err := saved.insert(tx, official.Fingerprint); err != nil {
		return CompletedMatch{}, false, err
	}
	if _, err := tx.Exec("INSERT INTO match_receipt(match_id, digest, token) VALUES(?, ?, ?)", saved.ID, hash[:], token); err != nil {
		return CompletedMatch{}, false, err
	}
	if err := progressAchievementsViaMatch(tx, &saved.Match); err != nil {
		return CompletedMatch{}, false, fmt.Errorf("progress match achievements: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return CompletedMatch{}, false, err
	}
	return saved, true, nil
}

// Statements bound with tx.Stmt are closed by Commit or Rollback.
func (m *CompletedMatch) insert(tx *sql.Tx, fingerprint string) error {
	var recorded int64
	row := tx.Stmt(execInsertMatchStmt).QueryRow(m.Start.Unix(), m.End.Unix(), m.GameMode, m.OfficialIdentity, fingerprint, m.Boss)
	if err := row.Scan(&m.ID, &recorded); err != nil {
		return err
	}
	m.Recorded = time.Unix(recorded, 0)
	if err := m.insertPlayers(tx); err != nil {
		return err
	}
	metric := tx.Stmt(execInsertMatchMetricStmt)
	if len(m.diagnostics) != 0 {
		if _, err := metric.Exec(m.ID, matchDiagnosticsMetric, string(m.diagnostics)); err != nil {
			return fmt.Errorf("insert match diagnostics: %w", err)
		}
	}
	for key, value := range m.Metrics {
		if _, err := metric.Exec(m.ID, key, value); err != nil {
			return err
		}
	}
	return m.insertTeams(tx)
}

func (m *CompletedMatch) insertPlayers(tx *sql.Tx) error {
	player := tx.Stmt(execInsertMatchPlayerStmt)
	stat := tx.Stmt(execInsertMatchPlayerStatStmt)
	itemStat := tx.Stmt(execInsertMatchPlayerItemStatStmt)
	round := tx.Stmt(execInsertMatchPlayerRoundStmt)
	for id, p := range m.Players {
		if _, err := player.Exec(m.ID, id, p.Name, p.Team, p.Reward, p.Kills, p.Deaths, p.Winner, p.BossDamage); err != nil {
			return err
		}
		if err := creditGems(tx, id, p.Reward); err != nil {
			return err
		}
		for key, value := range p.Stats {
			if _, err := stat.Exec(m.ID, id, key, value); err != nil {
				return err
			}
		}
		for key, values := range p.ItemStats {
			for item, value := range values {
				if _, err := itemStat.Exec(m.ID, id, key, item, value); err != nil {
					return err
				}
			}
		}
		for i, captures := range p.GemCaptures {
			if _, err := round.Exec(m.ID, id, i, captures); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *CompletedMatch) insertTeams(tx *sql.Tx) error {
	team := tx.Stmt(execInsertMatchTeamStmt)
	boss := tx.Stmt(execInsertMatchTeamBossStmt)
	round := tx.Stmt(execInsertMatchTeamRoundStmt)
	for number, t := range m.Teams {
		if t == nil {
			continue
		}
		if _, err := team.Exec(m.ID, number, t.Points, t.BossDamage); err != nil {
			return err
		}
		for _, id := range t.Bosses {
			if _, err := boss.Exec(m.ID, number, id, false); err != nil {
				return err
			}
		}
		for i, captures := range t.GemCaptures {
			if _, err := round.Exec(m.ID, number, i, captures); err != nil {
				return err
			}
		}
	}
	return nil
}

func matchAttachmentStem(gameMode string, matchID int64) string {
	prefix := "Match"
	switch gameMode {
	case "pvpa":
		prefix = "TPVPA"
	case "arenas":
		prefix = "Arenas"
	case "ctg":
		prefix = "CTG"
	case "duels":
		prefix = "Duels"
	}
	return fmt.Sprintf("%s-%d", prefix, matchID)
}
