package main

import "database/sql"

const dbSchema = `
pragma journal_mode = WAL;
pragma busy_timeout = 5000;
pragma synchronous = normal;
pragma mmap_size = 30000000000;

CREATE TABLE IF NOT EXISTS web_sessions (
    token_hash BLOB PRIMARY KEY NOT NULL,
    steam_id TEXT NOT NULL,
    expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_web_sessions_expiry ON web_sessions(expires_at);

CREATE TABLE IF NOT EXISTS adventure_numbers (
    id INTEGER PRIMARY KEY CHECK(id = 1),
    last_reserved INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS admin_events (
    id INTEGER PRIMARY KEY,
    at INTEGER NOT NULL,
    actor TEXT NOT NULL,
    action TEXT NOT NULL,
    target TEXT NOT NULL,
    result TEXT NOT NULL
);

-- A receipt and its game edit commit together. Keep the existing deployment
-- history separate so its most recent 50 entries remain deployment events.
CREATE TABLE IF NOT EXISTS admin_change (
    id INTEGER PRIMARY KEY,
    at INTEGER NOT NULL,
    actor TEXT NOT NULL,
    action TEXT NOT NULL,
    target TEXT NOT NULL,
    request_id TEXT NOT NULL,
    fingerprint BLOB NOT NULL CHECK (length(fingerprint) = 32),
    before_json TEXT NOT NULL CHECK (length(CAST(before_json AS BLOB)) <= 4096 AND json_valid(before_json)),
    after_json TEXT NOT NULL CHECK (length(CAST(after_json AS BLOB)) <= 4096 AND json_valid(after_json)),
    reason TEXT NOT NULL DEFAULT '' CHECK (length(reason) <= 160),
    UNIQUE (actor, request_id)
);
CREATE INDEX IF NOT EXISTS idx_admin_change_target ON admin_change(target, id);

-- The tModLoader hash of each mod built from GitHub.
CREATE TABLE IF NOT EXISTS mod_builds (
    hash TEXT PRIMARY KEY NOT NULL,
    commit_id TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS profile (
    id TEXT NOT NULL,
    gems INTEGER NOT NULL DEFAULT 0,
    gender INTEGER NOT NULL,
    clothing_style INTEGER NOT NULL,
    hair_style INTEGER NOT NULL,
    hair_color INTEGER NOT NULL,
    skin_color INTEGER NOT NULL,
    eye_color INTEGER NOT NULL,
    shirt_color INTEGER NOT NULL,
    under_shirt_color INTEGER NOT NULL,
    pants_color INTEGER NOT NULL,
    shoe_color INTEGER NOT NULL,
    CONSTRAINT pk PRIMARY KEY (id),
    CONSTRAINT gems_check CHECK (gems >= 0)
);

CREATE TABLE IF NOT EXISTS product (
    prototype TEXT NOT NULL,
    name TEXT NOT NULL,
    price INTEGER NOT NULL,
    accolade TEXT,
    achieve_game_mode TEXT,
    achieve_name TEXT,
    available INTEGER NOT NULL DEFAULT FALSE,
    CONSTRAINT pk PRIMARY KEY (prototype, name),
    CONSTRAINT price_check CHECK (price >= 0),
    CONSTRAINT availabile_check CHECK (available IN (FALSE, TRUE))
);

CREATE TABLE IF NOT EXISTS item (
    prototype TEXT NOT NULL,
    name TEXT NOT NULL,
    equipped INTEGER NOT NULL DEFAULT FALSE,
    owner TEXT NOT NULL,
    issued INTEGER NOT NULL DEFAULT (unixepoch()),
    purchase_price INTEGER,
    accolade TEXT,
    CONSTRAINT pk PRIMARY KEY (prototype, name, owner),
    CONSTRAINT equipped_check CHECK (equipped IN (FALSE, TRUE)),
    CONSTRAINT purchase_price_check CHECK (purchase_price >= 0)
);

CREATE TABLE IF NOT EXISTS match (
	id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
	start INTEGER NOT NULL,
	end INTEGER NOT NULL,
	game_mode TEXT NOT NULL,
	recorded INTEGER NOT NULL DEFAULT (unixepoch()),
	replay_url TEXT,
	official_identity_subject TEXT NOT NULL,
	official_identity_fingerprint TEXT NOT NULL,
	boss INTEGER,
	CONSTRAINT start_end_unity_check CHECK (start <= end)
);

CREATE TABLE IF NOT EXISTS match_map_replay (
	match_id INTEGER PRIMARY KEY REFERENCES match(id) ON DELETE CASCADE,
	part_count INTEGER NOT NULL DEFAULT 1,
	available_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS match_log_v2 (
	match_id INTEGER NOT NULL PRIMARY KEY REFERENCES match(id),
	sha256 TEXT NOT NULL CHECK (length(sha256) = 64),
	byte_size INTEGER NOT NULL CHECK (byte_size > 0),
	log_url TEXT,
	published_at INTEGER,
	CHECK ((log_url IS NULL) = (published_at IS NULL))
);

CREATE TABLE IF NOT EXISTS match_player (
	match_id INTEGER NOT NULL,
	id TEXT NOT NULL,
	name TEXT NOT NULL,
	team INTEGER NOT NULL,
	reward INTEGER NOT NULL DEFAULT 0,
	kills INTEGER NOT NULL,
	deaths INTEGER NOT NULL,
	winner INTEGER NOT NULL,
	boss_damage INTEGER,
	CONSTRAINT pk PRIMARY KEY (match_id, id),
	CONSTRAINT reward_check CHECK (reward >= 0),
	CONSTRAINT winner_check CHECK (winner IN (FALSE, TRUE))
);

CREATE TABLE IF NOT EXISTS match_player_stat (
	match_id INTEGER NOT NULL,
	id TEXT NOT NULL,
	"key" TEXT NOT NULL,
	value INTEGER NOT NULL,
	CONSTRAINT pk PRIMARY KEY (match_id, id, "key"),
	CONSTRAINT value_check CHECK (value > 0)
);

CREATE TABLE IF NOT EXISTS match_player_item_stat (
	match_id INTEGER NOT NULL,
	id TEXT NOT NULL,
	"key" TEXT NOT NULL,
	item INTEGER NOT NULL,
	value INTEGER NOT NULL,
	CONSTRAINT pk PRIMARY KEY (match_id, id, "key", item),
	CONSTRAINT value_check CHECK (value > 0)
);

CREATE TABLE IF NOT EXISTS match_team (
	match_id INTEGER NOT NULL,
	team INTEGER NOT NULL,
	points INTEGER,
	boss_damage INTEGER,
	CONSTRAINT pk PRIMARY KEY (match_id, team),
	CONSTRAINT team_check CHECK (team > 0),
	CONSTRAINT points_check CHECK (points >= 0)
);

CREATE TABLE IF NOT EXISTS match_player_round (
	match_id INTEGER NOT NULL,
	id TEXT NOT NULL,
	"index" INTEGER NOT NULL,
	gem_captures INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS match_team_round (
	match_id INTEGER NOT NULL,
	team INTEGER NOT NULL,
	"index" INTEGER NOT NULL,
	gem_captures INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS match_team_boss (
	match_id INTEGER NOT NULL,
	team INTEGER NOT NULL,
	id INTEGER NOT NULL,
	first_blood INTEGER NOT NULL,
	CONSTRAINT pk PRIMARY KEY (match_id, team, id),
	CONSTRAINT team_check CHECK (team > 0)
);

CREATE TABLE IF NOT EXISTS match_metric (
	match_id INTEGER NOT NULL,
	"key" TEXT NOT NULL,
	value TEXT NOT NULL,
	CONSTRAINT pk PRIMARY KEY (match_id, "key")
);

CREATE TABLE IF NOT EXISTS accolade (
	name TEXT NOT NULL,
	owner TEXT NOT NULL,
	CONSTRAINT pk PRIMARY KEY (name, owner)
);

CREATE TABLE IF NOT EXISTS achievement_def (
	name TEXT NOT NULL,
	game_mode TEXT NOT NULL,
	target INTEGER NOT NULL,
	reward INTEGER NOT NULL,
	no_ext_mut INTEGER NOT NULL DEFAULT FALSE,
	CONSTRAINT pk PRIMARY KEY (name, game_mode),
	CONSTRAINT target_check CHECK (target > 0),
	CONSTRAINT reward_check CHECK (reward >= 0),
	CONSTRAINT no_ext_mut_check CHECK (no_ext_mut IN (FALSE, TRUE))
);

CREATE TABLE IF NOT EXISTS achievement (
	name TEXT NOT NULL,
	game_mode TEXT NOT NULL,
	id TEXT NOT NULL,
	progress INTEGER NOT NULL,
	claimed INTEGER,
	claimed_at INTEGER,
	CONSTRAINT pk PRIMARY KEY (name, game_mode, id),
	CONSTRAINT progress_check CHECK (progress > 0)
);

CREATE TABLE IF NOT EXISTS official (
	name TEXT NOT NULL,
	key TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_item_owner ON item(owner);
CREATE INDEX IF NOT EXISTS idx_product_available ON product(available);

CREATE INDEX IF NOT EXISTS idx_accolade_owner ON accolade(owner);

CREATE INDEX IF NOT EXISTS idx_achievement_def_game_mode ON achievement_def(game_mode);
CREATE INDEX IF NOT EXISTS idx_achievement_game_mode_id ON achievement(game_mode, id);

CREATE INDEX IF NOT EXISTS idx_match_game_mode ON match(game_mode);
CREATE INDEX IF NOT EXISTS idx_match_player_player ON match_player(id, match_id);
CREATE INDEX IF NOT EXISTS idx_match_player_stat_player ON match_player_stat(id, match_id, key);
CREATE INDEX IF NOT EXISTS idx_match_player_round_match ON match_player_round(match_id, id, "index");
CREATE INDEX IF NOT EXISTS idx_match_team_round_match ON match_team_round(match_id, team, "index");
CREATE INDEX IF NOT EXISTS idx_match_player_item_stat_player ON match_player_item_stat(id, match_id, key, item);
`

var (
	queryProfileStmt            *sql.Stmt
	queryProductsStmt           *sql.Stmt
	queryProductStmt            *sql.Stmt
	queryEquipmentStmt          *sql.Stmt
	queryInventoryStmt          *sql.Stmt
	queryInventoryItemCountStmt *sql.Stmt
	queryAccoladesStmt          *sql.Stmt
	queryAccoladeStmt           *sql.Stmt

	execEquipStmt      *sql.Stmt
	execReduceGemsStmt *sql.Stmt
	execInsertItemStmt *sql.Stmt

	queryMatchStmt            *sql.Stmt
	queryMatchLogStmt         *sql.Stmt
	queryMatchPlayerStmt      *sql.Stmt
	queryMatchTeamStmt        *sql.Stmt
	queryMatchTeamBossStmt    *sql.Stmt
	queryMatchPlayerRoundStmt *sql.Stmt
	queryMatchTeamRoundStmt   *sql.Stmt

	execInsertMatchStmt               *sql.Stmt
	execUpdateMatchReplayStmt         *sql.Stmt
	execInsertMatchPlayerStmt         *sql.Stmt
	execInsertMatchPlayerStatStmt     *sql.Stmt
	execInsertMatchPlayerItemStatStmt *sql.Stmt
	execInsertMatchTeamStmt           *sql.Stmt
	execInsertMatchTeamBossStmt       *sql.Stmt
	execInsertMatchMetricStmt         *sql.Stmt
	execInsertMatchPlayerRoundStmt    *sql.Stmt
	execInsertMatchTeamRoundStmt      *sql.Stmt

	execIncreaseGemsStmt  *sql.Stmt
	execProfileUpsertChar *sql.Stmt

	queryAchievementDefsStmt    *sql.Stmt
	queryAchievementDefStmt     *sql.Stmt
	queryAchievementClaimedStmt *sql.Stmt

	queryAchievementsStmt *sql.Stmt
	queryAchievementStmt  *sql.Stmt

	execAchievementProgressStmt *sql.Stmt
	execAchievementClaimStmt    *sql.Stmt

	queryMatchAggregatePlayerStmt            *sql.Stmt
	queryMatchAggregatePlayerStatStmt        *sql.Stmt
	queryMatchAggregatePlayerItemStatStmt    *sql.Stmt
	queryMatchAggregateOnePlayerItemStatStmt *sql.Stmt
	queryStatsSummaryStmt                    *sql.Stmt
	queryOfficialStmt                        *sql.Stmt

	execMoveLegacyGemsStmt *sql.Stmt
	deleteLegacyGemsStmt   *sql.Stmt
)

func prepareStatements() error {
	var err error
	if queryProfileStmt, err = db.Prepare("SELECT gems, gender, clothing_style, hair_style, hair_color, skin_color, eye_color, shirt_color, under_shirt_color, pants_color, shoe_color FROM profile WHERE id = ?"); err != nil {
		return err
	}

	if queryProductsStmt, err = db.Prepare("SELECT prototype, name, price, accolade, achieve_game_mode, achieve_name FROM product WHERE (prototype = ?1 OR ?1 IS NULL) AND available = TRUE"); err != nil {
		return err
	}

	if queryProductStmt, err = db.Prepare("SELECT price, accolade, achieve_game_mode, achieve_name FROM product WHERE available = TRUE AND prototype = ? AND name = ?"); err != nil {
		return err
	}

	if queryEquipmentStmt, err = db.Prepare("SELECT prototype, name FROM item WHERE equipped = TRUE AND owner = ?"); err != nil {
		return err
	}

	if queryInventoryStmt, err = db.Prepare("SELECT prototype, name, issued, purchase_price FROM item WHERE owner = ?"); err != nil {
		return err
	}

	if queryInventoryItemCountStmt, err = db.Prepare("SELECT COUNT() FROM item WHERE prototype = ? AND name = ? AND owner = ?"); err != nil {
		return err
	}

	if queryAccoladesStmt, err = db.Prepare("SELECT name, owner FROM accolade"); err != nil {
		return err
	}

	if queryAccoladeStmt, err = db.Prepare("SELECT COUNT() FROM accolade WHERE name = ? AND owner = ?"); err != nil {
		return err
	}

	// Subquery: Set equipped with matching name to 1, and all non-matching 0 (un-equip everything else)
	if execEquipStmt, err = db.Prepare(`UPDATE item
SET equipped = CASE
		WHEN name = ? THEN 1
		ELSE 0
END
WHERE prototype = ?
 AND owner = ?`); err != nil {
		return err
	}

	if execReduceGemsStmt, err = db.Prepare("UPDATE profile SET gems = gems - ?1 WHERE gems >= ?1 AND id = ?2"); err != nil {
		return err
	}

	if execInsertItemStmt, err = db.Prepare("INSERT INTO item (prototype, name, owner, purchase_price, accolade) VALUES (?, ?, ?, ?, ?) RETURNING issued"); err != nil {
		return err
	}

	// Each relation is read once for the same filtered set of matches.
	// Filtering by player still returns their teammates and opponents.
	const selected = ` IN (SELECT m.id FROM match m
		WHERE (?1 IS NULL OR m.game_mode = ?1)
		AND (?2 IS NULL OR m.id IN (SELECT match_id FROM match_player WHERE id = ?2)))`
	// Older installations have an additional transcript archive. Prefer
	// the original tModLoader file when both formats exist for a match.
	var legacy bool
	if err = db.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='match_log')").Scan(&legacy); err != nil {
		return err
	}
	logs := "SELECT match_id, 2 AS version FROM match_log_v2 WHERE published_at IS NOT NULL"
	if legacy {
		logs += " UNION ALL SELECT match_id, 1 FROM match_log WHERE published_at IS NOT NULL"
	}
	if queryMatchLogStmt, err = db.Prepare(`SELECT m.game_mode, l.version FROM match m JOIN (` + logs + `) l
		ON l.match_id=m.id WHERE m.id=? ORDER BY l.version DESC LIMIT 1`); err != nil {
		return err
	}
	if queryMatchStmt, err = db.Prepare(`SELECT m.id, m.start, m.end, m.game_mode, m.recorded,
		m.replay_url, m.official_identity_subject, m.boss, m.id IN (SELECT match_id FROM (` + logs + `)),
		EXISTS(SELECT 1 FROM match_map_replay WHERE match_id = m.id AND available_at <= unixepoch())
		FROM match m
		WHERE m.id` + selected + ` ORDER BY m.id`); err != nil {
		return err
	}

	// Sparse stats cannot store zero. Only infer it when the reporter explicitly
	// tracked assists, leaving missing data in older reports nullable.
	if queryMatchPlayerStmt, err = db.Prepare(`SELECT p.match_id, p.id, p.name, p.team, p.reward,
			p.kills, p.deaths, p.winner, p.boss_damage,
			COALESCE(a.value, CASE WHEN tracked.value = 'true' THEN 0 END)
		FROM match_player p
		LEFT JOIN match_player_stat a ON a.match_id = p.match_id AND a.id = p.id AND a.key = 'assists'
		LEFT JOIN match_metric tracked ON tracked.match_id = p.match_id AND tracked.key = 'assists_tracked'
		WHERE p.match_id` + selected); err != nil {
		return err
	}

	if queryMatchTeamStmt, err = db.Prepare(`SELECT match_id, team, points, boss_damage
		FROM match_team WHERE match_id` + selected + ` ORDER BY match_id DESC, team DESC`); err != nil {
		return err
	}

	if queryMatchTeamBossStmt, err = db.Prepare(`SELECT match_id, team, id FROM match_team_boss
		WHERE match_id` + selected + ` ORDER BY match_id DESC, team DESC, id DESC`); err != nil {
		return err
	}

	if queryMatchPlayerRoundStmt, err = db.Prepare(`SELECT match_id, id, "index", gem_captures
		FROM match_player_round WHERE match_id` + selected + ` ORDER BY match_id DESC, id DESC, "index" DESC`); err != nil {
		return err
	}

	if queryMatchTeamRoundStmt, err = db.Prepare(`SELECT match_id, team, "index", gem_captures
		FROM match_team_round WHERE match_id` + selected + ` ORDER BY match_id DESC, team DESC, "index" DESC`); err != nil {
		return err
	}

	if execInsertMatchStmt, err = db.Prepare("INSERT INTO match (start, end, game_mode, official_identity_subject, official_identity_fingerprint, boss) VALUES (?, ?, ?, ?, ?, ?) RETURNING id, recorded"); err != nil {
		return err
	}

	if execUpdateMatchReplayStmt, err = db.Prepare("UPDATE match SET replay_url = ? WHERE id = ? AND replay_url IS NULL"); err != nil {
		return err
	}

	if execInsertMatchPlayerStmt, err = db.Prepare("INSERT INTO match_player (match_id, id, name, team, reward, kills, deaths, winner, boss_damage) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)"); err != nil {
		return err
	}

	if execInsertMatchPlayerStatStmt, err = db.Prepare("INSERT INTO match_player_stat (match_id, id, key, value) VALUES (?, ?, ?, ?)"); err != nil {
		return err
	}

	if execInsertMatchPlayerItemStatStmt, err = db.Prepare("INSERT INTO match_player_item_stat (match_id, id, key, item, value) VALUES (?, ?, ?, ?, ?)"); err != nil {
		return err
	}

	if execInsertMatchTeamStmt, err = db.Prepare("INSERT INTO match_team (match_id, team, points, boss_damage) VALUES (?, ?, ?, ?)"); err != nil {
		return err
	}

	if execInsertMatchTeamBossStmt, err = db.Prepare("INSERT INTO match_team_boss (match_id, team, id, first_blood) VALUES (?, ?, ?, ?)"); err != nil {
		return err
	}

	if execInsertMatchMetricStmt, err = db.Prepare("INSERT INTO match_metric (match_id, key, value) VALUES (?, ?, ?)"); err != nil {
		return err
	}

	if execInsertMatchPlayerRoundStmt, err = db.Prepare("INSERT INTO match_player_round (match_id, id, \"index\", gem_captures) VALUES (?, ?, ?, ?)"); err != nil {
		return err
	}

	if execInsertMatchTeamRoundStmt, err = db.Prepare("INSERT INTO match_team_round (match_id, team, \"index\", gem_captures) VALUES (?, ?, ?, ?)"); err != nil {
		return err
	}

	if execIncreaseGemsStmt, err = db.Prepare("UPDATE profile SET gems = gems + ? WHERE id = ?;"); err != nil {
		return err
	}

	if execProfileUpsertChar, err = db.Prepare("INSERT INTO profile (id, gender, clothing_style, hair_style, hair_color, skin_color, eye_color, shirt_color, under_shirt_color, pants_color, shoe_color) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11) ON CONFLICT(id) DO UPDATE SET gender = ?2, clothing_style = ?3, hair_style = ?4, hair_color = ?5, skin_color = ?6, eye_color = ?7, shirt_color = ?8, under_shirt_color = ?9, pants_color = ?10, shoe_color = ?11 WHERE id = ?1;"); err != nil {
		return err
	}

	if queryAchievementDefsStmt, err = db.Prepare("SELECT name, target, reward FROM achievement_def WHERE game_mode = ?"); err != nil {
		return err
	}

	if queryAchievementDefStmt, err = db.Prepare("SELECT target, reward, no_ext_mut FROM achievement_def WHERE name = ? AND game_mode = ?"); err != nil {
		return err
	}

	if queryAchievementClaimedStmt, err = db.Prepare("SELECT COUNT() FROM achievement WHERE name = ? AND game_mode = ? AND id = ? AND claimed IS NOT NULL and claimed_at IS NOT NULL"); err != nil {
		return err
	}

	if queryAchievementsStmt, err = db.Prepare("SELECT name, progress, claimed, claimed_at FROM achievement WHERE game_mode = ? AND id = ?"); err != nil {
		return err
	}

	if queryAchievementStmt, err = db.Prepare("SELECT progress, claimed, claimed_at FROM achievement WHERE name = ? AND game_mode = ? AND id = ?"); err != nil {
		return err
	}

	if execAchievementProgressStmt, err = db.Prepare("INSERT INTO achievement (name, game_mode, id, progress) VALUES (?, ?, ?, ?) ON CONFLICT(name, game_mode, id) DO UPDATE SET progress=? WHERE claimed IS NULL AND claimed_at IS NULL"); err != nil {
		return err
	}

	if execAchievementClaimStmt, err = db.Prepare("UPDATE achievement SET claimed=?, claimed_at=unixepoch() WHERE name=? AND game_mode=? AND id=? AND progress=? AND claimed_at IS NULL AND claimed IS NULL RETURNING claimed_at, progress"); err != nil {
		return err
	}

	// Count the same matches and distinct Steam IDs as the two public lists.
	if queryStatsSummaryStmt, err = db.Prepare(`SELECT m.game_mode, COUNT(DISTINCT m.id), COUNT(DISTINCT p.id)
		FROM match AS m LEFT JOIN match_player AS p ON p.match_id = m.id
		GROUP BY m.game_mode`); err != nil {
		return err
	}

	// Restrict by match ID first so SQLite can use the match_id-leading
	// primary keys instead of scanning all player stats for a small mode.
	const inMode = ` IN (SELECT id FROM match WHERE game_mode = ?1 OR ?1 IS NULL)`
	if queryMatchAggregatePlayerStmt, err = db.Prepare(`SELECT p.id, p.name, SUM(p.kills), SUM(p.deaths), SUM(p.winner), COUNT(*),
			COALESCE(SUM(t.points), 0)
		FROM match_player p JOIN match m ON p.match_id = m.id
		LEFT JOIN match_team t ON m.game_mode = 'pvpa' AND p.match_id = t.match_id AND p.team = t.team
		WHERE m.id` + inMode + `
		GROUP BY p.id ORDER BY SUM(p.winner) DESC, SUM(p.kills) DESC, MAX(m.start)`); err != nil {
		return err
	}

	if queryMatchAggregatePlayerStatStmt, err = db.Prepare(`SELECT s.id, s.key, SUM(s.value)
		FROM match_player_stat s WHERE s.match_id` + inMode + `
		GROUP BY s.id, s.key`); err != nil {
		return err
	}

	const items = `SELECT s.id, s.key, s.item, SUM(s.value)
		FROM match_player_item_stat s WHERE s.match_id` + inMode
	const byItem = ` GROUP BY s.id, s.key, s.item`
	if queryMatchAggregatePlayerItemStatStmt, err = db.Prepare(items + byItem); err != nil {
		return err
	}
	if queryMatchAggregateOnePlayerItemStatStmt, err = db.Prepare(items + " AND s.id = ?2" + byItem); err != nil {
		return err
	}

	if queryOfficialStmt, err = db.Prepare("SELECT name FROM official WHERE key = ?"); err != nil {
		return err
	}

	var name string
	if err = db.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name='gem';").Scan(&name); err == nil {
		if execMoveLegacyGemsStmt, err = db.Prepare("UPDATE profile AS p SET gems = p.gems + legacy.count FROM gem AS legacy WHERE p.id = legacy.id AND p.id = ?;"); err != nil {
			return err
		}

		if deleteLegacyGemsStmt, err = db.Prepare("DELETE FROM gem WHERE id = ?;"); err != nil {
			return err
		}
	} else if err != sql.ErrNoRows {
		return err
	}

	return nil
}

func closeStatements() {
	invalidateStatsSummary()
	queryMatchAggregateOnePlayerItemStatStmt.Close()
	queryMatchAggregatePlayerItemStatStmt.Close()
	queryMatchAggregatePlayerStatStmt.Close()
	queryMatchAggregatePlayerStmt.Close()
	queryStatsSummaryStmt.Close()
	execAchievementClaimStmt.Close()
	execAchievementProgressStmt.Close()
	queryAchievementStmt.Close()
	queryAchievementsStmt.Close()
	queryAchievementClaimedStmt.Close()
	queryAchievementDefStmt.Close()
	queryAchievementDefsStmt.Close()
	execProfileUpsertChar.Close()
	execIncreaseGemsStmt.Close()
	execInsertMatchTeamRoundStmt.Close()
	execInsertMatchPlayerRoundStmt.Close()
	execInsertMatchMetricStmt.Close()
	execInsertMatchTeamBossStmt.Close()
	execInsertMatchTeamStmt.Close()
	execInsertMatchPlayerItemStatStmt.Close()
	execInsertMatchPlayerStatStmt.Close()
	execInsertMatchPlayerStmt.Close()
	execUpdateMatchReplayStmt.Close()
	execInsertMatchStmt.Close()

	queryMatchTeamRoundStmt.Close()
	queryMatchPlayerRoundStmt.Close()
	queryMatchTeamBossStmt.Close()
	queryMatchTeamStmt.Close()
	queryMatchPlayerStmt.Close()
	queryMatchStmt.Close()
	queryMatchLogStmt.Close()

	execInsertItemStmt.Close()
	execReduceGemsStmt.Close()
	execEquipStmt.Close()
	queryAccoladeStmt.Close()
	queryAccoladesStmt.Close()
	queryInventoryItemCountStmt.Close()
	queryInventoryStmt.Close()
	queryEquipmentStmt.Close()
	queryProductStmt.Close()
	queryProductsStmt.Close()
	queryProfileStmt.Close()

	if execMoveLegacyGemsStmt != nil {
		execMoveLegacyGemsStmt.Close()
		execMoveLegacyGemsStmt = nil
	}

	if deleteLegacyGemsStmt != nil {
		deleteLegacyGemsStmt.Close()
		deleteLegacyGemsStmt = nil
	}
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
