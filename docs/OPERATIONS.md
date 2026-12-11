# Server Operations

## Setup

### Prerequisites

- Go 1.16+ (module uses `aspirant-online` as module name -- no refactoring needed)
- PostgreSQL (any recent version)
- Docker (for containerized deployment)

### Environment Configuration

Create a `.env` file in the project root:

```env
DB_HOST=localhost
DB_USER=postgres
DB_PASSWORD=your_password
DB_NAME=aspirant
DB_PORT=5432

# Required: signs login tokens. At least 32 bytes and not a known placeholder,
# or the server refuses to start. Generate one with: openssl rand -base64 32
JWT_SECRET=

# Optional: microservice URLs (defaults to Docker network names)
TRANSCRIBER_URL=http://localhost:8001
COMMANDER_URL=http://localhost:8002
TRANSLATOR_URL=http://localhost:8003

# Optional: Gin mode (debug/release)
GIN_MODE=debug

# Optional: CORS origin allowlist (comma-separated). Defaults to
# https://the-aspirant.com. Cross-origin browser callers not on this list are
# rejected; set it to include a dev origin (e.g. http://localhost:5173) when
# running the frontend on a separate port.
CORS_ALLOWED_ORIGINS=https://the-aspirant.com

# Optional: failed invoice-import uploads (system_3 #10536). A dedicated
# directory for time-limited copies of files that failed to import -- never
# an existing upload or asset directory (security ruling c65222). Unset
# disables keeping copies; failure records are still written either way.
IMPORT_FAILURE_COPIES_DIR=/data/import-failures
# Optional: how long a kept copy survives, in hours. May only shorten the
# 7-day (168h) ceiling, never lengthen it; an out-of-range or unparsable
# value is ignored and logged.
IMPORT_FAILURE_WINDOW_HOURS=168

# Optional: boot mode (#10688, #9324's migration/runtime role split). Unset
# boots to serve, running AutoMigrate first unless SKIP_AUTOMIGRATE=1.
# SERVER_MODE=migrate runs AutoMigrate alone and exits non-zero on any
# migration error, rather than serving on a stale schema — the one-shot
# migrate step ahead of a runtime boot that no longer has DDL privileges.
SERVER_MODE=
SKIP_AUTOMIGRATE=
```

### First Run

1. Start PostgreSQL
2. Configure `.env`
3. Run the server: `go run main.go`
4. Bootstrap the first admin user:
   ```bash
   curl -X POST http://localhost:8080/bootstrap/admin \
     -H "Content-Type: application/json" \
     -d '{"user_name": "admin", "password": "your_password"}'
   ```
5. The server auto-migrates all database tables on startup

## Running

### Local Development

```bash
# Direct run
go run main.go

# Build and run
go build -o main . && ./main

# With git commit injection
go build -ldflags "-X aspirant-online/server/data_functions.GitCommit=$(git rev-parse --short HEAD)" -o main .
```

### Docker

```bash
# Build
docker build -f Dockerfile-Server \
  --build-arg GIT_COMMIT=$(git rev-parse --short HEAD) \
  -t aspirant-server .

# Run: the database settings are read at run time, not at build time
docker run -p 8080:8080 --env-file .env aspirant-server
```

## Testing

The N26 invoice-import tests (`server/handlers/invoicing_n26_test.go`,
`invoicing_links_test.go`, `invoicing_payment_delete_test.go`) shell out to
`pdftotext`, so a plain `go test` image without `poppler-utils` fails all
five with "pdftotext is not installed", not a code problem (system_3
#10552 — found when that message was mistaken for a real break on `main`).
Install it first: `apt-get install -y poppler-utils` (Debian/Ubuntu base
images) or the equivalent for the image in use.
The N26 CSV-export tests (`invoicing_n26_csv_test.go`, system_3 #10543)
read text only and need no poppler.

```bash
# Run all tests
go test ./...

# Run tests with verbose output
go test -v ./...

# Run specific package tests
go test -v ./server/data_functions/...
go test -v ./server/handlers/...

# Changelog fragments (docs/changelog.d/): validate, then the shell unit test
sh scripts/changelog.sh check
sh tests/changelog_unit.sh
```

## Debugging

### Health Check

```bash
curl http://localhost:8080/health
```

Returns git commit hash and server status.

### Common Issues

| Symptom | Cause | Fix |
|---------|-------|-----|
| `Error opening database` | PostgreSQL not running or wrong credentials | Check DB_HOST, DB_USER, DB_PASSWORD, DB_NAME in .env |
| `Translator service unavailable` | Translator container not running | Start translator or set TRANSLATOR_URL |
| `Transcriber service unavailable` | Transcriber container not running | Start transcriber or set TRANSCRIBER_URL |
| `Commander service unavailable` | Commander container not running | Start commander or set COMMANDER_URL |
| Server starts but DB routes fail | DB connection failed (non-fatal) | Check logs for "WARNING: Database connection failed" |

### Logging

The server uses a custom Gin log format that includes:
- Timestamp
- HTTP status code
- Client IP
- HTTP method and path
- User role (from JWT claims)
- User ID and username

Set `GIN_MODE=debug` for verbose logging, `GIN_MODE=release` for production.

## How to Add a New Proxy Route

To proxy a new microservice endpoint:

1. **Create or extend a handler file** in `server/handlers/`:
   ```go
   func NewServiceProxyGet(c *gin.Context, path string) {
       url := fmt.Sprintf("%s%s", serviceURL(), path)
       resp, err := serviceClient.Get(url)
       // ... standard proxy pattern (see translator.go for reference)
   }
   ```

2. **Add the route** in `server/routes.go` under the appropriate group:
   ```go
   adminRoutes.GET("/new-service/endpoint", handlers.NewServiceHandler)
   ```

3. **Add environment variable** for the service URL with a default:
   ```go
   func serviceURL() string {
       if url := os.Getenv("NEW_SERVICE_URL"); url != "" {
           return url
       }
       return "http://new-service:8000"
   }
   ```

## How to Add a New Data Model

1. **Create model file** in `server/data_models/`:
   ```go
   type NewModel struct {
       ID        uint      `json:"id" gorm:"primary_key"`
       CreatedAt time.Time `json:"created_at"`
       // ... fields
   }
   ```

2. **Add a migrate call** in `server/database.go`'s `AutoMigrate` function, through the `migrate` helper so a failure is returned rather than silently dropped (#10688):
   ```go
   if err := migrate(db, &data_models.NewModel{}); err != nil {
       return fmt.Errorf("migrating new_models: %w", err)
   }
   ```

3. **Create handler file** in `server/handlers/`

4. **Register routes** in `server/routes.go`
