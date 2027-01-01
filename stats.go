package main

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

type modeCounts struct {
	Matches int64 `json:"matches"`
	Players int64 `json:"players"`
}

var summary struct {
	sync.Mutex
	modes   map[string]modeCounts
	expires time.Time
}

// Call only after releasing the write transaction. Refreshing the summary
// can be waiting for SQLite's single connection while holding this lock.
func invalidateStatsSummary() {
	summary.Lock()
	summary.modes = nil
	summary.Unlock()
}

func statsSummaryHandler(c *gin.Context) {
	if c.GetUint32("version") != 1 {
		abortStatusError(c, http.StatusBadRequest, ErrVersion)
		return
	}
	modes, ttl, err := statsSummary(c.Request.Context())
	if err != nil {
		c.Error(fmt.Errorf("%w: %w", ErrDatabase, err))
		abortStatusError(c, http.StatusInternalServerError, ErrDatabase)
		return
	}
	c.Header("Cache-Control", fmt.Sprintf("public, max-age=%d", ttl/time.Second))
	c.JSON(http.StatusOK, gin.H{"modes": modes})
}

func statsSummary(ctx context.Context) (map[string]modeCounts, time.Duration, error) {
	// There is only one summary. Concurrent misses share a single successful
	// refresh and readers retain an immutable snapshot during JSON encoding.
	summary.Lock()
	defer summary.Unlock()
	if ttl := time.Until(summary.expires); summary.modes != nil && ttl > 0 {
		return summary.modes, ttl, nil
	}

	// Include zeroes for tracked modes with no rows. An untracked mode
	// should never be mistaken for an empty leaderboard.
	modes := map[string]modeCounts{"pvpa": {}, "arenas": {}, "duels": {}, "ctg": {}}
	rows, err := queryStatsSummaryStmt.QueryContext(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var mode string
		var counts modeCounts
		if err := rows.Scan(&mode, &counts.Matches, &counts.Players); err != nil {
			return nil, 0, err
		}
		if _, tracked := modes[mode]; tracked {
			modes[mode] = counts
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	summary.modes = modes
	summary.expires = time.Now().Add(time.Minute)
	return modes, time.Minute, nil
}
