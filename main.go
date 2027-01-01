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
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/getsentry/sentry-go"
	"github.com/gin-gonic/gin"

	sentrygin "github.com/getsentry/sentry-go/gin"
)

var ErrNoSteamAuth = errors.New("no steam auth")
var ErrNoOfficialAuth = errors.New("no official auth")
var ErrDatabase = errors.New("database issue")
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

func readSteamApiKey() (string, error) {
	data, err := os.ReadFile("./secret/steam_api_key.txt")
	if err != nil {
		return "", fmt.Errorf("failed to read Steam API key: %w", err)
	}

	key := strings.TrimSpace(string(data))
	if key == "" {
		return "", errors.New("secret/steam_api_key.txt is empty")
	}
	return key, nil
}

func getAccoladesHandler(c *gin.Context) {
	query, err := url.ParseQuery(c.Request.URL.RawQuery)
	owners, all := query["owners"]
	if err != nil || all && (len(owners) != 1 || owners[0] != "all") {
		abortStatusError(c, http.StatusBadRequest, ErrMalformedQuery)
		return
	}

	rows, err := queryAccoladesStmt.QueryContext(c.Request.Context())
	if err != nil {
		abortDatabase(c, err)
		return
	}
	defer rows.Close()

	accolades := map[string]string{}
	allOwners := map[string][]string{}
	for rows.Next() {
		var name, owner string

		if err := rows.Scan(&name, &owner); err != nil {
			abortDatabase(c, err)
			return
		}

		if all {
			allOwners[name] = append(allOwners[name], owner)
		} else if _, exists := accolades[name]; !exists {
			// Legacy clients expect a string. Keep the first owner in SQL order.
			accolades[name] = owner
		}
	}

	if err := rows.Err(); err != nil {
		abortDatabase(c, err)
		return
	}

	if all {
		c.JSON(http.StatusOK, allOwners)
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

func initS3() error {
	ctx := context.Background()

	sdkConfig, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return err
	}

	client := s3.NewFromConfig(sdkConfig)
	opts := client.Options()
	bucket := strings.TrimSpace(os.Getenv("TAVERNKEEP_REPLAY_BUCKET"))
	if bucket == "" || strings.ContainsAny(bucket, "/:@?# \t\r\n") {
		return errors.New("set TAVERNKEEP_REPLAY_BUCKET to the bucket name")
	}
	if opts.BaseEndpoint == nil || *opts.BaseEndpoint == "" {
		return errors.New("set AWS_ENDPOINT_URL_S3 or AWS_ENDPOINT_URL to the replay storage endpoint")
	}
	// Replay links use the bucket as a subdomain. Never echo a malformed
	// endpoint in a startup error since it may contain credentials.
	u, err := url.Parse(*opts.BaseEndpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return errors.New("the S3 endpoint must be an HTTP(S) origin without credentials, path or query")
	}
	if opts.Region == "" {
		return errors.New("set AWS_REGION or configure the S3 region in the AWS profile")
	}
	s3Client, s3ReplayBucket, s3Endpoint = client, bucket, bucket+"."+u.Host

	return nil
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
		log.Fatal(err)
	}

	db, err = openDatabase("./data/tavernkeep.db")
	if err != nil {
		log.Fatalf("failed to open database: %v", err)
	}
	if err = prepareStatements(); err != nil {
		db.Close()
		log.Fatalf("failed to prepare statements: %v", err)
	}
	defer db.Close()
	defer closeStatements()
	if missing, err := missingMatchAchievements(); err != nil {
		log.Fatalf("check match achievements: %v", err)
	} else if len(missing) > 0 {
		log.Printf("Missing achievement_def entries, matches will skip these awards: %s", strings.Join(missing, ", "))
	}

	// Reuse the server's Steam key by default. An explicit empty override
	// disables public avatars independently of game authentication.
	avatarKey, configured := os.LookupEnv("TAVERNKEEP_STEAM_AVATAR_KEY")
	if !configured {
		avatarKey = steamApiKey
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	replays, err = newReplayQueue("./data/replays")
	if err != nil {
		log.Fatalf("initialize replay queue: %v", err)
	}
	go replays.run(ctx, time.Minute)
	if steamAvatars = newAvatarCache(avatarKey); steamAvatars != nil {
		go steamAvatars.run(ctx, db)
	}

	if execMoveLegacyGemsStmt != nil && deleteLegacyGemsStmt != nil {
		log.Println("legacy gem table exists -- those count will be actualized to profiles upon character upsert")
	}

	servers := newServerBrowser(os.Getenv("TAVERNKEEP_TML_NET_VERSION"), steamAvatars)
	servers.population, err = newPopulationHistory(db)
	if err != nil {
		log.Fatalf("initialize population history: %v", err)
	}
	go servers.monitor(ctx)

	var gameMiddleware gin.HandlersChain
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

		gameMiddleware = gin.HandlersChain{sentrygin.New(sentrygin.Options{}), reportErrorsToSentry}
	}

	r := newRouter(ctx, servers, gameMiddleware...)
	if err := r.Run(":8080"); err != nil {
		log.Fatalln(fmt.Errorf("unable to bind Gin engine to port 8080: %w", err))
	}
}

func newRouter(ctx context.Context, servers *serverBrowser, gameMiddleware ...gin.HandlerFunc) *gin.Engine {
	r := gin.New()
	// Skip frequent live updates and private log cursors.
	r.Use(gin.LoggerWithConfig(gin.LoggerConfig{SkipPaths: []string{
		"/live/v1", "/live/v1/world", "/live/v1/log", "/admin/server-log",
		"/official/command", "/official/command/result", "/admin/command",
	}}), gin.Recovery())

	r.HandleMethodNotAllowed = true
	r.SetTrustedProxies([]string{"127.0.0.1"})

	// Register Pylon before Sentry to keep Steam assertions, session cookies
	// and private logs out of error reporting.
	registerPylonRoutes(ctx, r, servers)
	r.Use(gameMiddleware...)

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

	return r
}
