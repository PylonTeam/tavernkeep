pragma journal_mode = WAL;
pragma busy_timeout = 5000;
pragma synchronous = normal;
pragma mmap_size = 30000000000;

CREATE TABLE IF NOT EXISTS schema_migration (
    name TEXT PRIMARY KEY NOT NULL
);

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

-- Exact source revisions used for a server build, including dependencies.
CREATE TABLE IF NOT EXISTS mod_build_pins (
    hash TEXT PRIMARY KEY NOT NULL,
    pins TEXT NOT NULL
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

-- A player can finish a match or claim a reward before their first
-- character sync. Move the balance with that insert in the same transaction.
CREATE TABLE IF NOT EXISTS pending_gems (
    id TEXT PRIMARY KEY NOT NULL,
    gems INTEGER NOT NULL CHECK (gems > 0)
);

CREATE TRIGGER IF NOT EXISTS credit_pending_gems AFTER INSERT ON profile
WHEN EXISTS (SELECT 1 FROM pending_gems WHERE id = NEW.id)
BEGIN
    UPDATE profile SET gems = gems + (SELECT gems FROM pending_gems WHERE id = NEW.id)
        WHERE id = NEW.id;
    DELETE FROM pending_gems WHERE id = NEW.id;
END;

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

CREATE TABLE IF NOT EXISTS match_receipt (
    match_id INTEGER PRIMARY KEY REFERENCES match(id) ON DELETE CASCADE,
    digest BLOB NOT NULL,
    token TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_match_receipt_digest ON match_receipt(digest);
CREATE INDEX IF NOT EXISTS idx_match_receipt_token ON match_receipt(token);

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

-- Use an explicit ID so key rotation, VACUUM and logical restores retain
-- ownership. Keep the two-column official interface for existing operators.
CREATE TABLE IF NOT EXISTS official_host (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    key TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_official_key ON official_host(key);
CREATE VIEW IF NOT EXISTS official AS SELECT name, key FROM official_host;
CREATE TRIGGER IF NOT EXISTS official_insert INSTEAD OF INSERT ON official BEGIN
    INSERT INTO official_host(name, key) VALUES (NEW.name, NEW.key);
END;
CREATE TRIGGER IF NOT EXISTS official_update INSTEAD OF UPDATE ON official BEGIN
    UPDATE official_host SET name = NEW.name, key = NEW.key WHERE name = OLD.name AND key = OLD.key;
END;
CREATE TRIGGER IF NOT EXISTS official_delete INSTEAD OF DELETE ON official BEGIN
    DELETE FROM official_host WHERE name = OLD.name AND key = OLD.key;
END;

CREATE TABLE IF NOT EXISTS match_origin (
    match_id INTEGER PRIMARY KEY REFERENCES match(id) ON DELETE CASCADE,
    host_id INTEGER NOT NULL,
    map_token TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_match_origin_map ON match_origin(host_id, map_token) WHERE map_token <> '';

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
