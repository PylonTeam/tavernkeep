package main

import (
	"context"
	"database/sql"
	"encoding/json"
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

// FIXME: why when unmarshalling Match does this one not respect required bindings?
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

	isPvpa := m.GameMode == "pvpa"
	isArenas := m.GameMode == "arenas"
	isCtg := m.GameMode == "ctg"
	isDuels := m.GameMode == "duels"

	if !isPvpa && !isArenas && !isCtg && !isDuels {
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

	if !isArenas {
		if m.Boss != nil {
			return fmt.Errorf("%w: cannot provide boss for this game mode", ErrMalformedMatch)
		}
	}

	for id, p := range m.Players {
		// Avatar URLs are response-only and always come from Steam.
		if p.AvatarURL != "" {
			p.AvatarURL = ""
			m.Players[id] = p
		}
		if !isArenas && !isPvpa && p.BossDamage != nil {
			return fmt.Errorf("%w: cannot provide player boss damage for this game mode", ErrMalformedMatch)
		}

		if isDuels {
			_, hasBossDamageStat := p.Stats["boss_damage_dealt"]
			_, hasBossDamageItemStat := p.ItemStats["boss_damage_dealt"]
			if hasBossDamageStat || hasBossDamageItemStat {
				return fmt.Errorf("%w: cannot provide boss damage stats for Duels", ErrMalformedMatch)
			}
		}

		if !isCtg && p.GemCaptures != nil {
			return fmt.Errorf("%w: cannot provide player gem captures for this game mode", ErrMalformedMatch)
		}
	}

	for _, t := range m.Teams {
		if t == nil {
			continue
		}

		if !isPvpa && t.Points != nil {
			return fmt.Errorf("%w: cannot provide points for this game mode", ErrMalformedMatch)
		}

		if !isArenas && !isPvpa && t.BossDamage != nil {
			return fmt.Errorf("%w: cannot provide team boss damage for this game mode", ErrMalformedMatch)
		}

		if isDuels && t.Bosses != nil {
			return fmt.Errorf("%w: cannot provide team bosses for Duels", ErrMalformedMatch)
		}

		if !isCtg && t.GemCaptures != nil {
			return fmt.Errorf("%w: cannot provide team gem captures for this game mode", ErrMalformedMatch)
		}
	}

	m.mapReplayToken = body.MapReplayToken
	m.diagnostics = canonicalMatchDiagnostics(body.Diagnostics, func(id uint64) bool {
		_, ok := m.Players[id]
		return ok
	})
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
	if version := c.GetUint32("version"); version != 1 {
		abortStatusError(c, http.StatusBadRequest, ErrVersion)
		return
	}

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
		c.Error(fmt.Errorf("%w: %w", ErrDatabase, err))
		abortStatusError(c, http.StatusInternalServerError, ErrDatabase)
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

func recordMatchPayload(tx *sql.Tx, m Match, official OfficialIdentity) (CompletedMatch, error) {
	if _, reserved := m.Metrics[matchDiagnosticsMetric]; reserved {
		m.Metrics = maps.Clone(m.Metrics)
		delete(m.Metrics, matchDiagnosticsMetric)
	}
	mRes := CompletedMatch{Match: m, OfficialIdentity: official.Subject}

	// FIXME: MORE CONTEXT!!
	txExecInsertMatchStmt := tx.Stmt(execInsertMatchStmt)
	defer txExecInsertMatchStmt.Close()
	txExecInsertMatchPlayerStmt := tx.Stmt(execInsertMatchPlayerStmt)
	defer txExecInsertMatchPlayerStmt.Close()
	txExecIncreaseGemsStmt := tx.Stmt(execIncreaseGemsStmt)
	defer txExecIncreaseGemsStmt.Close()
	txExecInsertMatchMetricStmt := tx.Stmt(execInsertMatchMetricStmt)
	defer txExecInsertMatchMetricStmt.Close()
	txExecInsertMatchPlayerStatStmt := tx.Stmt(execInsertMatchPlayerStatStmt)
	defer txExecInsertMatchPlayerStatStmt.Close()
	txExecInsertMatchPlayerItemStatStmt := tx.Stmt(execInsertMatchPlayerItemStatStmt)
	defer txExecInsertMatchPlayerItemStatStmt.Close()
	txExecInsertMatchPlayerRoundStmt := tx.Stmt(execInsertMatchPlayerRoundStmt)
	defer txExecInsertMatchPlayerRoundStmt.Close()
	txExecInsertMatchTeamRoundStmt := tx.Stmt(execInsertMatchTeamRoundStmt)
	defer txExecInsertMatchTeamRoundStmt.Close()

	var recorded int64
	if err := txExecInsertMatchStmt.QueryRow(m.Start.Unix(), m.End.Unix(), m.GameMode, official.Subject, official.Fingerprint, m.Boss).Scan(&mRes.ID, &recorded); err != nil {
		return CompletedMatch{}, fmt.Errorf("%w: %w", ErrDatabase, err)
	}

	mRes.Recorded = time.Unix(recorded, 0)

	for id, player := range m.Players {
		if _, err := txExecInsertMatchPlayerStmt.Exec(mRes.ID, id, player.Name, player.Team, player.Reward, player.Kills, player.Deaths, player.Winner, player.BossDamage); err != nil {
			return CompletedMatch{}, fmt.Errorf("%w: %w", ErrDatabase, err)
		}

		if player.Reward > 0 {
			if _, err := txExecIncreaseGemsStmt.Exec(player.Reward, id); err != nil {
				return CompletedMatch{}, fmt.Errorf("%w: %w", ErrDatabase, err)
			}
		}

		for key, value := range player.Stats {
			if _, err := txExecInsertMatchPlayerStatStmt.Exec(mRes.ID, id, key, value); err != nil {
				return CompletedMatch{}, fmt.Errorf("%w: %w", ErrDatabase, err)
			}
		}

		for key, values := range player.ItemStats {
			for item, value := range values {
				if _, err := txExecInsertMatchPlayerItemStatStmt.Exec(mRes.ID, id, key, item, value); err != nil {
					return CompletedMatch{}, fmt.Errorf("%w: %w", ErrDatabase, err)
				}
			}
		}

		for i, gemCaptures := range player.GemCaptures {
			if _, err := txExecInsertMatchPlayerRoundStmt.Exec(mRes.ID, id, i, gemCaptures); err != nil {
				return CompletedMatch{}, fmt.Errorf("%w: %w", ErrDatabase, err)
			}
		}
	}

	if len(m.diagnostics) != 0 {
		if _, err := txExecInsertMatchMetricStmt.Exec(mRes.ID, matchDiagnosticsMetric, string(m.diagnostics)); err != nil {
			return CompletedMatch{}, fmt.Errorf("%w: insert match diagnostics: %w", ErrDatabase, err)
		}
	}
	for key, value := range m.Metrics {
		if _, err := txExecInsertMatchMetricStmt.Exec(mRes.ID, key, value); err != nil {
			return CompletedMatch{}, fmt.Errorf("%w: %w", ErrDatabase, err)
		}
	}

	txExecInsertMatchTeamStmt := tx.Stmt(execInsertMatchTeamStmt)
	defer txExecInsertMatchTeamStmt.Close()
	txExecInsertMatchTeamBossStmt := tx.Stmt(execInsertMatchTeamBossStmt)
	defer txExecInsertMatchTeamBossStmt.Close()

	for i, team := range m.Teams[1:] {
		if team == nil {
			continue
		}

		teamNumber := i + 1

		if _, err := txExecInsertMatchTeamStmt.Exec(mRes.ID, teamNumber, team.Points, team.BossDamage); err != nil {
			return CompletedMatch{}, fmt.Errorf("%w: %w", ErrDatabase, err)
		}

		for _, boss := range team.Bosses {
			// TODO: implement first blood bosses here!
			if _, err := txExecInsertMatchTeamBossStmt.Exec(mRes.ID, teamNumber, boss, false); err != nil {
				return CompletedMatch{}, fmt.Errorf("%w: %w", ErrDatabase, err)
			}
		}

		for i, gemCaptures := range team.GemCaptures {
			if _, err := txExecInsertMatchTeamRoundStmt.Exec(mRes.ID, teamNumber, i, gemCaptures); err != nil {
				return CompletedMatch{}, fmt.Errorf("%w: %w", ErrDatabase, err)
			}
		}
	}

	if err := progressAchievementsViaMatch(tx, &m); err != nil {
		return CompletedMatch{}, fmt.Errorf("issue progressing achievements via match: %w", err)
	}

	return mRes, nil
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
	// FIXME: put legal hold/lock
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

func recordMatchHandler(c *gin.Context) {
	officialAny, hasOfficial := c.Get("official")
	if !hasOfficial {
		abortStatusError(c, http.StatusUnauthorized, ErrNoOfficialAuth)
		return
	}
	official := officialAny.(OfficialIdentity)

	var m Match
	var replayHeader *multipart.FileHeader

	switch c.GetUint32("version") {
	case 1:
		if c.ContentType() != "application/json" {
			c.AbortWithStatus(http.StatusUnsupportedMediaType)
			return
		}

		if err := c.ShouldBind(&m); err != nil {
			err = fmt.Errorf("%w: %w", ErrMalformedBody, err)
			abortStatusError(c, http.StatusBadRequest, err)
			return
		}
	case 2:
		if c.ContentType() != "multipart/form-data" {
			c.AbortWithStatus(http.StatusUnsupportedMediaType)
			return
		}

		type requestBody struct {
			Replay  *multipart.FileHeader `form:"replay" binding:"omitempty"`
			Payload string                `form:"payload" binding:"required"`
		}
		var body requestBody
		if err := c.ShouldBind(&body); err != nil {
			err = fmt.Errorf("%w: %w", ErrMalformedBody, err)
			abortStatusError(c, http.StatusBadRequest, err)
			return
		}

		if err := json.Unmarshal([]byte(body.Payload), &m); err != nil {
			err = fmt.Errorf("%w: %w", ErrMalformedBody, err)
			abortStatusError(c, http.StatusBadRequest, err)
			return
		}

		replayHeader = body.Replay
		// binding not marked as required, check it here (you should always be submitting a replay from here)
		if replayHeader == nil {
			err := fmt.Errorf("%w: must include replay", ErrMalformedBody)
			abortStatusError(c, http.StatusBadRequest, err)
			return
		}
	default:
		abortStatusError(c, http.StatusBadRequest, ErrVersion)
		return
	}

	// FIXME: nil context? BAD!!!
	tx, err := db.BeginTx(context.TODO(), nil)
	if err != nil {
		err = fmt.Errorf("%w: %w", ErrDatabase, err)
		c.Error(err)
		abortStatusError(c, http.StatusInternalServerError, err)
		return
	}

	defer tx.Rollback()

	mRes, err := recordMatchPayload(tx, m, official)
	if err != nil {
		c.Error(err)
		abortStatusError(c, http.StatusInternalServerError, err)
		return
	}

	if err := tx.Commit(); err != nil {
		err = fmt.Errorf("%w: %w", ErrDatabase, err)
		c.Error(err)
		abortStatusError(c, http.StatusInternalServerError, err)
		return
	}

	if replayGUID.MatchString(m.mapReplayToken) {
		publishMapReplay(mRes.ID, official, m.mapReplayToken, m.Start, m.End)
	}
	invalidateStatsSummary()
	if steamAvatars != nil {
		for id := range mRes.Players {
			steamAvatars.lookup(id)
		}
	}
	if replayHeader != nil {
		// The match is already saved. A storage problem only costs it the replay.
		if replayURL, err := saveReplay(mRes, replayHeader); err != nil {
			log.Printf("Could not save the replay for match %d: %v", mRes.ID, err)
			c.Error(fmt.Errorf("%w: %w", ErrReplaySave, err))
		} else {
			mRes.ReplayUrl = &replayURL
		}
	}
	c.JSON(http.StatusCreated, mRes)
}
