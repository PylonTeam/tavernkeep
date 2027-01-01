package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"resin/tavernkeep/internal/gamehost"
	"strings"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/getsentry/sentry-go"
	"github.com/gin-gonic/gin"

	sentrygin "github.com/getsentry/sentry-go/gin"

	_ "github.com/mattn/go-sqlite3"
)

var ErrNoSteamAuth = errors.New("no steam auth")
var ErrNoOfficialAuth = errors.New("no official auth")
var ErrDatabase = errors.New("database issue")
var ErrReplaySave = errors.New("issue saving replay")
var ErrMalformedBody = errors.New("malformed body")
var ErrMalformedQuery = errors.New("malformed query")
var ErrMalformedMatch = errors.New("malformed match")
var ErrAchievementDoesNotExist = errors.New("achievement does not exist")
var ErrAchievementNoDeltaZero = errors.New("delta must not be zero")
var ErrAchievementNoExtMut = errors.New("cannot externally mutate this achievement")
var ErrAchievementAlreadyClaimed = errors.New("achievement already claimed")
var ErrProductDoesNotExist = errors.New("product does not exist")
var ErrProductAlreadyOwned = errors.New("product already owned")
var ErrProductCannotAfford = errors.New("cannot afford product")
var ErrProductRequiresAccolade = errors.New("prerequisite accolade not in possession")
var ErrProductRequiresAchievement = errors.New("prerequisite achievement has not been claimed")
var ErrUnsupportedGameMode = errors.New("unsupported game mode")
var ErrVersion = errors.New("check version")
var ErrNoProfile = errors.New("no profile")

var (
	steamApiKey    string
	steamAvatars   *avatarCache
	db             *sql.DB
	s3Client       *s3.Client
	s3ReplayBucket string
	s3Endpoint     string
)

func abortStatusError(c *gin.Context, httpCode int, err error) {
	c.AbortWithStatusJSON(httpCode, ErrorBody{ErrorText: err.Error()})
}

func readSteamApiKey() (string, error) {
	data, err := os.ReadFile("./secret/steam_api_key.txt")
	if err != nil {
		return "", fmt.Errorf("failed to read Steam API key: %w", err)
	}

	return strings.TrimSpace(string(data)), nil
}

type ErrorBody struct {
	ErrorText string `json:"errorText" binding:"required"`
}

func getAccoladesHandler(c *gin.Context) {
	if version := c.GetUint32("version"); version != 1 {
		abortStatusError(c, http.StatusBadRequest, ErrVersion)
		return
	}

	rows, err := queryAccoladesStmt.Query()
	if err != nil {
		err = fmt.Errorf("%w: %w", ErrDatabase, err)
		c.Error(err)
		abortStatusError(c, http.StatusInternalServerError, err)
		return
	}
	defer rows.Close()

	accolades := map[string]string{}
	for rows.Next() {
		var name, owner string

		if err := rows.Scan(&name, &owner); err != nil {
			err = fmt.Errorf("%w: %w", ErrDatabase, err)
			c.Error(err)
			abortStatusError(c, http.StatusInternalServerError, err)
			return
		}

		accolades[name] = owner
	}

	if err := rows.Err(); err != nil {
		err = fmt.Errorf("%w: %w", ErrDatabase, err)
		c.Error(err)
		abortStatusError(c, http.StatusInternalServerError, err)
		return
	}

	c.JSON(http.StatusOK, accolades)
}

func reportErrorsToSentry(c *gin.Context) {
	hub := sentrygin.GetHubFromContext(c)
	if hub != nil {
		hub.ConfigureScope(func(scope *sentry.Scope) {
			scope.SetUser(sentry.User{IPAddress: c.ClientIP()})
		})
	}

	c.Next()

	if len(c.Errors) > 0 && hub != nil {
		for _, err := range c.Errors {
			hub.CaptureException(err)
		}
	}
}

func requireContentTypeJson(c *gin.Context) {
	if c.ContentType() != "application/json" {
		c.AbortWithStatus(http.StatusUnsupportedMediaType)
		return
	}

	c.Next()
}

func requireContentTypeMultipartForm(c *gin.Context) {
	if c.ContentType() != "multipart/form-data" {
		c.AbortWithStatus(http.StatusUnsupportedMediaType)
		return
	}

	c.Next()
}

func initS3() error {
	ctx := context.Background()

	sdkConfig, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return err
	}

	s3Client = s3.NewFromConfig(sdkConfig)
	a, _ := url.Parse(*sdkConfig.BaseEndpoint)
	s3ReplayBucket = os.Getenv("TAVERNKEEP_REPLAY_BUCKET")
	s3Endpoint = fmt.Sprintf("%s.%s", s3ReplayBucket, a.Host)

	return nil
}

func requireVersionHandler(c *gin.Context) {
	version, hasVersion := c.Params.Get("v")
	if !hasVersion {
		abortStatusError(c, http.StatusNotFound, fmt.Errorf("%w: missing", ErrVersion))
		return
	}

	var versionNum uint32
	if _, err := fmt.Sscanf(version, "v%d", &versionNum); err != nil {
		abortStatusError(c, http.StatusNotFound, fmt.Errorf("%w: unscanned", ErrVersion))
		return
	}

	if versionNum == 0 {
		abortStatusError(c, http.StatusNotFound, fmt.Errorf("%w: invalid", ErrVersion))
		return
	}

	c.Set("version", versionNum)

	c.Next()
}

func corsPublic(c *gin.Context) {
	c.Header("Access-Control-Allow-Origin", webOrigin)

	c.Next()
}

func main() {
	if err := initS3(); err != nil {
		log.Fatalln(fmt.Errorf("failed to initialize s3: %w", err))
	}

	var err error
	if steamApiKey, err = readSteamApiKey(); err != nil {
		log.Fatalln(fmt.Errorf("failed to read steam api key: %w", err))
	}

	db, err = sql.Open("sqlite3", "./data/tavernkeep.db?_txlock=immediate")
	if err != nil {
		log.Fatalln(fmt.Errorf("failed to open database: %w", err))
	}

	defer db.Close()

	db.SetMaxOpenConns(1)

	if _, err = db.Exec(dbSchema); err != nil {
		log.Fatalln(fmt.Errorf("failed to exec database schema: %w", err))
	}

	if err = ensureReplayPartCount(db); err != nil {
		log.Fatalln(fmt.Errorf("failed to upgrade replay index: %w", err))
	}
	if err = prepareStatements(); err != nil {
		log.Fatalln(fmt.Errorf("failed to prepare statements: %w", err))
	}
	defer closeStatements()

	// Reuse the server's Steam key by default. An explicit empty override
	// disables public avatars independently of game authentication.
	avatarKey, configured := os.LookupEnv("TAVERNKEEP_STEAM_AVATAR_KEY")
	if !configured {
		avatarKey = steamApiKey
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if steamAvatars = newAvatarCache(avatarKey); steamAvatars != nil {
		go steamAvatars.run(ctx, db)
	}

	if execMoveLegacyGemsStmt != nil && deleteLegacyGemsStmt != nil {
		log.Println("legacy gem table exists -- those count will be actualized to profiles upon character upsert")
	}

	r := gin.New()
	// Skip frequent live updates and private log cursors.
	r.Use(gin.LoggerWithConfig(gin.LoggerConfig{SkipPaths: []string{"/live/v1", "/live/v1/world", "/live/v1/log", "/admin/server-log", "/official/command", "/official/command/result", "/admin/command"}}), gin.Recovery())

	r.HandleMethodNotAllowed = true
	r.SetTrustedProxies([]string{"127.0.0.1"})

	// Keep Steam assertions, session cookies and private logs out of error reporting.
	web := newWebAuth(db, "./secret/admin_steam_ids.txt")
	web.register(r)
	registerServerLogs(r, web)
	registerServerCommands(r, web)
	var host hostClient
	if socket := os.Getenv("TAVERNKEEP_HOST_SOCKET"); socket != "" {
		host = gamehost.NewClient(socket)
	}
	registerServerHost(r, web, host)
	r.GET("/admin/match-logs/:id", web.requireAdmin, matchLogDownloadHandler)
	registerPrivateMatchReads(r, web)
	r.PUT("/match-logs/v2/:id", officialAuthHandler, matchLogUploadHandler)
	registerLive(r, web)
	servers := newServerBrowser(os.Getenv("TAVERNKEEP_TML_NET_VERSION"), steamAvatars)
	const deployers = "./secret/deploy_steam_ids.txt"
	registerManage(r, web, deployers)
	registerDeployments(r, web, host, servers, deployers)
	registerModBuilds(ctx, r, web, host, deployers, configuredBuilder())
	servers.population, err = newPopulationHistory(db)
	if err != nil {
		log.Fatalf("initialize population history: %v", err)
	}
	go servers.monitor(ctx)
	servers.population.register(r, web)
	r.GET("/portraits/:v", corsPublic, requireVersionHandler, portraitsHandler)
	r.GET("/steam-profile/v1", corsPublic, steamProfileHandler)
	r.GET("/servers/:v", corsPublic, requireVersionHandler, servers.delayed)
	r.GET("/admin/servers/:v", web.requireAdmin, requireVersionHandler, servers.handle)

	// FIXME: how to include body content?
	if dsn, hasDsn := os.LookupEnv("TAVERNKEEP_SENTRY_DSN"); hasDsn {
		if err := sentry.Init(sentry.ClientOptions{
			Dsn: dsn,
			DataCollection: &sentry.DataCollection{
				UserInfo: sentry.Set(false), // this barely does what it says and confuses more than helps with a reverse proxy installed.
				Cookies:  &sentry.KeyValueCollectionBehavior{Mode: sentry.CollectionOff},
				HTTPHeaders: &sentry.HeaderCollectionConfig{
					Request: &sentry.KeyValueCollectionBehavior{
						Mode:  sentry.CollectionDenyList,
						Terms: []string{"Authorization", "Ticket", "Official-Identity-Subject", "Official-Identity-Fingerprint"},
					},
				},
			},
		}); err != nil {
			log.Fatalln(fmt.Errorf("failed to initialize sentry: %w", err))
		}

		r.Use(sentrygin.New(sentrygin.Options{}))
		r.Use(reportErrorsToSentry)
	}

	r.GET("/shop/:v", corsPublic, requireVersionHandler, listProductsHandler)
	r.POST("/shop/purchase/:v", requireVersionHandler, requireContentTypeJson, steamAuthTicketHandler, purchaseProductHandler)

	r.GET("/profile/:v", requireVersionHandler, getProfileHandler)
	r.GET("/profile/inventory/:v", requireVersionHandler, steamAuthTicketHandler, getInventoryHandler)
	r.POST("/profile/equip/:v", requireVersionHandler, requireContentTypeJson, steamAuthTicketHandler, equipItemHandler)
	r.POST("/profile/character/:v", requireVersionHandler, requireContentTypeJson, steamAuthTicketHandler, putCharacterHandler)

	r.GET("/match/:v", corsPublic, requireVersionHandler, getMatchHandler)
	r.POST("/match/:v", requireVersionHandler, officialAuthHandler, recordMatchHandler)

	r.GET("/accolades/:v", requireVersionHandler, getAccoladesHandler)

	r.GET("/achievements/:v", requireVersionHandler, steamAuthTicketHandler, getAchievementsHandler)
	r.POST("/achievements/:v", requireVersionHandler, requireContentTypeJson, officialAuthHandler, progressAchievementHandler)
	r.POST("/achievements/claim/:v", requireVersionHandler, requireContentTypeJson, steamAuthTicketHandler, claimAchievementHandler)

	r.GET("/leaderboard/:v", corsPublic, requireVersionHandler, calcLeaderboardHandler)
	r.GET("/stats/:v/summary", corsPublic, requireVersionHandler, statsSummaryHandler)

	if err := r.Run(":8080"); err != nil {
		log.Fatalln(fmt.Errorf("unable to bind Gin engine to port 8080: %w", err))
	}
}
