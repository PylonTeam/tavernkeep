package main

import (
	"database/sql"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
)

// Prototype and Name form a unique reference to an ambiguous/arbitrary definition.
// The backend need not care about the entire definition.
type ProductItemRef struct {
	Prototype string `json:"prototype" binding:"required"`
	Name      string `json:"name" binding:"required"`
}

type Product struct {
	ProductItemRef

	Price       uint32          `json:"price" binding:"required"`
	Accolade    *string         `json:"accolade,omitempty"`
	Achievement *AchievementRef `json:"achievement,omitempty"`
}

// Item represents an owned item.
type Item struct {
	ProductItemRef

	Issued        time.Time `json:"issued" binding:"required"`
	PurchasePrice *uint32   `json:"purchasePrice,omitempty"`
}

func listProductsHandler(c *gin.Context) {
	if !checkVersionOne(c) {
		return
	}

	type requestQuery struct {
		Prototype *string `form:"prototype"`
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

	products := []Product{}
	err = scanRows(tx, queryProductsStmt, func(row *sql.Rows) error {
		var product Product
		var mode, name *string
		if err := row.Scan(&product.Prototype, &product.Name, &product.Price, &product.Accolade, &mode, &name); err != nil {
			return err
		}
		if mode != nil && name != nil {
			product.Achievement = &AchievementRef{Name: *name, GameMode: *mode}
		}
		products = append(products, product)
		return nil
	}, query.Prototype)
	if err != nil {
		abortDatabaseDetail(c, err)
		return
	}
	if err := tx.Commit(); err != nil {
		abortDatabaseDetail(c, err)
		return
	}

	c.JSON(http.StatusOK, products)
}

func purchaseProductHandler(c *gin.Context) {
	if !checkVersionOne(c) {
		return
	}

	id, ok := steamPlayer(c)
	if !ok {
		return
	}

	type requestBody struct {
		ProductItemRef
	}
	var body requestBody
	if err := c.ShouldBindJSON(&body); err != nil {
		abortStatusError(c, http.StatusBadRequest, fmt.Errorf("%w: %w", ErrMalformedBody, err))
		return
	}

	item := Item{ProductItemRef: body.ProductItemRef}

	tx, err := db.Begin()
	if err != nil {
		abortDatabaseDetail(c, err)
		return
	}
	defer tx.Rollback()

	var count int
	err = tx.Stmt(queryInventoryItemCountStmt).QueryRow(item.Prototype, item.Name, id).Scan(&count)
	if err != nil {
		abortDatabaseDetail(c, err)
		return
	}

	if count > 0 {
		abortStatusError(c, http.StatusConflict, ErrProductAlreadyOwned)
		return
	}

	var accolade, achievementMode, achievementName *string
	err = tx.Stmt(queryProductStmt).QueryRow(item.Prototype, item.Name).Scan(&item.PurchasePrice, &accolade, &achievementMode, &achievementName)

	if err == sql.ErrNoRows {
		abortStatusError(c, http.StatusNotFound, ErrProductDoesNotExist)
		return
	} else if err != nil {
		abortDatabaseDetail(c, err)
		return
	}

	if accolade != nil {
		var count int
		if err = tx.Stmt(queryAccoladeStmt).QueryRow(*accolade, id).Scan(&count); err != nil {
			abortDatabaseDetail(c, err)
			return
		}

		if count <= 0 {
			abortStatusError(c, http.StatusForbidden, ErrProductRequiresAccolade)
			return
		}
	}

	if achievementName != nil && achievementMode != nil {
		var count int
		if err = tx.Stmt(queryAchievementClaimedStmt).QueryRow(achievementName, achievementMode, id).Scan(&count); err != nil {
			abortDatabaseDetail(c, err)
			return
		}

		if count <= 0 {
			abortStatusError(c, http.StatusForbidden, ErrProductRequiresAchievement)
			return
		}
	}

	if *item.PurchasePrice > 0 {
		result, err := tx.Stmt(execReduceGemsStmt).Exec(item.PurchasePrice, id)
		if err != nil {
			abortDatabaseDetail(c, err)
			return
		}

		affected, err := result.RowsAffected()
		if err != nil {
			abortDatabaseDetail(c, fmt.Errorf("cannot get rows affected: %w", err))
			return
		}

		if affected == 0 {
			abortStatusError(c, http.StatusForbidden, ErrProductCannotAfford)
			return
		}
	}

	var issued int64
	if err := tx.Stmt(execInsertItemStmt).QueryRow(item.Prototype, item.Name, id, item.PurchasePrice, accolade).Scan(&issued); err != nil {
		abortDatabaseDetail(c, err)
		return
	}

	item.Issued = time.Unix(issued, 0)

	if err := tx.Commit(); err != nil {
		abortDatabaseDetail(c, err)
		return
	}

	c.JSON(http.StatusCreated, item)
}
