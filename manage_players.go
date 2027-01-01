package main

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
)

type managedPlayer struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Gems        *int64 `json:"gems"`
	PendingGems int64  `json:"pendingGems"`
}

// Historical aliases match a search, but always show the latest match name.
// NULL gems distinguishes a missing profile from a real zero balance.
const playerDetails = `SELECT p.id,
	coalesce((SELECT name FROM match_player WHERE id=p.id ORDER BY match_id DESC LIMIT 1), ''),
	profile.gems, coalesce(pending_gems.gems, 0)
	FROM players p LEFT JOIN profile ON profile.id=p.id LEFT JOIN pending_gems ON pending_gems.id=p.id`

// Older releases have no pending balance table. Give these reads an empty
// source on those databases, leaving the game's reward and import paths alone.
func (m manager) playerTables(c *gin.Context) string {
	var pending bool
	if err := m.db.QueryRowContext(c.Request.Context(), `SELECT EXISTS(
		SELECT 1 FROM sqlite_master WHERE type='table' AND name='pending_gems')`).Scan(&pending); err != nil {
		manageDatabaseError(c, err)
		return ""
	}
	if !pending {
		return "WITH pending_gems(id,gems) AS (SELECT NULL,NULL WHERE 0), "
	}
	return "WITH "
}

const playerByID = `players AS (
	SELECT id FROM profile WHERE id=?1
	UNION SELECT id FROM pending_gems WHERE id=?1
	UNION SELECT id FROM match_player WHERE id=?1
) ` + playerDetails

func (m manager) players(c *gin.Context) {
	q, limit := managePage(c)
	if q == nil {
		return
	}
	cursor := q.Get("cursor")
	if cursor != "" && !validPlayerID(cursor) {
		manageError(c, http.StatusBadRequest, "Invalid cursor.")
		return
	}
	tables := m.playerTables(c)
	if tables == "" {
		return
	}
	var rows *sql.Rows
	var err error
	if search := q.Get("q"); validPlayerID(search) {
		// Treat an exact ID as an account, even if another player used it as a name.
		rows, err = m.db.QueryContext(c.Request.Context(), tables+playerByID+" WHERE p.id>?2", search, cursor)
	} else {
		rows, err = m.db.QueryContext(c.Request.Context(), tables+`players AS (
			SELECT id FROM profile WHERE id>?1 AND ?2=''
			UNION SELECT id FROM pending_gems WHERE id>?1 AND ?2=''
			UNION SELECT id FROM match_player WHERE id>?1 AND (?2='' OR instr(lower(name), lower(?2)))
		) `+playerDetails+`
		WHERE length(p.id)=17 AND p.id NOT GLOB '*[^0-9]*'
			AND p.id BETWEEN '76561197960265729' AND '76561202255233023'
		ORDER BY p.id LIMIT ?3`, cursor, search, limit+1)
	}
	if err != nil {
		manageDatabaseError(c, err)
		return
	}
	defer rows.Close()
	players := make([]managedPlayer, 0, limit)
	nextCursor := ""
	for rows.Next() {
		if len(players) == limit {
			nextCursor = players[limit-1].ID
			continue
		}
		var player managedPlayer
		if err := rows.Scan(&player.ID, &player.Name, &player.Gems, &player.PendingGems); err != nil {
			manageDatabaseError(c, err)
			return
		}
		players = append(players, player)
	}
	if err := rows.Err(); err != nil {
		manageDatabaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"players": players, "nextCursor": nextCursor})
}

func (m manager) player(c *gin.Context) {
	id := c.Param("id")
	if !validPlayerID(id) {
		manageError(c, http.StatusBadRequest, "Invalid Steam ID.")
		return
	}
	tables := m.playerTables(c)
	if tables == "" {
		return
	}
	var p managedPlayer
	err := m.db.QueryRowContext(c.Request.Context(), tables+playerByID, id).Scan(&p.ID, &p.Name, &p.Gems, &p.PendingGems)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		manageError(c, http.StatusNotFound, "Player not found.")
	case err != nil:
		manageDatabaseError(c, err)
	default:
		c.JSON(http.StatusOK, p)
	}
}

const maxManagedGems = 99_999_999

func (m manager) adjustGems(c *gin.Context) {
	id := c.Param("id")
	if !validPlayerID(id) {
		manageError(c, http.StatusBadRequest, "Invalid Steam ID.")
		return
	}
	var expected, amount int64
	var method string
	req := readChange(c, map[string]any{"expected": &expected, "amount": &amount, "method": &method})
	if req == nil {
		return
	}
	if req.reason == "" || expected < 0 || expected > maxManagedGems || amount < 0 || amount > maxManagedGems {
		manageError(c, http.StatusBadRequest, "Enter a valid amount and a reason.")
		return
	}
	var next int64
	switch method {
	case "add":
		next = expected + amount
	case "remove":
		next = expected - amount
	case "set":
		next = amount
	default:
		manageError(c, http.StatusBadRequest, "Invalid adjustment method.")
		return
	}
	if next < 0 || next > maxManagedGems || next == expected {
		manageError(c, http.StatusBadRequest, "Invalid balance.")
		return
	}
	ctx := c.Request.Context()
	m.save(c, req, "Gems", id, func(tx *sql.Tx) (any, any, error) {
		var current int64
		if err := tx.QueryRowContext(ctx, "SELECT gems FROM profile WHERE id=?", id).Scan(&current); err != nil {
			return nil, nil, err
		}
		before := gin.H{"gems": current}
		if current != expected {
			return before, nil, errChangeStale
		}
		var updated int64
		err := tx.QueryRowContext(ctx, "UPDATE profile SET gems=? WHERE id=? AND gems=? RETURNING gems", next, id, expected).Scan(&updated)
		return before, gin.H{"gems": updated}, err
	})
}
