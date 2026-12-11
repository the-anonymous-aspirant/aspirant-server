# CLAUDE.md

## Service Description

**aspirant-server** is a Go/Gin API gateway that serves as the backend for the aspirant-online platform. It provides:

- **Authentication** -- JWT-based login with role-based access control (RBAC)
- **File management** -- Per-user and shared file storage backed by a local filesystem with 50 GB quotas
- **Game logic** -- Word Weaver board processing, game score leaderboards
- **Service proxying** -- Reverse proxy to microservices (transcriber, commander, translator)
- **Asset management** -- Image and audio asset delivery with semantic name-to-hash mappings
- **Data models** -- PostgreSQL/GORM CRUD for users, roles, messages, feeding times, game scores

## How to Run

### Prerequisites

- **PostgreSQL** -- Required for user/role/message/game data
- **Optional microservices** (only needed if you use their proxy endpoints):
  - `transcriber` -- Voice message transcription (Whisper-based)
  - `commander` -- Voice command parsing and task management
  - `translator` -- Language translation (LibreTranslate-based)

### Local Development

```bash
# Configure environment: create .env with DB_HOST, DB_USER, DB_PASSWORD,
# DB_NAME (and optionally DB_PORT); main.go loads it from the working directory

# Run directly
go run main.go

# Or build and run
go build -o main . && ./main
```

### Docker

```bash
docker build -f Dockerfile-Server \
  --build-arg GIT_COMMIT=$(git rev-parse --short HEAD) \
  -t aspirant-server .

docker run -p 8080:8080 --env-file .env aspirant-server
```

## Port

The server listens on **port 8080**.

## Route Groups

| Group | Auth Required | Roles Allowed | Example Endpoints |
|-------|--------------|---------------|-------------------|
| **Public** | No | Anyone | `POST /login`, `GET /health`, `GET /fetch-object/:etag` |
| **Authenticated** | Yes | Any logged-in user | `GET /data_models/users/:id`, `POST /games/scores` |
| **Trusted** | Yes | Trusted, Admin | `GET /files/list`, `POST /translator/translations` |
| **Admin** | Yes | Admin only | `POST /data_models/users`, `GET /voice-messages`, `POST /commander/process`, every `/cardgen/*` route (the Constellations card editor: assets, types, templates, cards, export profiles; system_3 #8634) |

## Environment Variables

| Variable | Required | Description |
|----------|----------|-------------|
| `DB_HOST` | Yes | PostgreSQL host |
| `DB_USER` | Yes | PostgreSQL username |
| `DB_PASSWORD` | Yes | PostgreSQL password |
| `DB_NAME` | Yes | PostgreSQL database name |
| `DB_PORT` | No | PostgreSQL port (default: 5432) |
| `GIN_MODE` | No | Gin mode: `debug` or `release` |
| `TRANSCRIBER_URL` | No | Transcriber service URL (default: `http://transcriber:8000`) |
| `COMMANDER_URL` | No | Commander service URL (default: `http://commander:8000`) |
| `TRANSLATOR_URL` | No | Translator service URL (default: `http://translator:8000`) |
| `SMTP_HOST` | No* | Mail relay hostname. Setting any one of the four `SMTP_*` credentials makes all four required — a half-configured relay is a startup error, not a silent fallback |
| `SMTP_USERNAME` | No* | Mail relay username |
| `SMTP_PASSWORD` | No* | Mail relay password |
| `SMTP_FROM` | No* | Envelope and header sender; must be an address the relay and the domain's SPF record authorise |
| `SMTP_PORT` | No | Mail relay submission port (default: `587`). Not `465` — the client speaks STARTTLS, not implicit TLS. Not `25` — blocked outbound from the deployment host |

\* With none of the four set, the server logs outbound mail instead of sending it and says so at startup. That is the current production state: the relay is pending an operator decision (system_3 #5119).

| `CF_ACCESS_TEAM_DOMAIN` | No† | Cloudflare Access team domain, e.g. `aspirators-team.cloudflareaccess.com`. The assertion's `iss` is `https://` plus this, and its signing keys come from `/cdn-cgi/access/certs` under it |
| `CF_ACCESS_AUD` | No† | The `/admin` Access application's AUD tag; the assertion's `aud` must carry it |
| `CF_ACCESS_ADMIN_EMAIL` | No† | The one address the Access policy allows; the assertion's `email` must equal it (case-insensitive) |
| `BREAK_GLASS_TOKEN` | No | Secret the loopback-only nginx listener sends as `X-Aspirant-Break-Glass`. A matching header stands in for the Access assertion on `POST /login/admin` only; the password is still required. Unset means no break-glass |

† The Admin-tier gate (system_3 #8798). With none of the three set, the password alone issues Admin, on `/login` and `/login/admin`. With all three set, `/login` gives an Admin account a `Member` claim, and only `POST /login/admin` with a valid `Cf-Access-Jwt-Assertion` (or the break-glass header) issues Admin. With only some set, the gate fails closed: Admin through break-glass only, and an error is logged on every admin sign-in. Unlike SMTP this is not a startup error, because a server that refuses to boot takes member sign-in and the games down too.

## Database Tables

| Table | Description |
|-------|-------------|
| `users` | User accounts with hashed passwords and role references |
| `roles` | RBAC roles: Admin, User, Guest, Gamer, Deleted, Trusted |
| `messages` | Message board entries |
| `game_scores` | Game scores with JSONB metadata and leaderboard support |
| `ludde_feeding_times` | Pet feeding time tracker |
| `pushup_entries` | Daily counts for the 60-day Pappas armhävningar challenge (date PK, count nullable). Trusted-gated via `/pushups/entries`. |
| `pushup_milestones` | Seeded Swedish messages keyed by cumulative pushup count (e.g. 100, 500, 1000). Served via `/pushups/milestones`. |
| `scratchpads` | One free-form plaintext buffer per user (`user_id` PK). Any logged-in user's own scratchpad, scoped to the session user id. Served via `GET`/`PUT /users/me/scratchpad`. |
| `card_assets` | Content-addressed files for the card editor (`sha256` unique, sniffed `media_type`, `kind` image/svg/pdf/font, pixel size), stored under `cardgen/<sha256>` in the asset store. Admin-only via `/cardgen/assets`; delete is refused while a template or card references the row. |
| `card_types` | The four Constellations card types (relationship, action, life, connection), each with a front and a back template. Seeded insert-if-absent. |
| `card_templates` | Card layouts with `parent_template_id` (= `extends`); the `base` template is seeded and the type templates extend it. The current version is `current_version_id`. |
| `card_template_versions` | Every saved template spec as a new row (`template_id` + `version_no`, jsonb `spec`, note, author); restore copies an earlier row. The spec's element props are a closed, validated set. |
| `cards` | The deck: one row per card with its type, an optional template override, and links to `goal_cards` / `relationship_types` for the rows the game already defines (bootstrapped once, insert-if-absent). |
| `card_versions` | Every saved card value set as a new row (`card_id` + `version_no`, jsonb `data`), same shape and restore semantics as template versions. |
| `card_export_profiles` | Print configurations for the PDF export (card size, bleed, DPI, crop marks, sheet grid, backs); three vendor presets seeded. |
| `christmas_cards` | The Christmas cards puzzle (system_3 #12582): one row per card 1-7 with its word (as typed), its picture's bytes (`bytea`, sniffed PNG/JPEG, pixel size). In the row, never the asset store, so no MD5 reaches `/fetch-object`. Admin-only via `/christmas`; no seed. |
| `christmas_solves` | One row per (user, card) solved, with the time. Play's current card is the first unsolved; Control's reset deletes from a card on. |
| `christmas_settings` | Key/value; `sentence` is the closing sentence Play shows after the last card. |

## Conventions

### Changelog

`docs/CHANGELOG.md` is never edited in a feature PR. Add one file per PR under
`docs/changelog.d/`, named with its category (format in `docs/changelog.d/README.md`;
validate with `sh scripts/changelog.sh check`). `scripts/changelog.sh collect` folds
the fragments into the changelog on a PR of its own.

This project follows the conventions defined in the [aspirant-meta](https://github.com/the-anonymous-aspirant/aspirant-meta) repository:

- **DEVELOPMENT_PHILOSOPHY.md** -- AI-assisted development workflow
- **CONVENTIONS.md** -- Code style, commit messages, PR conventions
- **INFRASTRUCTURE.md** -- Docker, CI/CD, and deployment patterns
