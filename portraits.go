package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

// Only the layers needed to draw a head are public. Keep equipment, currency
// and the rest of the game profile out of the website's batch read.
type portrait struct {
	Gender        uint32 `json:"gender"`
	ClothingStyle uint32 `json:"clothingStyle"`
	HairStyle     uint32 `json:"hairStyle"`
	HairColor     uint32 `json:"hairColor"`
	SkinColor     uint32 `json:"skinColor"`
	EyeColor      uint32 `json:"eyeColor"`
}

func validPlayerID(raw string) bool {
	id, err := strconv.ParseUint(raw, 10, 64)
	return len(raw) == 17 && err == nil && id>>32 == 0x01100001 && uint32(id) != 0
}

func portraitsHandler(c *gin.Context) {
	if c.Param("v") != "v1" {
		abortStatusError(c, http.StatusBadRequest, ErrVersion)
		return
	}
	q, err := url.ParseQuery(c.Request.URL.RawQuery)
	ids := strings.SplitN(q.Get("ids"), ",", 101)
	if err != nil || len(q) != 1 || len(q["ids"]) != 1 || len(ids) > 100 {
		abortStatusError(c, http.StatusBadRequest, ErrMalformedQuery)
		return
	}
	args := make([]any, len(ids))
	for i, raw := range ids {
		if !validPlayerID(raw) {
			abortStatusError(c, http.StatusBadRequest, ErrMalformedQuery)
			return
		}
		args[i] = raw
	}
	result, err := readPortraits(c.Request.Context(), args)
	if err != nil {
		c.Error(fmt.Errorf("%w: %w", ErrDatabase, err))
		abortStatusError(c, http.StatusInternalServerError, ErrDatabase)
		return
	}
	c.Header("Cache-Control", "public, max-age=60")
	c.JSON(http.StatusOK, result)
}

func readPortraits(ctx context.Context, args []any) (map[string]portrait, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, gender, clothing_style, hair_style, hair_color, skin_color, eye_color
		FROM profile WHERE id IN (?`+strings.Repeat(",?", len(args)-1)+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]portrait, len(args))
	for rows.Next() {
		var id string
		var p portrait
		if err := rows.Scan(&id, &p.Gender, &p.ClothingStyle, &p.HairStyle, &p.HairColor, &p.SkinColor, &p.EyeColor); err != nil {
			return nil, err
		}
		result[id] = p
	}
	return result, rows.Err()
}
