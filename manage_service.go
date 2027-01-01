package main

import (
	"net/http"
	"os"
	"runtime/debug"

	"github.com/gin-gonic/gin"
)

func runningRevision() string {
	if build, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range build.Settings {
			if setting.Key == "vcs.revision" {
				return setting.Value
			}
		}
	}
	return ""
}

func (m manager) service(c *gin.Context) {
	// A valid session alone doesn't establish that the game and audit tables exist.
	var profiles, changes bool
	err := m.db.QueryRowContext(c.Request.Context(), `SELECT EXISTS(SELECT 1 FROM profile),
		EXISTS(SELECT 1 FROM admin_change)`).Scan(&profiles, &changes)
	c.JSON(http.StatusOK, gin.H{
		"revision":      runningRevision(),
		"databaseReady": err == nil,
		"canDeploy":     os.Getenv("TAVERNKEEP_SERVICE_RELEASES") == "1" && listedSteamID(m.deployers, c.GetString("webAdmin")),
	})
}
