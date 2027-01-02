package main

import (
	"context"
	"os"

	"resin/tavernkeep/internal/gamehost"

	"github.com/gin-gonic/gin"
)

func registerPylonRoutes(ctx context.Context, r *gin.Engine, servers *serverBrowser) {
	web := newWebAuth(db, "./secret/admin_steam_ids.txt")
	web.register(r)

	r.GET("/portraits/:v", corsPublic, requireVersionHandler, portraitsHandler)
	r.GET("/steam-profile/v1", corsPublic, steamProfileHandler)
	r.GET("/servers/:v", corsPublic, requireVersionHandler, servers.delayed)
	r.GET("/servers/:v/addresses", corsPublic, requireVersionHandler, servers.host.serve)
	r.GET("/admin/servers/:v", web.requireAdmin, requireVersionHandler, servers.handle)
	servers.population.register(r, web)
	registerLive(r, web)
	registerServerLogs(r, web)

	r.PUT("/match-logs/v2/:id", officialAuthHandler, matchLogUploadHandler)
	r.GET("/admin/match-logs/:id", web.requireAdmin, matchLogDownloadHandler)

	admin := web.privateAdmin(r)
	registerPrivateMatchReads(admin)
	registerServerCommands(r, admin, web, &servers.host)

	var host hostClient
	if socket := os.Getenv("TAVERNKEEP_HOST_SOCKET"); socket != "" {
		client := gamehost.NewClient(socket)
		host = client
		go servers.watchReadiness(ctx, client.Readiness)
	}
	const deployers = "./secret/deploy_steam_ids.txt"
	registerManage(admin.Group("/manage"), web, deployers)
	registerServerHost(admin, web, host)
	registerDeployments(admin, web, host, servers, deployers)
	registerModBuilds(ctx, admin, web, host, deployers, configuredBuilder())
}

// Diagnostics include players' ping and hardware. Replays show every
// player's movements. Both require a private admin session.
func registerPrivateMatchReads(admin *gin.RouterGroup) {
	admin.GET("/match-diagnostics/:id", adminMatchDiagnosticsHandler)
	admin.GET("/map-replays/:id", adminMapReplayHandler)
}
