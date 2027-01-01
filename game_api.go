package main

import (
	"fmt"
	"net/http"
	"regexp"

	"github.com/gin-gonic/gin"
)

// Activity events, server log runs and map recordings use the same GUID format.
var pylonGUID = regexp.MustCompile("^[0-9a-f]{32}$")

type ErrorBody struct {
	ErrorText string `json:"errorText" binding:"required"`
}

func abortStatusError(c *gin.Context, httpCode int, err error) {
	c.AbortWithStatusJSON(httpCode, ErrorBody{ErrorText: err.Error()})
}

func checkVersionOne(c *gin.Context) bool {
	if c.GetUint32("version") == 1 {
		return true
	}
	abortStatusError(c, http.StatusBadRequest, ErrVersion)
	return false
}

func steamPlayer(c *gin.Context) (any, bool) {
	id, ok := c.Get("id")
	if !ok {
		abortStatusError(c, http.StatusUnauthorized, ErrNoSteamAuth)
	}
	return id, ok
}

func abortDatabase(c *gin.Context, err error) {
	c.Error(fmt.Errorf("%w: %w", ErrDatabase, err))
	abortStatusError(c, http.StatusInternalServerError, ErrDatabase)
}

// Preserve the detailed error text returned by older game endpoints.
func abortDatabaseDetail(c *gin.Context, err error) {
	err = fmt.Errorf("%w: %w", ErrDatabase, err)
	c.Error(err)
	abortStatusError(c, http.StatusInternalServerError, err)
}
