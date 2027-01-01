package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
)

type PlayerStats struct {
	Kills           uint32                      `json:"kills" binding:"required"`
	Deaths          uint32                      `json:"deaths" binding:"required"`
	Wins            uint32                      `json:"wins" binding:"required"`
	Games           uint32                      `json:"games" binding:"required"`
	TeamPointsTotal uint32                      `json:"teamPointsTotal,omitempty"`
	Stats           map[string]uint32           `json:"stats" binding:"required"`
	ItemStats       map[string]map[int32]uint32 `json:"itemStats" binding:"required"`
}

type LeaderboardEntry struct {
	ID        uint64      `json:"id,string" binding:"required"`
	Name      *string     `json:"name"`
	AvatarURL string      `json:"avatarUrl,omitempty"`
	Stats     PlayerStats `json:"stats" binding:"required"`
}

type leaderboardQuery struct {
	GameMode *string `form:"gameMode"`
	Compact  bool    `form:"compact"`
	ItemsFor *uint64 `form:"itemsFor"`
}

func calcLeaderboardHandler(c *gin.Context) {
	if c.GetUint32("version") != 1 {
		abortStatusError(c, http.StatusBadRequest, ErrVersion)
		return
	}
	var q leaderboardQuery
	if err := c.ShouldBindQuery(&q); err != nil {
		abortStatusError(c, http.StatusBadRequest, fmt.Errorf("%w: %w", ErrMalformedQuery, err))
		return
	}
	if q.ItemsFor != nil && (q.Compact || *q.ItemsFor == 0) {
		abortStatusError(c, http.StatusBadRequest, fmt.Errorf("%w: itemsFor requires one positive player ID without compact", ErrMalformedQuery))
		return
	}
	all, err := loadLeaderboard(c.Request.Context(), q)
	if err != nil {
		c.Error(fmt.Errorf("%w: %w", ErrDatabase, err))
		abortStatusError(c, http.StatusInternalServerError, ErrDatabase)
		return
	}
	c.JSON(http.StatusOK, all)
}

func loadLeaderboard(ctx context.Context, q leaderboardQuery) ([]LeaderboardEntry, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// Keep the database ranking order. Subsequent grouped reads only add
	// details, so item filtering can never reorder players.
	all := []LeaderboardEntry{}
	byID := make(map[uint64]int)
	err = scanRows(tx, queryMatchAggregatePlayerStmt, func(row *sql.Rows) error {
		var player LeaderboardEntry
		stats := &player.Stats
		if err := row.Scan(&player.ID, &player.Name, &stats.Kills, &stats.Deaths, &stats.Wins, &stats.Games, &stats.TeamPointsTotal); err != nil {
			return err
		}
		player.AvatarURL = steamAvatars.lookup(player.ID)
		stats.Stats = map[string]uint32{}
		stats.ItemStats = map[string]map[int32]uint32{}
		byID[player.ID] = len(all)
		all = append(all, player)
		return nil
	}, q.GameMode)
	if err != nil || len(all) == 0 {
		return all, err
	}

	err = scanRows(tx, queryMatchAggregatePlayerStatStmt, func(row *sql.Rows) error {
		var id uint64
		var key string
		var value uint32
		if err := row.Scan(&id, &key, &value); err != nil {
			return err
		}
		if i, ok := byID[id]; ok {
			all[i].Stats.Stats[key] = value
		}
		return nil
	}, q.GameMode)
	if err != nil || q.Compact {
		return all, err
	}

	itemStmt := queryMatchAggregatePlayerItemStatStmt
	args := []any{q.GameMode}
	if q.ItemsFor != nil {
		if _, ok := byID[*q.ItemsFor]; !ok {
			return all, nil
		}
		// SQLite stores player IDs as decimal text, including uint64s too
		// large for a signed SQLite integer.
		itemStmt = queryMatchAggregateOnePlayerItemStatStmt
		args = append(args, fmt.Sprint(*q.ItemsFor))
	}
	err = scanRows(tx, itemStmt, func(row *sql.Rows) error {
		var id uint64
		var key string
		var item int32
		var value uint32
		if err := row.Scan(&id, &key, &item, &value); err != nil {
			return err
		}
		if i, ok := byID[id]; ok {
			items := all[i].Stats.ItemStats
			if items[key] == nil {
				items[key] = map[int32]uint32{}
			}
			items[key][item] = value
		}
		return nil
	}, args...)
	return all, err
}
