package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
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
	saved, err := recordMatch(m, official)
	if err != nil {
		c.Error(err)
		abortStatusError(c, http.StatusInternalServerError, err)
		return
	}
	if replayGUID.MatchString(m.mapReplayToken) {
		publishMapReplay(saved.ID, official, m.mapReplayToken, m.Start, m.End)
	}
	invalidateStatsSummary()
	if steamAvatars != nil {
		for id := range saved.Players {
			steamAvatars.lookup(id)
		}
	}
	if replayHeader != nil {
		// The match is already saved. A storage problem only costs it the replay.
		if replayURL, err := saveReplay(saved, replayHeader); err != nil {
			log.Printf("Could not save the replay for match %d: %v", saved.ID, err)
			c.Error(fmt.Errorf("%w: %w", ErrReplaySave, err))
		} else {
			saved.ReplayUrl = &replayURL
		}
	}
	c.JSON(http.StatusCreated, saved)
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
		if err == nil && replay == nil {
			err = errors.New("must include replay")
		}
	default:
		abortStatusError(c, http.StatusBadRequest, ErrVersion)
		return nil, false
	}
	if err != nil {
		abortStatusError(c, http.StatusBadRequest, fmt.Errorf("%w: %w", ErrMalformedBody, err))
		return nil, false
	}
	return replay, true
}

// Save the complete result even if the submitting server stops waiting.
// No replay work can begin until all match writes and rewards commit.
func recordMatch(m Match, official OfficialIdentity) (CompletedMatch, error) {
	if _, reserved := m.Metrics[matchDiagnosticsMetric]; reserved {
		m.Metrics = maps.Clone(m.Metrics)
		delete(m.Metrics, matchDiagnosticsMetric)
	}
	saved := CompletedMatch{Match: m, OfficialIdentity: official.Subject}
	tx, err := db.Begin()
	if err != nil {
		return CompletedMatch{}, fmt.Errorf("%w: %w", ErrDatabase, err)
	}
	defer tx.Rollback()
	if err := saved.insert(tx, official.Fingerprint); err != nil {
		return CompletedMatch{}, fmt.Errorf("%w: %w", ErrDatabase, err)
	}
	if err := progressAchievementsViaMatch(tx, &saved.Match); err != nil {
		return CompletedMatch{}, fmt.Errorf("issue progressing achievements via match: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return CompletedMatch{}, fmt.Errorf("%w: %w", ErrDatabase, err)
	}
	return saved, nil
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
	gems := tx.Stmt(execIncreaseGemsStmt)
	stat := tx.Stmt(execInsertMatchPlayerStatStmt)
	itemStat := tx.Stmt(execInsertMatchPlayerItemStatStmt)
	round := tx.Stmt(execInsertMatchPlayerRoundStmt)
	for id, p := range m.Players {
		if _, err := player.Exec(m.ID, id, p.Name, p.Team, p.Reward, p.Kills, p.Deaths, p.Winner, p.BossDamage); err != nil {
			return err
		}
		if p.Reward > 0 {
			if _, err := gems.Exec(p.Reward, id); err != nil {
				return err
			}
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

// Call this without an open transaction. The database has one connection, so
// holding it during an upload stalls every other request.
func saveReplay(m CompletedMatch, header *multipart.FileHeader) (string, error) {
	replay, err := header.Open()
	if err != nil {
		return "", err
	}
	defer replay.Close()

	// Game servers stop waiting after 10 seconds. Finish the upload anyway.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	key := "replay/" + matchAttachmentStem(m.GameMode, m.ID) + ".reese"
	if _, err := s3Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &s3ReplayBucket,
		Key:    &key,
		Body:   replay,
		ACL:    types.ObjectCannedACLPublicRead,
	}); err != nil {
		return "", err
	}
	replayURL := (&url.URL{Scheme: "https", Host: s3Endpoint, Path: key}).String()
	_, err = execUpdateMatchReplayStmt.ExecContext(ctx, replayURL, m.ID)
	return replayURL, err
}
