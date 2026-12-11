# aspirant-server

Go/Gin API gateway for the aspirant-online platform. Provides authentication, file management, game logic, and reverse-proxy access to microservices.

## Quick Start

```bash
# 1. Configure environment: create .env with the variables below
#    (main.go loads it from the working directory)

# 2. Start PostgreSQL (e.g. via Docker)
docker run -d --name postgres \
  -e POSTGRES_USER=postgres \
  -e POSTGRES_PASSWORD=secret \
  -e POSTGRES_DB=aspirant \
  -p 5432:5432 postgres:15

# 3. Run the server
go run main.go

# 4. Bootstrap first admin
curl -X POST http://localhost:8080/bootstrap/admin \
  -H "Content-Type: application/json" \
  -d '{"user_name": "admin", "password": "changeme"}'
```

The server listens on **port 8080**.

## Route Overview

| Group | Auth | Roles | Examples |
|-------|------|-------|----------|
| Public | None | Anyone | `POST /login`, `GET /health`, `GET /games/scores` |
| Authenticated | JWT | Any user | `GET /data_models/users`, `POST /games/scores` |
| Trusted | JWT | Trusted, Admin | `GET /files/list`, `POST /translator/translations` |
| Admin | JWT | Admin | `POST /data_models/users`, `GET /voice-messages` |

See [docs/SPEC.md](docs/SPEC.md) for the full route table.

## Architecture

```
  Client
    │
    v
  aspirant-server (:8080)
    ├── PostgreSQL (users, roles, messages, scores, feedings)
    ├── Local filesystem (/data/files/ -- 50GB per user)
    └── Microservice proxies
         ├── transcriber (voice-to-text)
         ├── commander (voice command parsing)
         └── translator (language translation)
```

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for detailed diagrams.

## Environment Variables

| Variable | Required | Default | Description |
|----------|----------|---------|-------------|
| `DB_HOST` | Yes | -- | PostgreSQL host |
| `DB_USER` | Yes | -- | PostgreSQL user |
| `DB_PASSWORD` | Yes | -- | PostgreSQL password |
| `DB_NAME` | Yes | -- | PostgreSQL database |
| `DB_PORT` | No | 5432 | PostgreSQL port |
| `JWT_SECRET` | Yes | -- | Signs login tokens. At least 32 bytes and not a known placeholder, or the server refuses to start (`openssl rand -base64 32`) |
| `GIN_MODE` | No | debug | `debug` or `release` |
| `TRANSCRIBER_URL` | No | `http://transcriber:8000` | Transcriber service |
| `COMMANDER_URL` | No | `http://commander:8000` | Commander service |
| `TRANSLATOR_URL` | No | `http://translator:8000` | Translator service |

## Testing

```bash
go test ./...
```

## Docker

```bash
docker build -f Dockerfile-Server \
  --build-arg GIT_COMMIT=$(git rev-parse --short HEAD) \
  -t aspirant-server .
docker run -p 8080:8080 --env-file .env aspirant-server
```

The image's file is `Dockerfile-Server`, so `-f` is needed. Its only build argument is `GIT_COMMIT`. The database settings are read at run time, so they go to `docker run`, not the build.

See [docs/OPERATIONS.md](docs/OPERATIONS.md) for build and deployment instructions.

## Documentation

- [SPEC.md](docs/SPEC.md) -- Full API specification
- [ARCHITECTURE.md](docs/ARCHITECTURE.md) -- Architecture diagrams
- [OPERATIONS.md](docs/OPERATIONS.md) -- Setup, run, test, debug
- [CHANGELOG.md](docs/CHANGELOG.md) -- Release history, rendered from [changelog.d/](docs/changelog.d/README.md): add one fragment per PR, never edit the file
- [DECISIONS.md](docs/DECISIONS.md) -- Key design decisions
