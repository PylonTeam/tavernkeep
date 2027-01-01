package main

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func openStatementTestDB(t *testing.T, path string) {
	t.Helper()
	conn, err := openDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	old := db
	db = conn
	t.Cleanup(func() {
		closeStatements()
		conn.Close()
		db = old
	})
	if err := prepareStatements(); err != nil {
		t.Fatal(err)
	}
}

func TestFreshDatabase(t *testing.T) {
	openStatementTestDB(t, filepath.Join(t.TempDir(), "fresh.db"))
	if n := db.Stats().MaxOpenConnections; n != 1 {
		t.Fatalf("max connections = %d, want 1", n)
	}
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal mode = %q, err = %v", mode, err)
	}
	if execMoveLegacyGemsStmt != nil || deleteLegacyGemsStmt != nil {
		t.Fatal("unexpected legacy gem statements")
	}
	var count int
	if err := queryInventoryItemCountStmt.QueryRow("hat", "crown", "player").Scan(&count); err != nil || count != 0 {
		t.Fatalf("inventory count = %d, err = %v", count, err)
	}
}

func TestReopenLegacyDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	conn, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(`CREATE TABLE match_map_replay(match_id INTEGER PRIMARY KEY, available_at INTEGER NOT NULL);
		INSERT INTO match_map_replay VALUES(17, 1234);
		CREATE TABLE gem(id TEXT PRIMARY KEY, count INTEGER);
		INSERT INTO gem VALUES('player', 42);`)
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"upgrade", "reopen"} {
		t.Run(step, func(t *testing.T) {
			openStatementTestDB(t, path)
			var parts, available, gems int
			if err := db.QueryRow("SELECT part_count, available_at FROM match_map_replay WHERE match_id = 17").Scan(&parts, &available); err != nil || parts != 1 || available != 1234 {
				t.Fatalf("replay = (%d, %d), err = %v", parts, available, err)
			}
			if execMoveLegacyGemsStmt == nil || deleteLegacyGemsStmt == nil {
				t.Fatal("missing legacy gem statements")
			}
			if err := db.QueryRow("SELECT count FROM gem WHERE id = 'player'").Scan(&gems); err != nil || gems != 42 {
				t.Fatalf("legacy gems = %d, err = %v", gems, err)
			}
		})
	}
}

func TestStatementCleanup(t *testing.T) {
	openStatementTestDB(t, filepath.Join(t.TempDir(), "cleanup.db"))
	stmt := queryOfficialStmt

	// An incompatible legacy table fails after the regular statements prepare.
	if _, err := db.Exec("CREATE TABLE gem(id TEXT PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if err := prepareStatements(); err == nil {
		t.Fatal("invalid legacy table accepted")
	}
	if err := stmt.QueryRow("key").Err(); err == nil {
		t.Fatal("old statement still usable after reinitialization")
	}
	if queryProfileStmt != nil || queryOfficialStmt != nil || execMoveLegacyGemsStmt != nil {
		t.Fatal("failed preparation left statements registered")
	}
	if _, err := db.Exec("ALTER TABLE gem ADD COLUMN count INTEGER"); err != nil {
		t.Fatal(err)
	}
	if err := prepareStatements(); err != nil {
		t.Fatal(err)
	}
}
