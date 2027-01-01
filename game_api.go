package main

import (
	"errors"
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

func requireVersionHandler(c *gin.Context) {
	v := c.Param("v")
	switch {
	case v == "v1":
		c.Set("version", uint32(1))
	case v == "v2" && c.Request.Method == http.MethodPost && c.FullPath() == "/match/:v":
		c.Set("version", uint32(2))
	default:
		// Keep the existing 404 for invalid paths and 400 for unsupported
		// versions. A numeric prefix alone never selects a handler.
		var n uint32
		if v == "" {
			abortStatusError(c, http.StatusNotFound, fmt.Errorf("%w: missing", ErrVersion))
		} else if _, err := fmt.Sscanf(v, "v%d", &n); err != nil {
			abortStatusError(c, http.StatusNotFound, fmt.Errorf("%w: unscanned", ErrVersion))
		} else if n == 0 {
			abortStatusError(c, http.StatusNotFound, fmt.Errorf("%w: invalid", ErrVersion))
		} else {
			abortStatusError(c, http.StatusBadRequest, ErrVersion)
		}
		return
	}
	c.Next()
}

func steamPlayer(c *gin.Context) (any, bool) {
	id, ok := c.Get("id")
	if !ok {
		abortStatusError(c, http.StatusUnauthorized, ErrNoSteamAuth)
	}
	return id, ok
}

// Keep the cause for Gin and Sentry, but never send SQL details to a client.
func abortDatabase(c *gin.Context, err error) {
	if !errors.Is(err, ErrDatabase) {
		err = fmt.Errorf("%w: %w", ErrDatabase, err)
	}
	c.Error(err)
	abortStatusError(c, http.StatusInternalServerError, ErrDatabase)
}
