package main

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"

	"github.com/mattn/go-sqlite3"
)

//go:embed schema.sql
var dbSchema string

func openDatabase(path string) (*sql.DB, error) {
	conn, err := sql.Open("sqlite3", path+"?_txlock=immediate")
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1)
	if err := upgradeOfficialTable(conn); err != nil {
		conn.Close()
		return nil, fmt.Errorf("upgrade official hosts: %w", err)
	}
	if _, err := conn.Exec(dbSchema); err != nil {
		conn.Close()
		return nil, fmt.Errorf("initialize schema: %w", err)
	}
	if err := ensureReplayPartCount(conn); err != nil {
		conn.Close()
		return nil, fmt.Errorf("upgrade replay index: %w", err)
	}
	if err := migrateMatchOwners(conn); err != nil {
		conn.Close()
		return nil, fmt.Errorf("upgrade match owners: %w", err)
	}
	return conn, nil
}

// Move the legacy two-column table before the schema creates a writable
// view with the same name. Copy the keys and retire the old table atomically.
func upgradeOfficialTable(conn *sql.DB) error {
	tx, err := conn.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var legacy bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master
		WHERE type='table' AND name='official')`).Scan(&legacy); err != nil || !legacy {
		return err
	}
	if _, err := tx.Exec(`CREATE TABLE official_host (
		id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, key TEXT NOT NULL);
		INSERT INTO official_host(name, key) SELECT name, key FROM official;
		DROP TABLE official;`); err != nil {
		return err
	}
	return tx.Commit()
}

// A legacy key can itself look like a SHA-256 digest. Commit the marker
// and the rewrite together, including keys no longer in the official table.
func migrateMatchOwners(db *sql.DB) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.Raw(func(driver any) error {
		return driver.(*sqlite3.SQLiteConn).RegisterFunc("official_fingerprint", officialFingerprint, true)
	}); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`INSERT INTO schema_migration(name) VALUES ('match-owner-sha256')
		ON CONFLICT(name) DO NOTHING`)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 0 {
		if _, err := tx.Exec(`UPDATE match SET official_identity_fingerprint =
			official_fingerprint(CAST(official_identity_fingerprint AS BLOB))`); err != nil {
			return err
		}
	}
	// Match only the exact credential active at upgrade, never a display
	// name. A legacy receipt without a match_token used the map GUID.
	result, err = tx.Exec(`INSERT INTO schema_migration(name) VALUES ('match-origin')
		ON CONFLICT(name) DO NOTHING`)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO match_origin(match_id, host_id, map_token)
		SELECT m.id, h.id, CASE WHEN COALESCE(t.value, '') = '' THEN COALESCE(r.token, '') ELSE '' END
		FROM match m JOIN (
			SELECT official_fingerprint(CAST(key AS BLOB)) AS fingerprint, id
			FROM official_host GROUP BY key HAVING COUNT(*) = 1
		) h ON h.fingerprint = m.official_identity_fingerprint
		LEFT JOIN match_receipt r ON r.match_id = m.id
		LEFT JOIN match_metric t ON t.match_id = m.id AND t.key = 'match_token'
		WHERE NOT EXISTS (SELECT 1 FROM match_origin WHERE match_id = m.id)`); err != nil {
		return err
	}
	return tx.Commit()
}

const queryOfficial = `SELECT name, id FROM official_host WHERE key = ? GROUP BY key HAVING COUNT(*) = 1`

var (
	queryProfileStmt, queryProductsStmt, queryProductStmt               *sql.Stmt
	queryEquipmentStmt, queryInventoryStmt, queryInventoryItemCountStmt *sql.Stmt
	queryAccoladesStmt, queryAccoladeStmt                               *sql.Stmt
	execEquipStmt, execReduceGemsStmt, execInsertItemStmt               *sql.Stmt
	execIncreaseGemsStmt, execProfileUpsertChar                         *sql.Stmt
	execMoveLegacyGemsStmt, deleteLegacyGemsStmt                        *sql.Stmt

	queryMatchStmt, queryMatchLogStmt                                *sql.Stmt
	queryMatchPlayerStmt, queryMatchTeamStmt, queryMatchTeamBossStmt *sql.Stmt
	queryMatchPlayerRoundStmt, queryMatchTeamRoundStmt               *sql.Stmt

	execInsertMatchStmt, execUpdateMatchReplayStmt               *sql.Stmt
	execInsertMatchPlayerStmt, execInsertMatchPlayerStatStmt     *sql.Stmt
	execInsertMatchPlayerItemStatStmt                            *sql.Stmt
	execInsertMatchTeamStmt, execInsertMatchTeamBossStmt         *sql.Stmt
	execInsertMatchPlayerRoundStmt, execInsertMatchTeamRoundStmt *sql.Stmt
	execInsertMatchMetricStmt                                    *sql.Stmt

	queryAchievementDefsStmt, queryAchievementDefStmt                        *sql.Stmt
	queryAchievementsStmt, queryAchievementStmt, queryAchievementClaimedStmt *sql.Stmt
	execAchievementProgressStmt, execAchievementClaimStmt                    *sql.Stmt

	queryMatchAggregatePlayerStmt, queryMatchAggregatePlayerStatStmt *sql.Stmt
	queryMatchAggregatePlayerItemStatStmt                            *sql.Stmt
	queryMatchAggregateOnePlayerItemStatStmt                         *sql.Stmt
	queryStatsSummaryStmt, queryOfficialStmt                         *sql.Stmt
)

// Remember the destination of each prepared statement so shutdown and
// partial startup failures can close it and clear the same variable.
var preparedStatements []**sql.Stmt

func prepareStatements() error {
	closeStatements()

	var legacyLogs, legacyGems bool
	if err := db.QueryRow(`SELECT
		EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='match_log'),
		EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='gem')`).Scan(&legacyLogs, &legacyGems); err != nil {
		return err
	}

	var err error
	prepare := func(dst **sql.Stmt, query string) {
		if err != nil {
			return
		}
		*dst, err = db.Prepare(query)
		if err == nil {
			preparedStatements = append(preparedStatements, dst)
		}
	}

	prepare(&queryProfileStmt, "SELECT gems, gender, clothing_style, hair_style, hair_color, skin_color, eye_color, shirt_color, under_shirt_color, pants_color, shoe_color FROM profile WHERE id = ?")
	prepare(&queryProductsStmt, "SELECT prototype, name, price, accolade, achieve_game_mode, achieve_name FROM product WHERE (prototype = ?1 OR ?1 IS NULL) AND available = TRUE")
	prepare(&queryProductStmt, "SELECT price, accolade, achieve_game_mode, achieve_name FROM product WHERE available = TRUE AND prototype = ? AND name = ?")
	prepare(&queryEquipmentStmt, "SELECT prototype, name FROM item WHERE equipped = TRUE AND owner = ?")
	prepare(&queryInventoryStmt, "SELECT prototype, name, issued, purchase_price FROM item WHERE owner = ?")
	prepare(&queryInventoryItemCountStmt, "SELECT COUNT() FROM item WHERE prototype = ? AND name = ? AND owner = ?")
	prepare(&queryAccoladesStmt, "SELECT name, owner FROM accolade ORDER BY name, owner")
	prepare(&queryAccoladeStmt, "SELECT COUNT() FROM accolade WHERE name = ? AND owner = ?")

	// Equipping an item unequips the others of the same prototype.
	prepare(&execEquipStmt, `UPDATE item
SET equipped = CASE
		WHEN name = ? THEN 1
		ELSE 0
END
WHERE prototype = ?
 AND owner = ?`)
	prepare(&execReduceGemsStmt, "UPDATE profile SET gems = gems - ?1 WHERE gems >= ?1 AND id = ?2")
	prepare(&execInsertItemStmt, "INSERT INTO item (prototype, name, owner, purchase_price, accolade) VALUES (?, ?, ?, ?, ?) RETURNING issued")

	// Each relation is read once for the same filtered set of matches.
	// Filtering by player still returns their teammates and opponents.
	const selected = ` IN (SELECT m.id FROM match m
		WHERE (?1 IS NULL OR m.game_mode = ?1)
		AND (?2 IS NULL OR m.id IN (SELECT match_id FROM match_player WHERE id = ?2)))`
	// Older installations have an additional transcript archive. Prefer
	// the original tModLoader file when both formats exist for a match.
	logs := "SELECT match_id, 2 AS version FROM match_log_v2 WHERE published_at IS NOT NULL"
	if legacyLogs {
		logs += " UNION ALL SELECT match_id, 1 FROM match_log WHERE published_at IS NOT NULL"
	}
	prepare(&queryMatchLogStmt, `SELECT m.game_mode, l.version FROM match m JOIN (`+logs+`) l
		ON l.match_id=m.id WHERE m.id=? ORDER BY l.version DESC LIMIT 1`)
	prepare(&queryMatchStmt, `SELECT m.id, m.start, m.end, m.game_mode, m.recorded,
		m.replay_url, m.official_identity_subject, m.boss, m.id IN (SELECT match_id FROM (`+logs+`)),
		EXISTS(SELECT 1 FROM match_map_replay WHERE match_id = m.id AND available_at <= unixepoch())
		FROM match m
		WHERE m.id`+selected+` ORDER BY m.id`)

	// Sparse stats cannot store zero. Only infer it when the reporter explicitly
	// tracked assists, leaving missing data in older reports nullable.
	prepare(&queryMatchPlayerStmt, `SELECT p.match_id, p.id, p.name, p.team, p.reward,
			p.kills, p.deaths, p.winner, p.boss_damage,
			COALESCE(a.value, CASE WHEN tracked.value = 'true' THEN 0 END)
		FROM match_player p
		LEFT JOIN match_player_stat a ON a.match_id = p.match_id AND a.id = p.id AND a.key = 'assists'
		LEFT JOIN match_metric tracked ON tracked.match_id = p.match_id AND tracked.key = 'assists_tracked'
		WHERE p.match_id`+selected)
	prepare(&queryMatchTeamStmt, `SELECT match_id, team, points, boss_damage
		FROM match_team WHERE match_id`+selected+` ORDER BY match_id DESC, team DESC`)
	prepare(&queryMatchTeamBossStmt, `SELECT match_id, team, id FROM match_team_boss
		WHERE match_id`+selected+` ORDER BY match_id DESC, team DESC, id DESC`)
	prepare(&queryMatchPlayerRoundStmt, `SELECT match_id, id, "index", gem_captures
		FROM match_player_round WHERE match_id`+selected+` ORDER BY match_id DESC, id DESC, "index" DESC`)
	prepare(&queryMatchTeamRoundStmt, `SELECT match_id, team, "index", gem_captures
		FROM match_team_round WHERE match_id`+selected+` ORDER BY match_id DESC, team DESC, "index" DESC`)

	prepare(&execInsertMatchStmt, "INSERT INTO match (start, end, game_mode, official_identity_subject, official_identity_fingerprint, boss) VALUES (?, ?, ?, ?, ?, ?) RETURNING id, recorded")
	prepare(&execUpdateMatchReplayStmt, "UPDATE match SET replay_url = ? WHERE id = ? AND replay_url IS NULL")
	prepare(&execInsertMatchPlayerStmt, "INSERT INTO match_player (match_id, id, name, team, reward, kills, deaths, winner, boss_damage) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)")
	prepare(&execInsertMatchPlayerStatStmt, "INSERT INTO match_player_stat (match_id, id, key, value) VALUES (?, ?, ?, ?)")
	prepare(&execInsertMatchPlayerItemStatStmt, "INSERT INTO match_player_item_stat (match_id, id, key, item, value) VALUES (?, ?, ?, ?, ?)")
	prepare(&execInsertMatchTeamStmt, "INSERT INTO match_team (match_id, team, points, boss_damage) VALUES (?, ?, ?, ?)")
	prepare(&execInsertMatchTeamBossStmt, "INSERT INTO match_team_boss (match_id, team, id, first_blood) VALUES (?, ?, ?, ?)")
	prepare(&execInsertMatchMetricStmt, "INSERT INTO match_metric (match_id, key, value) VALUES (?, ?, ?)")
	prepare(&execInsertMatchPlayerRoundStmt, "INSERT INTO match_player_round (match_id, id, \"index\", gem_captures) VALUES (?, ?, ?, ?)")
	prepare(&execInsertMatchTeamRoundStmt, "INSERT INTO match_team_round (match_id, team, \"index\", gem_captures) VALUES (?, ?, ?, ?)")

	prepare(&execIncreaseGemsStmt, "UPDATE profile SET gems = gems + ? WHERE id = ?;")
	prepare(&execProfileUpsertChar, "INSERT INTO profile (id, gender, clothing_style, hair_style, hair_color, skin_color, eye_color, shirt_color, under_shirt_color, pants_color, shoe_color) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11) ON CONFLICT(id) DO UPDATE SET gender = ?2, clothing_style = ?3, hair_style = ?4, hair_color = ?5, skin_color = ?6, eye_color = ?7, shirt_color = ?8, under_shirt_color = ?9, pants_color = ?10, shoe_color = ?11 WHERE id = ?1;")

	prepare(&queryAchievementDefsStmt, "SELECT name, target, reward FROM achievement_def WHERE game_mode = ?")
	prepare(&queryAchievementDefStmt, "SELECT target, reward, no_ext_mut FROM achievement_def WHERE name = ? AND game_mode = ?")
	prepare(&queryAchievementClaimedStmt, "SELECT COUNT() FROM achievement WHERE name = ? AND game_mode = ? AND id = ? AND claimed IS NOT NULL and claimed_at IS NOT NULL")
	prepare(&queryAchievementsStmt, "SELECT name, progress, claimed, claimed_at FROM achievement WHERE game_mode = ? AND id = ?")
	prepare(&queryAchievementStmt, "SELECT progress, claimed, claimed_at FROM achievement WHERE name = ? AND game_mode = ? AND id = ?")
	prepare(&execAchievementProgressStmt, "INSERT INTO achievement (name, game_mode, id, progress) VALUES (?, ?, ?, ?) ON CONFLICT(name, game_mode, id) DO UPDATE SET progress=? WHERE claimed IS NULL AND claimed_at IS NULL")
	prepare(&execAchievementClaimStmt, "UPDATE achievement SET claimed=?, claimed_at=unixepoch() WHERE name=? AND game_mode=? AND id=? AND progress=? AND claimed_at IS NULL AND claimed IS NULL RETURNING claimed_at, progress")

	// Count the same matches and distinct Steam IDs as the two public lists.
	prepare(&queryStatsSummaryStmt, `SELECT m.game_mode, COUNT(DISTINCT m.id), COUNT(DISTINCT p.id)
		FROM match AS m LEFT JOIN match_player AS p ON p.match_id = m.id
		GROUP BY m.game_mode`)

	// Restrict by match ID first so SQLite can use the match_id-leading
	// primary keys instead of scanning all player stats for a small mode.
	const inMode = ` IN (SELECT id FROM match WHERE game_mode = ?1 OR ?1 IS NULL)`
	// Older reports could contain negative counts. Ignore those values in totals and ranking.
	prepare(&queryMatchAggregatePlayerStmt, `SELECT p.id, p.name, SUM(MAX(p.kills, 0)), SUM(MAX(p.deaths, 0)), SUM(p.winner), COUNT(*),
			COALESCE(SUM(t.points), 0)
		FROM match_player p JOIN match m ON p.match_id = m.id
		LEFT JOIN match_team t ON m.game_mode = 'pvpa' AND p.match_id = t.match_id AND p.team = t.team
		WHERE m.id`+inMode+`
		GROUP BY p.id ORDER BY SUM(p.winner) DESC, SUM(MAX(p.kills, 0)) DESC, MAX(m.start)`)
	prepare(&queryMatchAggregatePlayerStatStmt, `SELECT s.id, s.key, SUM(s.value)
		FROM match_player_stat s WHERE s.match_id`+inMode+`
		GROUP BY s.id, s.key`)

	const items = `SELECT s.id, s.key, s.item, SUM(s.value)
		FROM match_player_item_stat s WHERE s.match_id` + inMode
	const byItem = ` GROUP BY s.id, s.key, s.item`
	prepare(&queryMatchAggregatePlayerItemStatStmt, items+byItem)
	prepare(&queryMatchAggregateOnePlayerItemStatStmt, items+" AND s.id = ?2"+byItem)

	prepare(&queryOfficialStmt, queryOfficial)

	if legacyGems {
		prepare(&execMoveLegacyGemsStmt, "UPDATE profile AS p SET gems = p.gems + legacy.count FROM gem AS legacy WHERE p.id = legacy.id AND p.id = ?;")
		prepare(&deleteLegacyGemsStmt, "DELETE FROM gem WHERE id = ?;")
	}

	if err != nil {
		closeStatements()
	}
	return err
}

func closeStatements() {
	invalidateStatsSummary()
	for _, dst := range preparedStatements {
		(*dst).Close()
		*dst = nil
	}
	preparedStatements = nil
}

// scanRows finishes each read before starting another on the transaction's
// single connection. The transaction carries the HTTP cancellation context.
func scanRows(tx *sql.Tx, stmt *sql.Stmt, scan func(*sql.Rows) error, args ...any) error {
	query := tx.Stmt(stmt)
	defer query.Close()
	rows, err := query.Query(args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}
