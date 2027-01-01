package main

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

const recoveryBackup = `{"start":"2026-01-01T10:00:00Z","end":"2026-01-01T10:03:00Z","gameMode":"pvpa",
"players":{"42":{"name":"A","team":1,"reward":3}},"metrics":{"assists_tracked":"true"},"teams":[null,{}]}`

func TestMatchHostRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rotation.db")
	router := gin.New()
	router.POST("/match/:v", requireVersionHandler, officialAuthHandler, recordMatchHandler)
	router.PUT("/match-logs/v2/:id", officialAuthHandler, matchLogUploadHandler)
	post := func(t *testing.T, key, report string, status int, id int64) {
		t.Helper()
		req := httptest.NewRequest("POST", "/match/v1", strings.NewReader(report))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		r := httptest.NewRecorder()
		router.ServeHTTP(r, req)
		var row struct{ ID int64 }
		if r.Code != status || id != 0 && (json.Unmarshal(r.Body.Bytes(), &row) != nil || row.ID != id) {
			t.Fatalf("got %d %s, expected %d and id %d", r.Code, r.Body, status, id)
		}
	}
	logAccess := func(t *testing.T, key string, want int) {
		t.Helper()
		// The owner reaches body validation, foreign hosts are rejected first.
		req := httptest.NewRequest("PUT", "/match-logs/v2/1", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "text/plain")
		r := httptest.NewRecorder()
		router.ServeHTTP(r, req)
		if r.Code != want {
			t.Fatalf("%s log status %d, want %d", key, r.Code, want)
		}
	}
	report := strings.Replace(recoveryBackup, `"assists_tracked":"true"`, `"match_token":"fixture"`, 1)
	t.Run("previous receipts", func(t *testing.T) {
		openStatementTestDB(t, path)
		arenasTestExec(t, db, "INSERT INTO official VALUES ('Host','old'),('Host','other')")
		post(t, "old", report, 201, 1)
		// Reproduce a database with SHA-256 owners and receipts but no host IDs.
		arenasTestExec(t, db, `DELETE FROM schema_migration WHERE name = 'match-origin';
			DROP TABLE match_origin; DROP VIEW official;
			CREATE TABLE official (name TEXT NOT NULL, key TEXT NOT NULL);
			INSERT INTO official SELECT name, key FROM official_host;
			DROP TABLE official_host`)
	})
	t.Run("upgrade and rotate", func(t *testing.T) {
		openStatementTestDB(t, path)
		arenasTestExec(t, db, "UPDATE official SET key='new' WHERE key='old'")
		post(t, "old", report, 401, 0)
		post(t, "new", report, 200, 1)
		post(t, "new", strings.Replace(report, `"reward":3`, `"reward":4`, 1), 409, 0)
		logAccess(t, "new", 400)
		logAccess(t, "other", 403)
		var gems int
		if err := db.QueryRow("SELECT gems FROM pending_gems WHERE id = '42'").Scan(&gems); err != nil || gems != 3 {
			t.Fatalf("expected one reward, got %d: %v", gems, err)
		}
		post(t, "other", report, 201, 2)
		post(t, "new", strings.Replace(report, "pvpa", "duels", 1), 201, 3)
	})
	t.Run("reopen and replace", func(t *testing.T) {
		openStatementTestDB(t, path)
		arenasTestExec(t, db, "UPDATE official SET key='latest' WHERE key='new'")
		post(t, "latest", report, 200, 1)
		post(t, "other", report, 200, 2)
		arenasTestExec(t, db, "DELETE FROM official WHERE key='latest'; VACUUM; INSERT INTO official VALUES ('Host','replacement')")
		logAccess(t, "replacement", 403)
		logAccess(t, "other", 403)
		post(t, "other", report, 200, 2)
		post(t, "replacement", report, 201, 4)
	})
}

func TestAdventureBackupRecovery(t *testing.T) {
	conn := arenasTestDB(t)
	arenasTestExec(t, conn, "INSERT INTO official VALUES ('Host','key')")
	host := OfficialIdentity{Subject: "Host", Fingerprint: officialFingerprint("key"), HostID: 1}
	var backup Match
	if err := json.Unmarshal([]byte(recoveryBackup), &backup); err != nil {
		t.Fatal(err)
	}
	first, created, err := recordMatch(backup, host)
	if err != nil || !created || first.mapReplayToken != "" {
		t.Fatal("backup", first, err)
	}
	var full Match
	body := strings.TrimSuffix(recoveryBackup, "}") + `,"mapReplayToken":"` + sampleReplayToken + `","diagnostics":` + diagnosticsFixtureSummary + `}`
	if err := json.Unmarshal([]byte(body), &full); err != nil || len(full.diagnostics) == 0 {
		t.Fatal("report", err)
	}
	arenasTestExec(t, conn, `CREATE TRIGGER reject_diagnostics BEFORE INSERT ON match_metric
		WHEN NEW.key = 'diagnostics' BEGIN SELECT RAISE(ABORT, 'fixture'); END`)
	if _, _, err := recordMatch(full, host); err == nil {
		t.Fatal("missing transaction failure")
	}
	arenasTestExec(t, conn, "DROP TRIGGER reject_diagnostics")
	saved, created, err := recordMatch(full, host)
	if err != nil || created || saved.ID != first.ID || saved.mapReplayToken != sampleReplayToken {
		t.Fatal("late map was not scheduled", saved, err)
	}
	changed := full
	changed.diagnostics = []byte(`{"hardware":{"42":{"cpu":"replacement"}}}`)
	if retry, created, err := recordMatch(changed, host); err != nil || created || retry.mapReplayToken != "" {
		t.Fatal("duplicate map", retry, err)
	}
	changed.mapReplayToken = "11111111111111111111111111111111"
	if _, _, err := recordMatch(changed, host); !errors.Is(err, errMatchConflict) {
		t.Fatal("changed map token", err)
	}
	// Report and recording tokens can be distinct, but cannot take over
	// a recording already associated with another result.
	changed.Metrics = map[string]string{"match_token": "separate-report-id"}
	changed.mapReplayToken = sampleReplayToken
	if _, _, err := recordMatch(changed, host); !errors.Is(err, errMatchConflict) {
		t.Fatal("reused map token", err)
	}
	changed.GameMode = "duels"
	if _, _, err := recordMatch(changed, host); !errors.Is(err, errMatchConflict) {
		t.Fatal("reused map token across modes", err)
	}
	if retry, created, err := recordMatch(backup, host); err != nil || created || retry.ID != saved.ID {
		t.Fatal("legacy retry", retry, err)
	}
	var diagnostics string
	var gems int
	if err := conn.QueryRow(`SELECT value, gems FROM match_metric, pending_gems
		WHERE match_id = ? AND key = 'diagnostics' AND id = '42'`, first.ID).Scan(&diagnostics, &gems); err != nil ||
		diagnostics != string(full.diagnostics) || gems != 3 {
		t.Fatal("replaced private data or repeated reward", diagnostics, gems, err)
	}
}
