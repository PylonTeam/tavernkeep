package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

type AchievementRef struct {
	Name     string `json:"name" binding:"required"`
	GameMode string `json:"gameMode" binding:"required"`
}

type AchievementDef struct {
	Target uint32 `json:"target" binding:"required"`
	Reward uint32 `json:"reward" binding:"required"`
}

type Achievement struct {
	AchievementDef
	Progress  uint32     `json:"progress" binding:"required"`
	ClaimedAt *time.Time `json:"claimedAt,omitempty"`
}

func getAchievementsHandler(c *gin.Context) {
	id, ok := steamPlayer(c)
	if !ok {
		return
	}

	type requestQuery struct {
		GameMode string `form:"gameMode" binding:"required"`
	}
	var query requestQuery
	if err := c.ShouldBindQuery(&query); err != nil {
		abortStatusError(c, http.StatusBadRequest, fmt.Errorf("%w: %w", ErrMalformedQuery, err))
		return
	}

	tx, err := db.Begin()
	if err != nil {
		abortDatabaseDetail(c, err)
		return
	}
	defer tx.Rollback()

	achievements := map[string]Achievement{}
	err = scanRows(tx, queryAchievementDefsStmt, func(row *sql.Rows) error {
		var name string
		var a Achievement
		if err := row.Scan(&name, &a.Target, &a.Reward); err != nil {
			return err
		}
		achievements[name] = a
		return nil
	}, query.GameMode)
	if err != nil {
		abortDatabaseDetail(c, err)
		return
	}

	err = scanRows(tx, queryAchievementsStmt, func(row *sql.Rows) error {
		var name string
		var progress uint32
		var claimed *uint32
		var claimedAt *int64
		if err := row.Scan(&name, &progress, &claimed, &claimedAt); err != nil {
			return err
		}
		a, ok := achievements[name]
		if !ok {
			return nil
		}
		a.Progress = progress
		if claimed != nil {
			a.Reward = *claimed
		}
		if claimedAt != nil {
			at := time.Unix(*claimedAt, 0)
			a.ClaimedAt = &at
		}
		achievements[name] = a
		return nil
	}, query.GameMode, id)
	if err != nil {
		abortDatabaseDetail(c, err)
		return
	}
	if err := tx.Commit(); err != nil {
		abortDatabaseDetail(c, err)
		return
	}

	c.JSON(http.StatusOK, achievements)
}

type achievementProgressContext struct {
	definition, progress, update *sql.Stmt
}

func achievementStatements(tx *sql.Tx) *achievementProgressContext {
	return &achievementProgressContext{
		definition: tx.Stmt(queryAchievementDefStmt),
		progress:   tx.Stmt(queryAchievementStmt),
		update:     tx.Stmt(execAchievementProgressStmt),
	}
}

func progressAchievement(ctx *achievementProgressContext, id uint64, aRef AchievementRef, delta *uint32, external bool) (Achievement, error) {
	if delta != nil && *delta == 0 {
		return Achievement{}, ErrAchievementNoDeltaZero
	}

	a := Achievement{}
	var noExtMut bool

	if err := ctx.definition.QueryRow(aRef.Name, aRef.GameMode).Scan(&a.Target, &a.Reward, &noExtMut); err == sql.ErrNoRows {
		return Achievement{}, ErrAchievementDoesNotExist
	} else if err != nil {
		return Achievement{}, fmt.Errorf("%w: %w", ErrDatabase, err)
	}

	if noExtMut && external {
		return Achievement{}, ErrAchievementNoExtMut
	}

	var claimed *uint32
	var claimedAt *int64
	if err := ctx.progress.QueryRow(aRef.Name, aRef.GameMode, id).Scan(&a.Progress, &claimed, &claimedAt); err != nil && err != sql.ErrNoRows {
		return Achievement{}, fmt.Errorf("%w: %w", ErrDatabase, err)
	}

	if claimed != nil || claimedAt != nil {
		return Achievement{}, ErrAchievementAlreadyClaimed
	}

	initialProgress := a.Progress
	if delta != nil {
		a.Progress = min(a.Target, a.Progress+*delta)
	} else {
		a.Progress = a.Target
	}

	if a.Progress != initialProgress {
		if _, err := ctx.update.Exec(aRef.Name, aRef.GameMode, id, a.Progress, a.Progress); err != nil {
			return Achievement{}, fmt.Errorf("%w: %w", ErrDatabase, err)
		}
	}

	return a, nil
}

func progressAchievementHandler(c *gin.Context) {
	type requestBody struct {
		ID          uint64         `json:"id,string" binding:"required"`
		Achievement AchievementRef `json:"achievement" binding:"required"`
		Delta       *uint32        `json:"delta,omitempty"`
	}

	var b requestBody
	if err := c.ShouldBindJSON(&b); err != nil {
		abortStatusError(c, http.StatusBadRequest, fmt.Errorf("%w: %w", ErrMalformedBody, err))
		return
	}

	tx, err := db.Begin()
	if err != nil {
		abortDatabaseDetail(c, err)
		return
	}
	defer tx.Rollback()

	ctx := achievementStatements(tx)

	a, err := progressAchievement(ctx, b.ID, b.Achievement, b.Delta, true)
	if err != nil {
		var httpCode int

		if errors.Is(err, ErrAchievementDoesNotExist) {
			httpCode = http.StatusNotFound
		} else if errors.Is(err, ErrAchievementNoDeltaZero) || errors.Is(err, ErrAchievementNoExtMut) || errors.Is(err, ErrAchievementAlreadyClaimed) {
			httpCode = http.StatusBadRequest
		} else {
			httpCode = http.StatusInternalServerError
			c.Error(err)
		}

		abortStatusError(c, httpCode, err)
		return
	}

	if err := tx.Commit(); err != nil {
		abortDatabaseDetail(c, err)
		return
	}

	c.JSON(http.StatusOK, a)
}

func claimAchievementHandler(c *gin.Context) {
	id, ok := steamPlayer(c)
	if !ok {
		return
	}

	type requestBody struct {
		AchievementRef
	}
	var b requestBody
	if err := c.ShouldBindJSON(&b); err != nil {
		abortStatusError(c, http.StatusBadRequest, fmt.Errorf("%w: %w", ErrMalformedBody, err))
		return
	}

	tx, err := db.Begin()
	if err != nil {
		abortDatabaseDetail(c, err)
		return
	}
	defer tx.Rollback()

	a := Achievement{}
	var noExtMut bool

	if err := tx.Stmt(queryAchievementDefStmt).QueryRow(b.Name, b.GameMode).Scan(&a.Target, &a.Reward, &noExtMut); err == sql.ErrNoRows {
		abortStatusError(c, http.StatusNotFound, ErrAchievementDoesNotExist)
		return
	} else if err != nil {
		abortDatabaseDetail(c, err)
		return
	}

	var claimedAt int64
	if err = tx.Stmt(execAchievementClaimStmt).QueryRow(a.Reward, b.Name, b.GameMode, id, a.Target).Scan(&claimedAt, &a.Progress); err == sql.ErrNoRows {
		c.Status(http.StatusBadRequest)
		return
	} else if err != nil {
		abortDatabaseDetail(c, err)
		return
	}
	a.ClaimedAt = new(time.Time)
	*a.ClaimedAt = time.Unix(claimedAt, 0)

	if a.Reward > 0 {
		if _, err = tx.Stmt(execIncreaseGemsStmt).Exec(a.Reward, id); err != nil {
			abortDatabaseDetail(c, err)
			return
		}
	}

	if err := tx.Commit(); err != nil {
		abortDatabaseDetail(c, err)
		return
	}

	c.JSON(http.StatusOK, a)
}
