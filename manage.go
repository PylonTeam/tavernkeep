package main

import (
	"database/sql"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

type manager struct {
	db        *sql.DB
	deployers string
}

func registerManage(router *gin.Engine, auth *webAuth, deployers string) {
	r := router.Group("/admin/manage", func(c *gin.Context) {
		c.Header("Cache-Control", "private, no-store")
		c.Header("X-Content-Type-Options", "nosniff")
	}, auth.requireAdmin)
	m := manager{db: auth.db, deployers: deployers}
	r.GET("/service", m.service)
	r.GET("/activity", m.activity)
	r.GET("/players", m.players)
	r.GET("/players/:id", m.player)
	r.POST("/players/:id/gems", m.adjustGems)
}

func manageDatabaseError(c *gin.Context, err error) {
	c.Error(err)
	manageError(c, http.StatusInternalServerError, "Database unavailable.")
}

func manageError(c *gin.Context, code int, message string) {
	c.AbortWithStatusJSON(code, gin.H{"error": message})
}

func managePage(c *gin.Context, filters ...string) (url.Values, int) {
	q, err := url.ParseQuery(c.Request.URL.RawQuery)
	limit := 30
	if err == nil && q.Has("limit") {
		limit, err = strconv.Atoi(q.Get("limit"))
	}
	if err != nil || limit < 1 || limit > 100 {
		manageError(c, http.StatusBadRequest, "Invalid page.")
		return nil, 0
	}
	for key, values := range q {
		if len(values) != 1 || !utf8.ValidString(values[0]) || utf8.RuneCountInString(values[0]) > 160 ||
			(key != "limit" && key != "cursor" && key != "q" && !slices.Contains(filters, key)) {
			manageError(c, http.StatusBadRequest, "Invalid filter.")
			return nil, 0
		}
		q.Set(key, strings.TrimSpace(values[0]))
	}
	return q, limit
}
