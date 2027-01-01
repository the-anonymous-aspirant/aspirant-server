package main

import (
	"aspirant-online/server"
	"aspirant-online/server/email"
	"aspirant-online/server/handlers"
	"aspirant-online/server/middleware"
	"aspirant-online/server/storage"
	"log"
	"os"

	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	log.Println("Starting Logger")

	// Try to load .env file, but don't fail if it doesn't exist (for CI/CD)
	err := godotenv.Load(".env")
	if err != nil {
		log.Println("Warning: .env file not found, using environment variables")
	}

	// SERVER_MODE=migrate: run AutoMigrate as the migration role and exit,
	// instead of serving (#10688, #9324's migrate-then-serve cutover). Checked
	// before the JWT secret and every other serve-mode setup, none of which a
	// migrate-only boot needs.
	if server.IsMigrateOnlyMode() {
		if err := server.RunMigrateOnly(); err != nil {
			log.Fatalf("FATAL: %v", err)
		}
		log.Println("Migration completed successfully, exiting")
		return
	}

	// Refuse to serve traffic on empty / placeholder / short JWT_SECRET.
	// system_3 #1374 — the previous insecure fallback let a forged admin
	// token pass AuthMiddleware.
	if err := middleware.LoadJWTSecret(); err != nil {
		log.Fatalf("SECURITY: %v", err)
	}

	// Print environment variables for debugging (be careful with sensitive data in production)
	log.Printf("DB_HOST: %s", os.Getenv("DB_HOST"))
	log.Printf("DB_NAME: %s", os.Getenv("DB_NAME"))
	log.Printf("DB_USER: %s", os.Getenv("DB_USER"))
	log.Printf("DB_PORT: %s", os.Getenv("DB_PORT"))
	log.Printf("ASSET_BASE_PATH: %s", os.Getenv("ASSET_BASE_PATH"))

	// Set Gin mode based on GIN_MODE environment variable, which we store in the docker-compose for now
	if mode := os.Getenv("GIN_MODE"); mode != "" {
		gin.SetMode(mode)
	} else {
		gin.SetMode(gin.DebugMode)
	}
	log.Printf("Gin mode set to %s, adjust the compose file to enable more logging", gin.Mode())

	// Initialize the database connection. Fail fast: a nil DB reaches every
	// handler as a non-nil interface wrapping a typed-nil *gorm.DB, so the
	// db != nil guards pass and the first DB call panics. Exiting non-zero
	// lets Docker's restart-policy retry until postgres is reachable, rather
	// than serving traffic that panics on every DB-touching request.
	db, err := server.SetupDBConnection()
	if err != nil {
		log.Fatalf("FATAL: database connection failed, exiting so the container restarts: %v", err)
	}
	defer db.Close()
	// Set up the database tables (migrations), unless SKIP_AUTOMIGRATE=1 — the
	// runtime-role boot on the far side of #9324's cutover, where a separate
	// SERVER_MODE=migrate boot already ran AutoMigrate as the migration role
	// and this role lacks the DDL privileges to run it again.
	if server.ShouldSkipAutoMigrate() {
		log.Println("SKIP_AUTOMIGRATE=1 — skipping AutoMigrate on boot")
	} else if err := server.AutoMigrate(db); err != nil {
		log.Fatalf("FATAL: migration failed, exiting so the container restarts: %v", err)
	} else {
		log.Println("Database connected and migrated successfully")
	}

	// The Admin-tier gate (system_3 #8798). Log its mode at every start, and
	// revoke Admin sessions when the mode changed since the last start. A
	// failure is logged, not fatal: the mode itself still applies to every
	// sign-in, and a server that refuses to boot takes member sign-in down too.
	if gateMode, err := handlers.ReconcileAdminGateMode(db); err != nil {
		log.Printf("ERROR: Admin gate mode %q: could not reconcile admin sessions: %v", gateMode, err)
	} else {
		log.Printf("Admin gate (Cloudflare Access second factor): %s", gateMode)
	}

	// Start the background writer that persists proxied-call latency samples to
	// aspirant_db (system_3 #5953). Best-effort: the request path never blocks on
	// it and a nil db would make it a no-op (db is non-nil here — we fail fast
	// above). Must run after the DB is up so the drain loop has a live handle.
	handlers.StartProxyLatencyWriter(db)

	// Start the nightly per-service usage rollup (system_3 #10490-C /
	// #10496-C1): one row per served container or feature table, written once
	// daily near 03:00 UTC. Best-effort, same construction as the writer above.
	handlers.StartServiceUsageRollup(db)

	// Start the failed-import-upload sweep (system_3 #10536): deletes a kept
	// copy once its retention window passes, and prunes old failure rows.
	// Runs once at start and then hourly (security ruling c65222 §3).
	handlers.StartImportFailureSweep(db)

	// Remove Files upload sessions left untouched for a day (system_3
	// #15417): once at start, then hourly.
	handlers.StartFileUploadSweep()

	// Build the outbound-mail sender. A mail misconfiguration must NOT stop the
	// server: on 2026-09-05 an earlier version log.Fatal'd here and took the
	// whole site down for want of two environment variables, because compose
	// gives this service `env_file: .env` and the monitor's SMTP credentials
	// were visible in it. SenderFromEnv always returns a usable Sender; a
	// partial configuration additionally returns an error to shout about, and
	// the process carries on writing mail to the log.
	mailer, mailerSends, err := email.SenderFromEnv()
	if err != nil {
		log.Printf("ERROR: %v", err)
		log.Println("ERROR: outbound mail is DISABLED — messages will be written to this log and not delivered")
	}
	if mailerSends {
		log.Printf("Email: sending via SMTP relay %s", os.Getenv(email.EnvHost))
	} else {
		log.Println("Email: NO SMTP relay configured — messages are written to this log and not delivered")
	}

	// Initialize local asset storage
	assetPath := os.Getenv("ASSET_BASE_PATH")
	if assetPath == "" {
		assetPath = "/data/assets"
	}
	assets, err := storage.NewLocalStorage(assetPath)
	// The store as the erasure sweep sees it: nil when the init failed. A
	// failed init leaves `assets` a nil pointer, and a nil pointer handed over
	// as the interface would not compare equal to nil there.
	var avatarStore storage.StorageBackend
	if err != nil {
		log.Printf("WARNING: Asset storage init failed: %v", err)
		log.Println("WARNING: Asset-dependent routes will not work")
	} else {
		log.Printf("Asset storage initialized at %s (%d files indexed)", assetPath, assets.IndexSize())
		avatarStore = assets
	}

	// Start the sweep that erases a deleted account's identifiers thirty days
	// after deletion (system_3 #11591). Once at start and then hourly, like the
	// failed-import sweep above; it sits here because it needs the asset store
	// to remove an erased account's picture.
	handlers.StartIdentifierErasureSweep(db, avatarStore)

	// Initialize the Gin engine
	r := gin.New() // Use gin.New() instead of gin.Default() to avoid default middleware

	// First, so it wraps everything after it: a panicking handler answers
	// 500 instead of dropping the connection (system_3 #12255).
	r.Use(handlers.RecoverPanics())

	// Trust X-Forwarded-For only from the compose network (system_3 #8822):
	// gin's default is to trust every proxy, which let a direct caller pick
	// its own rate-limit bucket by setting its own X-Forwarded-For (gin.go's
	// defaultTrustedCIDRs is 0.0.0.0/0). nginx is the only peer inside this
	// subnet. Do NOT use TrustedPlatform = gin.PlatformCloudflare here: it
	// trusts CF-Connecting-IP from ANY peer, including a direct :8081 caller.
	trustedProxies, err := server.TrustedProxyCIDRs()
	if err != nil {
		log.Fatalf("SECURITY: could not determine the compose network's CIDR: %v", err)
	}
	if err := r.SetTrustedProxies(trustedProxies); err != nil {
		log.Fatalf("SECURITY: SetTrustedProxies(%v): %v", trustedProxies, err)
	}

	// Security review (c54490 on #8822): gin's default RemoteIPHeaders is
	// [X-Forwarded-For, X-Real-IP], and nginx's /api/ location passes a
	// client-supplied X-Real-IP through unchanged. A request that never
	// reaches Cloudflare (host-local traffic, the LAN over the [::]:80
	// docker-proxy listener) carries no X-Forwarded-For, so ClientIP()
	// would otherwise fall back to that caller-controlled header even
	// from the trusted nginx peer. Restricting the list to
	// X-Forwarded-For closes that path everywhere, including :8081 on
	// loopback, with no further nginx change.
	r.RemoteIPHeaders = []string{"X-Forwarded-For"}

	// Set up middleware
	server.SetupMiddleware(r)

	// Add the database connection we setup into the context of gin (always non-nil: we fail fast above)
	r.Use(func(c *gin.Context) {
		c.Set("db", db)
		c.Next()
	})

	// Add asset storage to context
	r.Use(func(c *gin.Context) {
		c.Set("storage", assets)
		c.Next()
	})

	// Add the mail sender to context, alongside db and storage. Always
	// non-nil: SenderFromEnv either returns a usable Sender or the process
	// has already exited above.
	r.Use(func(c *gin.Context) {
		c.Set("mailer", mailer)
		c.Next()
	})

	// Set up the server routes
	server.RegisterRoutes(r, db)

	// Start the server
	err = r.Run(":8080")
	if err != nil {
		log.Fatalf("Error starting server: %v", err)
		return
	}
}
