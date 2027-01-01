package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func officialAuthTestDatabase(t *testing.T) *sql.DB {
	t.Helper()
	conn, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "official-auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	oldDB, oldQuery := db, queryOfficialStmt
	db = conn
	var query *sql.Stmt
	t.Cleanup(func() {
		if query != nil {
			query.Close()
		}
		conn.Close()
		db, queryOfficialStmt = oldDB, oldQuery
	})
	if _, err := conn.Exec(`CREATE TABLE official (name TEXT NOT NULL, key TEXT NOT NULL);
		INSERT INTO official (name, key) VALUES ('Test official server', 'fabricated-test-key')`); err != nil {
		t.Fatal(err)
	}
	query, err = conn.Prepare("SELECT name FROM official WHERE key = ?")
	if err != nil {
		t.Fatal(err)
	}
	queryOfficialStmt = query
	return conn
}

func TestOfficialAuthReleasesConnectionBeforeHandler(t *testing.T) {
	conn := officialAuthTestDatabase(t)
	router := gin.New()
	called := false
	var handlerErr error
	var identity OfficialIdentity
	router.POST("/match/v1", officialAuthHandler, func(c *gin.Context) {
		called = true
		identity = c.MustGet("official").(OfficialIdentity)
		ctx, cancel := context.WithTimeout(c.Request.Context(), time.Second)
		defer cancel()
		var tx *sql.Tx
		tx, handlerErr = conn.BeginTx(ctx, nil)
		if handlerErr != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		defer tx.Rollback()
		c.Status(http.StatusNoContent)
	})
	request := httptest.NewRequest(http.MethodPost, "/match/v1", nil)
	request.Header.Set("Authorization", "Bearer fabricated-test-key")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if !called {
		t.Fatal("authenticated request did not reach the downstream handler")
	}
	if handlerErr != nil {
		t.Fatalf("downstream transaction could not acquire the sole database connection: %v", handlerErr)
	}
	if response.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusNoContent)
	}
	want := fmt.Sprintf("%x", sha256.Sum256([]byte("fabricated-test-key")))
	if identity.Subject != "Test official server" || identity.Fingerprint != want {
		t.Fatal("downstream identity should contain the official name and SHA-256 fingerprint")
	}
}

func TestOfficialAuthRejectsInvalidCredentials(t *testing.T) {
	officialAuthTestDatabase(t)
	for _, header := range []string{"", "Basic fabricated-test-key", "Bearer unknown-test-key", "Bearer " + officialFingerprint("fabricated-test-key")} {
		called := false
		router := gin.New()
		router.POST("/match/v1", officialAuthHandler, func(c *gin.Context) {
			called = true
			c.Status(http.StatusNoContent)
		})
		request := httptest.NewRequest(http.MethodPost, "/match/v1", nil)
		if header != "" {
			request.Header.Set("Authorization", header)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want %d", response.Code, http.StatusUnauthorized)
		}
		if called {
			t.Fatal("unauthorized request reached the downstream handler")
		}
	}
}

func TestMatchOwnerMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owners.db")
	legacy, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	arenasTestExec(t, legacy, dbSchema)
	const key = "fixture-host-key"
	// A retired key happens to be the new fingerprint of the active key.
	retired := officialFingerprint(key)
	arenasTestExec(t, legacy, "INSERT INTO official(name, key) VALUES ('Host', ?)", key)
	arenasTestExec(t, legacy, `INSERT INTO match(id, start, end, game_mode, official_identity_subject, official_identity_fingerprint)
		VALUES (1, 1, 2, 'pvpa', 'Host', ?), (2, 3, 4, 'pvpa', 'Former host', ?)`, key, retired)
	arenasTestExec(t, legacy, `CREATE TRIGGER reject_update BEFORE UPDATE ON match
		WHEN OLD.id = 2 BEGIN SELECT RAISE(FAIL, 'fixture'); END`)
	if conn, err := openDatabase(path); err == nil {
		conn.Close()
		t.Fatal("migration failure should prevent startup")
	}
	arenasTestExec(t, legacy, "DROP TRIGGER reject_update")
	legacy.Close()

	for _, step := range []string{"upgrade", "reopen"} {
		t.Run(step, func(t *testing.T) {
			openStatementTestDB(t, path)
			if step == "upgrade" {
				router := gin.New()
				router.POST("/match/:v", requireVersionHandler, officialAuthHandler, recordMatchHandler)
				const report = `{"start":"2026-01-01T10:00:00Z","end":"2026-01-01T10:10:00Z","gameMode":"duels",
					"players":{"1":{}},"teams":[null],"metrics":{"key":"value"}}`
				req := httptest.NewRequest(http.MethodPost, "/match/v1", strings.NewReader(report))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+key)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), key) || strings.Contains(rec.Body.String(), officialFingerprint(key)) {
					t.Fatalf("expected a successful match report without owner credentials, got status %d", rec.Code)
				}
			}
			for i, owner := range []string{key, retired, key} {
				var got string
				if err := db.QueryRow("SELECT official_identity_fingerprint FROM match WHERE id = ?", i+1).Scan(&got); err != nil {
					t.Fatal(err)
				}
				if got != officialFingerprint(owner) {
					t.Fatalf("expected exactly one fingerprint conversion for match %d", i+1)
				}
			}
		})
	}
}
