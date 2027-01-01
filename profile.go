package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

type Appearance struct {
	Gender          *uint32 `json:"gender" binding:"required"`
	ClothingStyle   *uint32 `json:"clothingStyle" binding:"required"`
	HairStyle       *uint32 `json:"hairStyle" binding:"required"`
	HairColor       *uint32 `json:"hairColor" binding:"required"`
	SkinColor       *uint32 `json:"skinColor" binding:"required"`
	EyeColor        *uint32 `json:"eyeColor" binding:"required"`
	ShirtColor      *uint32 `json:"shirtColor" binding:"required"`
	UnderShirtColor *uint32 `json:"underShirtColor" binding:"required"`
	PantsColor      *uint32 `json:"pantsColor" binding:"required"`
	ShoeColor       *uint32 `json:"shoeColor" binding:"required"`
}

func getProfileHandler(c *gin.Context) {
	type requestQuery struct {
		ID uint64 `form:"id" binding:"required"`
	}
	var query requestQuery

	if err := c.ShouldBindQuery(&query); err != nil {
		abortStatusError(c, http.StatusBadRequest, fmt.Errorf("%w: %w", ErrMalformedQuery, err))
		return
	}

	id := query.ID

	type responseBody struct {
		ID        uint64            `json:"id,string"`
		Gems      int64             `json:"gems"`
		Character Appearance        `json:"character"`
		Equipment map[string]string `json:"equipment"`
	}
	profile := responseBody{
		ID: id,
	}

	tx, err := db.Begin()
	if err != nil {
		abortDatabase(c, err)
		return
	}
	defer tx.Rollback()

	character := &profile.Character
	err = tx.Stmt(queryProfileStmt).QueryRow(id).Scan(
		&profile.Gems, &character.Gender, &character.ClothingStyle, &character.HairStyle,
		&character.HairColor, &character.SkinColor, &character.EyeColor, &character.ShirtColor,
		&character.UnderShirtColor, &character.PantsColor, &character.ShoeColor,
	)
	if err == sql.ErrNoRows {
		abortStatusError(c, http.StatusNotFound, ErrNoProfile)
		return
	} else if err != nil {
		abortDatabase(c, err)
		return
	}

	profile.Equipment = map[string]string{}
	err = scanRows(tx, queryEquipmentStmt, func(row *sql.Rows) error {
		var prototype, name string
		if err := row.Scan(&prototype, &name); err != nil {
			return err
		}
		profile.Equipment[prototype] = name
		return nil
	}, id)
	if err != nil {
		abortDatabase(c, err)
		return
	}
	c.JSON(http.StatusOK, profile)
}

var ErrItemNotOwned = errors.New("item not owned")

func equipItemHandler(c *gin.Context) {
	id, ok := steamPlayer(c)
	if !ok {
		return
	}

	type requestBody struct {
		// This is a ProductItemRef with a nullable name.
		Prototype string  `json:"prototype" binding:"required"`
		Name      *string `json:"name"`
	}
	var body requestBody
	if err := c.ShouldBindJSON(&body); err != nil {
		abortStatusError(c, http.StatusBadRequest, fmt.Errorf("%w: %w", ErrMalformedBody, err))
		return
	}

	tx, err := db.Begin()
	if err != nil {
		abortDatabase(c, err)
		return
	}
	defer tx.Rollback()

	// A null name clears the slot. For a named item, verify ownership
	// before clearing any other item of this prototype.
	if body.Name != nil {
		var count int
		if err := tx.Stmt(queryInventoryItemCountStmt).QueryRow(body.Prototype, *body.Name, id).Scan(&count); err != nil {
			abortDatabase(c, err)
			return
		}
		if count == 0 {
			abortStatusError(c, http.StatusNotFound, ErrItemNotOwned)
			return
		}
	}
	_, err = tx.Stmt(execEquipStmt).Exec(body.Name, body.Prototype, id)
	if err != nil {
		abortDatabase(c, err)
		return
	}

	if err := tx.Commit(); err != nil {
		abortDatabase(c, err)
		return
	}

	c.Status(http.StatusNoContent)
}

func getInventoryHandler(c *gin.Context) {
	id, ok := steamPlayer(c)
	if !ok {
		return
	}

	tx, err := db.Begin()
	if err != nil {
		abortDatabase(c, err)
		return
	}
	defer tx.Rollback()

	items := []Item{}
	err = scanRows(tx, queryInventoryStmt, func(row *sql.Rows) error {
		var issued int64
		var item Item
		if err := row.Scan(&item.Prototype, &item.Name, &issued, &item.PurchasePrice); err != nil {
			return err
		}
		item.Issued = time.Unix(issued, 0)
		items = append(items, item)
		return nil
	}, id)
	if err != nil {
		abortDatabase(c, err)
		return
	}
	if err := tx.Commit(); err != nil {
		abortDatabase(c, err)
		return
	}

	c.JSON(http.StatusOK, items)
}

// Credit the profile or hold the reward until the first character sync.
// The caller commits this together with the match or achievement claim.
func creditGems(tx *sql.Tx, id any, amount uint32) error {
	if amount == 0 {
		return nil
	}
	result, err := tx.Stmt(execIncreaseGemsStmt).Exec(amount, id)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 0 {
		return err
	}
	_, err = tx.Exec(`INSERT INTO pending_gems(id, gems) VALUES(?, ?)
		ON CONFLICT(id) DO UPDATE SET gems = gems + excluded.gems`, id, amount)
	return err
}

func putCharacterHandler(c *gin.Context) {
	id, ok := steamPlayer(c)
	if !ok {
		return
	}

	var body Appearance
	if err := c.ShouldBindJSON(&body); err != nil {
		abortStatusError(c, http.StatusBadRequest, fmt.Errorf("%w: %w", ErrMalformedBody, err))
		return
	}

	tx, err := db.Begin()
	if err != nil {
		abortDatabase(c, err)
		return
	}
	defer tx.Rollback()

	_, err = tx.Stmt(execProfileUpsertChar).Exec(
		id, body.Gender, body.ClothingStyle, body.HairStyle,
		body.HairColor, body.SkinColor, body.EyeColor, body.ShirtColor,
		body.UnderShirtColor, body.PantsColor, body.ShoeColor,
	)
	if err != nil {
		abortDatabase(c, err)
		return
	}

	if execMoveLegacyGemsStmt != nil && deleteLegacyGemsStmt != nil {
		result, err := tx.Stmt(execMoveLegacyGemsStmt).Exec(id)
		if err != nil {
			abortDatabase(c, err)
			return
		}

		affected, err := result.RowsAffected()
		if err != nil {
			abortDatabase(c, fmt.Errorf("cannot get rows affected: %w", err))
			return
		}

		if affected == 1 {
			_, err = tx.Stmt(deleteLegacyGemsStmt).Exec(id)
			if err != nil {
				abortDatabase(c, err)
				return
			}
		}
	}

	if err := tx.Commit(); err != nil {
		abortDatabase(c, err)
		return
	}

	c.Status(http.StatusNoContent)
}
