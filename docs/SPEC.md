# Server Specification

## Overview

aspirant-server is a Go/Gin HTTP API gateway providing authentication, file management, game logic, and reverse-proxy access to downstream microservices. It serves as the single backend entrypoint for the aspirant-online platform.

## Route Groups

### Public (no auth)

| Method | Path | Handler | Description |
|--------|------|---------|-------------|
| POST | `/login` | LoginHandler | Authenticate user, return JWT (rate-limited per IP and per username) |
| GET | `/health` | HealthCheckHandler | Service health check |
| POST | `/games/word_weaver` | GetLongestWordsHandler | Process Word Weaver board |
| GET | `/fetch-object/:etag` | FetchObjectHandler | Fetch object by ETag |
| GET | `/games/scores` | GetGameScoresHandler | Get game leaderboard: every row, highest score first, except `ice_breaker` (each player's lowest move count on one board, fewest first; `mode` required: `level-1`..`level-10` or `seed-<1-24 of A-Za-z0-9_->`) |
| POST | `/bootstrap/admin` | BootstrapUserHandler | Create first admin (only when no users exist) |

### Authenticated (any logged-in user)

| Method | Path | Handler | Description |
|--------|------|---------|-------------|
| GET | `/data_models/users/:id` | GetUserHandler | Get user by ID (Admin sees full profile; non-Admin may look up their own id only, receives PII-stripped `PublicUserResponse`) |
| GET | `/data_models/users` | GetAllUsersHandler | List all users (Admin sees full `UserResponse`; non-Admin receives PII-stripped `PublicUserResponse` items) |
| POST | `/games/scores` | SaveGameScoreHandler | Submit a game score (`ice_breaker`: a board `mode` as on GET, a score of at least 1, and `moves`, the move string such as `m3,e12,m7`, at most 4096 characters. The server rebuilds the mode's board, from the level's stored parameters or random mode's defaults, and replays the moves; it stores the score only when they win in exactly that many moves, and otherwise answers 422 `replay_refused` naming the move and a fixed reason) |

### Trusted (Trusted or Admin role)

| Method | Path | Handler | Description |
|--------|------|---------|-------------|
| GET | `/data_models/message` | GetAllMessagesHandler | List messages |
| POST | `/data_models/message` | PostMessageHandler | Post a message |
| GET | `/files/list` | ListFilesHandler | List user's files |
| GET | `/files/shared/list` | ListSharedFilesHandler | List shared files |
| POST | `/files/upload` | UploadFileHandler | Upload a file |
| POST | `/files/shared/upload` | UploadSharedFileHandler | Upload to shared |
| POST | `/files/uploads` | CreateUploadSessionHandler | Open an upload session for a large file |
| PUT | `/files/uploads/:id/parts/:n` | PutUploadPartHandler | Send part `n` of a session |
| POST | `/files/uploads/:id/complete` | CompleteUploadHandler | Put the file in place; answers its sha256 |
| DELETE | `/files/uploads/:id` | AbortUploadHandler | Abandon a session and its bytes |
| GET | `/files/download/:filename` | DownloadFileHandler | Download a file |
| GET | `/files/shared/download/:filename` | DownloadSharedFileHandler | Download from shared |
| DELETE | `/files/delete/:filename` | DeleteFileHandler | Delete a file |
| POST | `/files/folder` | CreateFolderHandler | Create a folder |
| POST | `/files/shared/folder` | CreateSharedFolderHandler | Create shared folder |
| GET | `/files/usage/me` | OwnStorageUsageHandler | Own storage usage |
| GET | `/translator/health` | GetTranslatorHealthHandler | Translator health |
| GET | `/translator/languages` | GetTranslatorLanguagesHandler | List languages |
| POST | `/translator/languages/install` | InstallTranslatorLanguageHandler | Install a language |
| POST | `/translator/translations` | TranslateHandler | Translate text |
| POST | `/upload` | UploadImageHandler | Upload image |
| GET | `/data_models/ludde_feeding_times` | GetAllFeedingTimesHandler | List feeding times |
| GET | `/data_models/ludde_feeding_times/:id` | GetFeedingTimeHandler | Get feeding time |
| POST | `/data_models/ludde_feeding_times` | AddFeedingTimeHandler | Add feeding time; 400 without a full date and time in `timestamp` (#13151) |
| DELETE | `/data_models/ludde_feeding_times/:id` | DeleteFeedingTimeHandler | Delete feeding time |

### Admin (Admin role only)

| Method | Path | Handler | Description |
|--------|------|---------|-------------|
| GET | `/s3-assets` | ListS3AssetsHandler | List assets |
| GET | `/data_models/roles` | GetAllRolesHandler | List all roles |
| POST | `/data_models/users` | CreateUserHandler | Create a user |
| PUT | `/data_models/users/:id` | UpdateUserHandler | Update a user. A tier or password change also revokes the account's sessions, in the same transaction: if the revocation fails, nothing is saved and the answer is 500 |
| DELETE | `/data_models/users/:id` | DeleteUserHandler | Delete a user |
| GET | `/files/usage` | StorageUsageHandler | All users' storage usage |
| DELETE | `/files/shared/delete/:filename` | DeleteSharedFileHandler | Delete shared file |
| GET | `/transcriber/health` | GetTranscriberHealthHandler | Transcriber health |
| GET | `/commander/health` | GetCommanderHealthHandler | Commander health |
| GET | `/voice-messages` | ListVoiceMessagesHandler | List voice messages |
| GET | `/voice-messages/:id` | GetVoiceMessageHandler | Get voice message |
| POST | `/voice-messages` | UploadVoiceMessageHandler | Upload voice message |
| DELETE | `/voice-messages/:id` | DeleteVoiceMessageHandler | Delete voice message |
| GET | `/voice-messages/:id/audio` | GetVoiceAudioHandler | Get voice audio |
| GET | `/commander/tasks` | ListCommanderTasksHandler | List tasks |
| GET | `/commander/tasks/:id` | GetCommanderTaskHandler | Get task |
| PATCH | `/commander/tasks/:id` | UpdateCommanderTaskHandler | Update task |
| DELETE | `/commander/tasks/:id` | DeleteCommanderTaskHandler | Delete task |
| POST | `/commander/process` | TriggerCommanderProcessHandler | Process voice commands |
| GET | `/commander/vocabulary` | GetCommanderVocabularyHandler | Get command vocabulary |
| GET | `/commander/notes` | ListCommanderNotesHandler | List notes |
| GET | `/commander/notes/:id` | GetCommanderNoteHandler | Get note |
| PATCH | `/commander/notes/:id` | UpdateCommanderNoteHandler | Update note |
| DELETE | `/commander/notes/:id` | DeleteCommanderNoteHandler | Delete note |

## RBAC

Six roles seeded at startup:

| Role | ID | Description |
|------|----|-------------|
| Admin | 1 | Full access |
| User | 2 | Authenticated access |
| Guest | 3 | Limited access |
| Gamer | 4 | Game-specific access |
| Deleted | 5 | Soft-deleted user |
| Trusted | 6 | Extended access (formerly "Family") |

## File Management

- Local filesystem storage at `/data/files/`
- Per-user directories: `/data/files/{user_id}/`
- Shared directory: `/data/files/shared/`
- 50 GB quota per user, 50 GB for shared storage
- Supports folders, nested paths, upload/download/delete
- Large files (video, audio, anything past the 25 MB request cap) go by an
  upload session (system_3 #15417): `POST /files/uploads` with
  `{scope, path, filename, size}` answers `{id, part_size, parts}`; each part
  is `PUT` with exactly its length, in any order, a retry rewriting the same
  bytes; `complete` checks every part arrived and answers the file's sha256.
  Parts are written under `/data/files/.uploads/<id>/`, a sibling of the
  users' and shared folders, so they count in no folder's size. Refused at
  open: an invalid name or path, a name already taken (an upload never
  replaces a file), more than 8 open sessions for the user or 64 on the site,
  the quota with every open session's declared size counted, and free space
  on `/data` falling below 100 GiB. Sessions untouched for 24 h are removed
  hourly.
- Downloads are attachments, never rendered inline: `Content-Disposition:
  attachment`, `X-Content-Type-Options: nosniff`, and
  `Content-Security-Policy: sandbox; default-src 'none'`. Range requests work,
  so a large download can resume. A folder's path answers 404.

## Game Scoring

- Word Weaver: Board submitted via POST, server finds longest valid words using locally loaded dictionary
- Generic game scores with JSONB metadata for flexible game-specific data
- Leaderboard queries with game-type filtering

## Service Proxying

The server acts as a reverse proxy to three microservices:

| Service | Default URL | Env Override | Purpose |
|---------|-------------|-------------|---------|
| Transcriber | `http://transcriber:8000` | `TRANSCRIBER_URL` | Voice-to-text |
| Commander | `http://commander:8000` | `COMMANDER_URL` | Voice command parsing |
| Translator | `http://translator:8000` | `TRANSLATOR_URL` | Language translation |

Proxy pattern: The server forwards HTTP requests and pipes responses back, preserving status codes and content types.
