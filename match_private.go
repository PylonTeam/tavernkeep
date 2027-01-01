package main

import "github.com/gin-gonic/gin"

// Diagnostics include players' ping and hardware. Map replays show every
// player's movements. The website offers both only to admins.
func registerPrivateMatchReads(r *gin.Engine, auth *webAuth) {
	private := func(c *gin.Context) {
		// Applies to refusals too, before the session is checked.
		c.Header("Cache-Control", "private, no-store")
		c.Header("X-Content-Type-Options", "nosniff")
	}
	r.GET("/admin/match-diagnostics/:id", private, auth.requireAdmin, adminMatchDiagnosticsHandler)
	r.GET("/admin/map-replays/:id", private, auth.requireAdmin, adminMapReplayHandler)
}
