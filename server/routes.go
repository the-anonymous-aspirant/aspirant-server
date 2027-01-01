package server

import (
	"fmt"
	"log"

	"aspirant-online/server/handlers"
	"aspirant-online/server/middleware"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
)

// jobsOwnerUsername is the account that owns the Jobs Member app (#4196/#4194).
// Jobs is a single-user app (vinoly's Berlin job search), so its proxy routes
// are gated to this account plus Admin rather than all-Trusted. Operator ruled
// option B (single-tenant gate, not a per-user interaction model).
const jobsOwnerUsername = "vinoly"

// pushupsOwnerUsername owns the Pappas pushup-challenge log (#4203/#4194).
// The operator ruled it robert's own private log, so its routes are gated to
// this account plus Admin — a route gate (not a per-user schema rework) because
// the log is single-user, mirroring the Jobs decision (#4196).
const pushupsOwnerUsername = "robert"

// situpsOwnerUsername owns the Pappas sit-ups log (system_3 #7992). Same
// single-tenant decision as pushups (#4203): a route gate to this account plus
// Admin over a Date-keyed log, not a per-user schema.
const situpsOwnerUsername = "robert"

// invoicesOwnerUsername owns the retroactive invoicing app (system_3 #8367):
// a third party's personal and financial data, which the operator ruled is
// for this one user plus Admin, nobody else (decision 2, c51421). The gate sits
// on the whole /invoicing group, so a route added under it cannot skip it.
// The user's existing login is vinoly, which also owns Jobs; the operator
// confirmed it on 2026-10-24 (system_3 #8633, c53249) in place of a separate
// account, which was planned and never created.
const invoicesOwnerUsername = "vinoly"

// valuationOwnerUsername owns Värdeutlåtande, the valuation statement tool
// (system_3 #14343, UX walk 2026-12-14 AM.1). The operator ruled it Jenny's,
// with an admin also let in (c87411 on #12886: "Yes, it should be dedicated
// to Jenny. But as always, the admin should be able to access it."). Until
// then its 13 routes were open to every Member. Commander keeps each caller's
// records under the X-Aspirant-User-Id the proxy sets, so the gate is the
// only check on who reaches them.
const valuationOwnerUsername = "jenny"

// valuationSmokeUserID is the passwordless Member that aspirant-deploy's
// valuation smoke mints its token for (scripts/smoke_valuation_e2e.py,
// SMOKE_USER_ID). It is admitted, by id and only while it has no password, on
// the three routes the smoke's Part B calls, and on no other (security ruling
// c91395 on system_3 #14343). It can never list, read, export or change a
// stored valuation.
const valuationSmokeUserID uint = 14

// luddeOwnerUsername owns the Ludde meal-tracker feeding log (#4195/#4194).
// The operator ruled it tied only to jenny ("Only Jenny needs this one"), so
// its routes are gated to this account plus Admin — a route gate (not a
// per-user schema rework), mirroring the Jobs (#4196) and pushups (#4203)
// single-tenant decisions. The single global feeding_times table stays as-is;
// the gate makes the existing log private to jenny rather than all-Trusted.
const luddeOwnerUsername = "jenny"

// -------------------------------------
// CORE SETUP AND INITIALIZATION
// -------------------------------------

// BuildTables initializes the database tables
func BuildTables() {
	db, err := SetupDBConnection()
	if err != nil {
		log.Fatalf("Error connecting to database: %v", err)
	}
	defer db.Close()

	if err := AutoMigrate(db); err != nil {
		log.Fatalf("Error migrating database: %v", err)
	}
	log.Println("Database tables built successfully")
}

// SetupMiddleware sets up the middleware for the Gin engine
func SetupMiddleware(r *gin.Engine) {
	r.Use(cors.New(corsConfig()))
	r.Use(gin.LoggerWithFormatter(func(param gin.LogFormatterParams) string {
		// Custom log format including role and user
		role, _ := param.Keys["role"].(string)
		user, _ := param.Keys["user_id"].(uint)
		username, _ := param.Keys["user_name"].(string)

		return fmt.Sprintf("[GIN] %v | %3d | %15s | %-7s %#v | role: %s | user: %d | username: %s\n",
			param.TimeStamp.Format("2006-01-02T15:04:05Z"),
			param.StatusCode,
			maskClientIP(param.ClientIP),
			param.Method,
			param.Path,
			role,
			user,
			username,
		)
	}))
	log.Println("Middleware set up successfully")
}

// -------------------------------------
// ROUTE REGISTRATION
// -------------------------------------

// RegisterRoutes sets up all the routes for the server
// It organizes routes by authentication level and functionality
func RegisterRoutes(router *gin.Engine, db *gorm.DB) {
	// No response is storable by a cache unless its handler says otherwise
	// (system_3 #11494). First, so it also covers what the auth middleware
	// refuses and the router's own 404. It is registered here, not in
	// SetupMiddleware, so every router built from the route table has it,
	// the tests' included.
	router.Use(middleware.NoStoreByDefault())

	// Add DB to context for all routes
	router.Use(func(c *gin.Context) {
		c.Set("db", db)
		c.Next()
	})

	// Public routes - no authentication required.
	// POST /login sits behind LoginRateLimit to throttle credential-
	// stuffing and per-IP brute force (security-finding #1380).
	// GET /login/:username was removed by the same finding — it
	// disclosed username+email+role for any username to unauth
	// callers and had no client consumers.
	router.POST("/login", middleware.LoginRateLimit(), handlers.LoginHandler)
	// POST /login/admin is the only route that issues the Admin tier while the
	// Cloudflare Access gate is on (system_3 #8798). The browser reaches it as
	// /admin/sign-in, inside the /admin Access application, so the request
	// carries the Cf-Access-Jwt-Assertion the handler checks. Same throttle as
	// /login, sharing its per-IP and per-username buckets.
	router.POST("/login/admin", middleware.LoginRateLimit(), handlers.AdminLoginHandler)
	// POST /logout is public by design: it must clear the session cookie
	// even when the token is already expired or malformed. Clearing the
	// HttpOnly auth_token cannot be done from the SPA (security-finding
	// #2589), so this route is the only way a session actually ends.
	router.POST("/logout", handlers.LogoutHandler)
	router.GET("/health", handlers.HealthCheckHandler)
	router.GET("/fetch-object/:etag", handlers.FetchObjectHandler)
	// /games/word_weaver and GET /games/scores moved to the viewer tier
	// (#5113 D1 — applications require a logged-in viewer, no longer public).
	// Bootstrap route for creating first admin user when no users exist
	router.POST("/bootstrap/admin", handlers.BootstrapUserHandler)
	// Public self-service sign-up (#5113-C1). Unauthenticated by definition —
	// the caller has no account yet. Both endpoints answer identically whether
	// or not an account exists, so neither is an existence oracle; abuse limits
	// are middleware and land in #5222.
	// PublicAuthRateLimit's variadic argument names the body fields that
	// identify a mail recipient. /signup passes both: its duplicate-signup
	// notice goes to the address on file, so an attacker who knows only a
	// victim's username can aim mail at them without ever typing their address.
	router.POST("/signup", middleware.PublicAuthRateLimit("email", "username"), handlers.SignupHandler)
	// The sign-up page reads this before rendering its form (#5289). Public
	// because its visitor has no account, and NOT behind PublicAuthRateLimit —
	// that limiter's per-IP budget is sized against the requests one person's
	// sign-up-and-recover journey costs, and a page load must not spend it. See
	// the note on GetSignupStatusHandler.
	router.GET("/signup/status", handlers.GetSignupStatusHandler)
	router.POST("/verify-email", middleware.PublicAuthRateLimit(), handlers.VerifyEmailHandler)
	// A new confirmation link for an account whose link was spent or expired
	// (system_3 #11143). Like /password/forgot it takes an address and mails
	// it, so it is limited per recipient ("email") as well as per IP, and it
	// answers one constant in the same time for every address.
	router.POST("/verify-email/resend", middleware.PublicAuthRateLimit("email"), handlers.ResendVerificationHandler)
	// Password recovery (#5113-C1). /password/forgot answers identically for a
	// known and an unknown address — it takes an address and nothing else, so a
	// distinguishable answer would make it a bulk address-membership oracle.
	// It is also an unauthenticated way to make this server send mail to an
	// address the caller picks, so #5222 gives it a per-address limit as well
	// as the per-IP one.
	router.POST("/password/forgot", middleware.PublicAuthRateLimit("email"), handlers.ForgotPasswordHandler)
	router.POST("/password/reset", middleware.PublicAuthRateLimit(), handlers.ResetPasswordHandler)

	// Authentication middleware
	authMiddleware := middleware.AuthMiddleware()

	// Viewer tier — applications (games, quizzes, Constellations play) and the
	// caller's own profile. Requires a logged-in viewer+ account; applications
	// are no longer anonymous-public (#5113 D1) and Blocked users fail the floor.
	authRoutes := router.Group("/")
	authRoutes.Use(authMiddleware)
	authRoutes.Use(handlers.RequireTier(handlers.TierViewer))
	{
		// GET /data_models/users(+/:id) enumerate every account, so they moved
		// up to the admin tier (#5113 D3) — a viewer must not read the roster.
		authRoutes.POST("/games/scores", handlers.SaveGameScoreHandler)
		// Word-finder game + score leaderboard — applications, viewer-gated
		// (#5113 D1; formerly anonymous-public on `router`).
		authRoutes.POST("/games/word_weaver", handlers.GetLongestWordsHandler)
		authRoutes.GET("/games/scores", handlers.GetGameScoresHandler)

		// Per-user scratchpad — any logged-in user gets their own text buffer,
		// scoped to the session user id (never a URL/body parameter).
		authRoutes.GET("/users/me/scratchpad", handlers.GetScratchpadHandler)
		authRoutes.PUT("/users/me/scratchpad", handlers.PutScratchpadHandler)

		// Remembered form values (system_3 #11190, §3.154): one record per
		// user per allowlisted tool, the tool's tier checked in the handler,
		// the user from the session only.
		authRoutes.GET("/users/me/form-values/:tool", handlers.GetFormValuesHandler)
		authRoutes.PUT("/users/me/form-values/:tool", handlers.PutFormValuesHandler)
		authRoutes.DELETE("/users/me/form-values/:tool", handlers.DeleteFormValuesHandler)

		// Own profile surface (#4170). Scoped to the session user_id — a
		// caller can only read/edit their own profile. Registered under
		// /profile rather than /data_models/users/me because a static `me`
		// segment would conflict with the /data_models/users/:id wildcard in
		// Gin's router. The per-user avatar-serve route takes an :id because
		// any authenticated caller may render any user's avatar (message board).
		authRoutes.GET("/profile", handlers.GetMeHandler)
		authRoutes.PATCH("/profile", handlers.PatchMeHandler)
		authRoutes.PUT("/profile/avatar", handlers.PutMeAvatarHandler)
		authRoutes.DELETE("/profile/avatar", handlers.DeleteMeAvatarHandler)
		authRoutes.GET("/data_models/users/:id/avatar", handlers.GetUserAvatarHandler)

		// Constellations companion app (epic #4587). The relationship-type
		// vocabulary is non-sensitive reference data any logged-in player needs
		// to render the board; colours come from the row, not the frontend.
		authRoutes.GET("/constellations/relationship-types", handlers.GetConstellationRelationshipTypesHandler)
		// Goal-card victory-condition deck (#4807-A1) — non-sensitive reference
		// data any player needs to render the dictionary; text and predicate
		// key come from the row.
		authRoutes.GET("/constellations/goal-cards", handlers.GetConstellationGoalCardsHandler)
		// Per-user game identity (subtask #4595-A3), scoped to the session user;
		// the icon reuses the existing avatar.
		authRoutes.GET("/constellations/profile", handlers.GetConstellationProfileHandler)
		authRoutes.PUT("/constellations/profile", handlers.PutConstellationProfileHandler)
	}

	// Viewer tier — Constellations room lifecycle (#5113-B1 / operator D2). The
	// game moves to the applications (viewer) tier so a signed-up viewer can
	// create/join/play. The per-room boundary — must be a member of THIS room,
	// creator-only for settings — stays enforced in the handlers (e.g.
	// constellation_state.go: "Only a member of the room may view its state"),
	// NOT by the tier gate, so lowering the gate to viewer does not let anyone
	// touch a room they are not in.
	constellationRoomRoutes := router.Group("/")
	constellationRoomRoutes.Use(authMiddleware)
	{
		constellationRoomRoutes.Use(handlers.RequireTier(handlers.TierViewer))

		// Constellations companion app (epic #4587) — room lifecycle. The
		// member app is Trusted/Admin gated (#4587-A1); create/join/leave a
		// game and read its live state.
		constellationRoomRoutes.POST("/constellations/rooms", handlers.CreateRoomHandler)
		constellationRoomRoutes.GET("/constellations/rooms/:code", handlers.GetRoomHandler)
		constellationRoomRoutes.POST("/constellations/rooms/:code/join", handlers.JoinRoomHandler)
		constellationRoomRoutes.POST("/constellations/rooms/:code/leave", handlers.LeaveRoomHandler)

		// Constellations room settings (#4835): the two creator-only
		// transparency toggles. Creator-only authorization is enforced
		// server-side in data_models.SetRoomReveal, not by hiding the control.
		constellationRoomRoutes.POST("/constellations/rooms/:code/settings", handlers.SetRoomSettingsHandler)

		// Constellations room live-state snapshot (#4587-D1). One aggregate
		// board read for a short-poll client; member-gated like the reads it
		// composes.
		constellationRoomRoutes.GET("/constellations/rooms/:code/state", handlers.GetRoomStateHandler)

		// Constellations room relationship-event history (#4833-A1 / #4847).
		// Oldest-first cursor pages over the #4829-A3 append-only event log,
		// scoped to the viewer's own edges like /state and /relationships
		// (#4809); member-gated. Distinct from .../relationships/history,
		// which is the caller's capped undo stack (#4599).
		constellationRoomRoutes.GET("/constellations/rooms/:code/history", handlers.GetRoomHistoryHandler)

		// Constellations relationship-graph edit API (#4587-B1). The shared
		// graph a room's members agree on; only a member of the room may edit
		// or read it (enforced in the handler on top of the Trusted gate).
		constellationRoomRoutes.GET("/constellations/rooms/:code/relationships", handlers.GetRelationshipsHandler)
		constellationRoomRoutes.POST("/constellations/rooms/:code/relationships/set", handlers.SetRelationshipHandler)
		constellationRoomRoutes.POST("/constellations/rooms/:code/relationships/clear", handlers.ClearRelationshipHandler)

		// Constellations relationship edit history (#4587-C1). Per-player
		// undo/redo over the shared graph, capped per player; the app enforces
		// no game rules (operator ruling c25775).
		constellationRoomRoutes.GET("/constellations/rooms/:code/relationships/history", handlers.GetRelationshipHistoryHandler)
		constellationRoomRoutes.POST("/constellations/rooms/:code/relationships/undo", handlers.UndoRelationshipHandler)
		constellationRoomRoutes.POST("/constellations/rooms/:code/relationships/redo", handlers.RedoRelationshipHandler)

		// Constellations goal selection (#4807-A1). A player selects their own
		// private goal card for the room; the choice appears only in that
		// player's /state (serializer-scoped), never another's. No read route —
		// a goal is read through /state, by its owner alone.
		constellationRoomRoutes.POST("/constellations/rooms/:code/goal/set", handlers.SetGoalHandler)
		constellationRoomRoutes.POST("/constellations/rooms/:code/goal/clear", handlers.ClearGoalHandler)

		// Constellations server-authoritative dice (#4587-B2). Everyone in the
		// room sees the same resolved roll; only a member may roll or read it.
		constellationRoomRoutes.GET("/constellations/rooms/:code/dice", handlers.GetDiceHandler)
		constellationRoomRoutes.POST("/constellations/rooms/:code/dice/roll", handlers.RollDiceHandler)
	}

	// Member tier — the member area: files, message board, translator, goals,
	// valuation, personal apps (#5113). (Group var kept as trustedRoutes to hold
	// the diff to the gate; it now means "member+". Constellations rooms moved to
	// the viewer group above in #5113-B1.)
	trustedRoutes := router.Group("/")
	trustedRoutes.Use(authMiddleware)
	{
		trustedRoutes.Use(handlers.RequireTier(handlers.TierMember))

		// Easter Egg Hunt
		trustedRoutes.GET("/games/easter-hunt/state", handlers.GetEasterHuntStateHandler)
		trustedRoutes.GET("/games/easter-hunt/scores", handlers.GetEasterHuntScoresHandler)
		trustedRoutes.POST("/games/easter-hunt/clicks", handlers.PostEasterHuntClickHandler)
		trustedRoutes.GET("/games/easter-hunt/cooldown", handlers.GetEasterHuntCooldownHandler)

		// Message board
		trustedRoutes.GET("/data_models/message", handlers.GetAllMessagesHandler)
		trustedRoutes.POST("/data_models/message", handlers.PostMessageHandler)

		// File management routes
		trustedRoutes.GET("/files/list", handlers.ListFilesHandler)
		trustedRoutes.GET("/files/shared/list", handlers.ListSharedFilesHandler)
		trustedRoutes.POST("/files/upload", handlers.UploadFileHandler)
		trustedRoutes.POST("/files/shared/upload", handlers.UploadSharedFileHandler)
		// Uploads of any size, in parts (system_3 #15417). nginx gives
		// /api/files/uploads/ its own body cap and no request buffering.
		trustedRoutes.POST("/files/uploads", handlers.CreateUploadSessionHandler)
		trustedRoutes.PUT("/files/uploads/:id/parts/:n", handlers.PutUploadPartHandler)
		trustedRoutes.POST("/files/uploads/:id/complete", handlers.CompleteUploadHandler)
		trustedRoutes.DELETE("/files/uploads/:id", handlers.AbortUploadHandler)
		trustedRoutes.GET("/files/download/:filename", handlers.DownloadFileHandler)
		trustedRoutes.GET("/files/shared/download/:filename", handlers.DownloadSharedFileHandler)
		trustedRoutes.DELETE("/files/delete/:filename", handlers.DeleteFileHandler)
		trustedRoutes.POST("/files/folder", handlers.CreateFolderHandler)
		trustedRoutes.POST("/files/shared/folder", handlers.CreateSharedFolderHandler)
		trustedRoutes.GET("/files/usage/me", handlers.OwnStorageUsageHandler)

		// Translator (proxied to translator service)
		trustedRoutes.GET("/translator/health", handlers.GetTranslatorHealthHandler)
		trustedRoutes.GET("/translator/languages", handlers.GetTranslatorLanguagesHandler)
		trustedRoutes.POST("/translator/languages/install", handlers.InstallTranslatorLanguageHandler)
		trustedRoutes.POST("/translator/translations", handlers.TranslateHandler)

		// Valuation Statement (proxied to commander service). Jenny's and an
		// Admin's (system_3 #14343, operator c87411 on #12886), behind the
		// Member tier: two groups on the same prefix, so every route carries
		// exactly one gate. The smoke's group admits the smoke account as well
		// (valuationSmokeUserID); the owner's group admits only Jenny and Admin.
		valuationSmoke := trustedRoutes.Group("/commander/valuation-statement", handlers.ValidateUserOrAdminOrSmokeAccount(valuationOwnerUsername, valuationSmokeUserID))
		valuation := trustedRoutes.Group("/commander/valuation-statement", handlers.ValidateUserOrAdmin(valuationOwnerUsername))

		valuation.POST("/extract", handlers.PostCommanderValuationExtractHandler)
		// Async extraction (#5977/#5973): submit returns a job id, poll for the
		// result. Both are on the smoke's journey (Part B).
		valuationSmoke.POST("/extract-async", handlers.PostCommanderValuationExtractAsyncHandler)
		valuationSmoke.GET("/jobs/:id", handlers.GetCommanderValuationJobHandler)
		// The OCR pre-flight (#5915). Its route was missing, so every client call
		// 404'd into the silent fallback and the announcement never ran in prod
		// (#5920). The smoke's Part B calls it first.
		valuationSmoke.POST("/decide", handlers.PostCommanderValuationDecideHandler)
		valuation.POST("/generate", handlers.PostCommanderValuationGenerateHandler)
		// operator-defaults is a user's OWN appraiser identity (#5924). It used to
		// be one shared global record, which is why #3182 gated the write to Admin
		// (a #3096 follow-up: any Trusted user could rewrite the identity every
		// other user's documents were signed with). Commander now scopes both the
		// READ and the WRITE by the forge-proof X-Aspirant-User-Id the proxy sets,
		// so there is no shared record to corrupt. (The GET was itself missing
		// until #5920.)
		valuation.GET("/operator-defaults", handlers.GetCommanderValuationOperatorDefaultsHandler)
		valuation.PUT("/operator-defaults", handlers.PutCommanderValuationOperatorDefaultsHandler)

		// Valuation Statement — processed-valuations store ('Tidigare värderingar' tab).
		// export.csv is registered BEFORE the :id route so the literal path segment wins
		// over the wildcard param matcher.
		valuation.POST("/processed", handlers.PostCommanderValuationProcessedHandler)
		valuation.GET("/processed", handlers.ListCommanderValuationProcessedHandler)
		valuation.GET("/processed/export.csv", handlers.ExportCommanderValuationProcessedCsvHandler)
		valuation.GET("/processed/:id", handlers.GetCommanderValuationProcessedHandler)
		valuation.PATCH("/processed/:id", handlers.UpdateCommanderValuationProcessedHandler)
		valuation.DELETE("/processed/:id", handlers.DeleteCommanderValuationProcessedHandler)

		// (The all-Trusted POST /upload was removed in system_3 #8657: it had
		// no client caller and let any Member name the storage key. Uploads
		// into the asset store are Admin-only via POST /assets/upload below.)

		// Ludde meal tracker — feeding times. Owned by jenny (#4195/#4194): the
		// operator ruled it a single-user app ("Only Jenny needs this one"), so
		// the routes are gated to the jenny account plus Admin, not all-Trusted.
		// The single global feeding_times table stays as-is (option B —
		// single-tenant gate, no per-user schema rework), mirroring Jobs/#4196.
		trustedRoutes.GET("/data_models/ludde_feeding_times", handlers.ValidateUserOrAdmin(luddeOwnerUsername), handlers.GetAllFeedingTimesHandler)
		trustedRoutes.GET("/data_models/ludde_feeding_times/:id", handlers.ValidateUserOrAdmin(luddeOwnerUsername), handlers.GetFeedingTimeHandler)
		trustedRoutes.POST("/data_models/ludde_feeding_times", handlers.ValidateUserOrAdmin(luddeOwnerUsername), handlers.AddFeedingTimeHandler)
		trustedRoutes.DELETE("/data_models/ludde_feeding_times/:id", handlers.ValidateUserOrAdmin(luddeOwnerUsername), handlers.DeleteFeedingTimeHandler)

		// Goal Mapper — Trees
		trustedRoutes.POST("/goals/trees", handlers.CreateTreeHandler)
		trustedRoutes.GET("/goals/trees", handlers.ListTreesHandler)
		trustedRoutes.GET("/goals/trees/:id", handlers.GetTreeHandler)
		trustedRoutes.PATCH("/goals/trees/:id", handlers.UpdateTreeHandler)
		trustedRoutes.DELETE("/goals/trees/:id", handlers.DeleteTreeHandler)

		// Goal Mapper — Session Lock
		trustedRoutes.POST("/goals/trees/:id/open", handlers.OpenTreeForEditingHandler)
		trustedRoutes.POST("/goals/trees/:id/take-over", handlers.TakeOverTreeEditingHandler)
		trustedRoutes.POST("/goals/trees/:id/release", handlers.ReleaseTreeEditingHandler)

		// Goal Mapper — Nodes
		trustedRoutes.POST("/goals/trees/:id/nodes", handlers.CreateNodeHandler)
		trustedRoutes.GET("/goals/trees/:id/nodes", handlers.ListNodesHandler)
		trustedRoutes.GET("/goals/trees/:id/nodes/:node_id", handlers.GetNodeHandler)
		trustedRoutes.PATCH("/goals/trees/:id/nodes/:node_id", handlers.UpdateNodeHandler)
		trustedRoutes.DELETE("/goals/trees/:id/nodes/:node_id", handlers.DeleteNodeHandler)
		trustedRoutes.POST("/goals/trees/:id/nodes/:node_id/complete", handlers.CompleteNodeHandler)
		trustedRoutes.POST("/goals/trees/:id/nodes/:node_id/uncomplete", handlers.UncompleteNodeHandler)

		// Goal Mapper — Comments
		trustedRoutes.POST("/goals/nodes/:node_id/comments", handlers.CreateCommentHandler)
		trustedRoutes.GET("/goals/nodes/:node_id/comments", handlers.ListCommentsHandler)
		trustedRoutes.PATCH("/goals/comments/:id", handlers.UpdateCommentHandler)
		trustedRoutes.DELETE("/goals/comments/:id", handlers.DeleteCommentHandler)

		// Pappas armhävningar — 60-day pushup challenge. Robert's own private
		// log (#4203/#4194): the operator ruled it single-user, so the routes
		// are gated to the robert account plus Admin (same gate as Jobs/#4196).
		// The single Date-keyed challenge log stays as-is — no schema change; the
		// gate makes the existing log private to robert rather than all-Trusted.
		trustedRoutes.GET("/pushups/entries", handlers.ValidateUserOrAdmin(pushupsOwnerUsername), handlers.GetPushupEntriesHandler)
		trustedRoutes.PATCH("/pushups/entries/:date", handlers.ValidateUserOrAdmin(pushupsOwnerUsername), handlers.PatchPushupEntryHandler)
		trustedRoutes.GET("/pushups/milestones", handlers.ValidateUserOrAdmin(pushupsOwnerUsername), handlers.GetPushupMilestonesHandler)

		// Pappas sit-ups — 57-day challenge, 2026-10-18..2026-12-13 (#7992).
		// Robert's own private log behind the same robert+Admin gate as pushups.
		trustedRoutes.GET("/situps/entries", handlers.ValidateUserOrAdmin(situpsOwnerUsername), handlers.GetSitupEntriesHandler)
		trustedRoutes.PATCH("/situps/entries/:date", handlers.ValidateUserOrAdmin(situpsOwnerUsername), handlers.PatchSitupEntryHandler)

		// The Christmas cards' Play (system_3 #13666): the player's account
		// and Admin, gated once at the group, as Invoicing is. Play never
		// returns a word; Control (Admin only, below) does.
		christmasPlay := trustedRoutes.Group("/christmas", handlers.ValidateUserOrAdmin(handlers.ChristmasPlayerUsername))
		christmasPlay.GET("/play", handlers.GetChristmasPlayHandler)
		christmasPlay.GET("/cards/:n/picture", handlers.GetChristmasPictureHandler)
		christmasPlay.POST("/cards/:n/answer", handlers.PostChristmasAnswerHandler)

		// Invoicing (#8367) — owner + Admin only, gated once at the group.
		// Each signed-in user keeps their own book (#10054): RequireInvoicingUser
		// refuses a request with no user, whose reads would reach unowned rows.
		invoicing := trustedRoutes.Group("/invoicing", handlers.ValidateUserOrAdmin(invoicesOwnerUsername), handlers.RequireInvoicingUser())
		invoicing.GET("/profile", handlers.GetInvoicingProfileHandler)
		invoicing.PUT("/profile", handlers.PutInvoicingProfileHandler)
		invoicing.GET("/profile/logo", handlers.GetInvoicingLogoHandler)
		invoicing.PUT("/profile/logo", handlers.PutInvoicingLogoHandler)
		invoicing.DELETE("/profile/logo", handlers.DeleteInvoicingLogoHandler)
		invoicing.GET("/clients", handlers.ListInvoicingClientsHandler)
		invoicing.POST("/clients", handlers.CreateInvoicingClientHandler)
		invoicing.PUT("/clients/:id", handlers.UpdateInvoicingClientHandler)
		invoicing.DELETE("/clients/:id", handlers.DeleteInvoicingClientHandler)
		invoicing.GET("/audit-events", handlers.ListInvoicingAuditEventsHandler)
		invoicing.POST("/payments/import", handlers.ImportPayPalPaymentsHandler)
		invoicing.GET("/paypal-rows", handlers.ListPayPalRowsHandler)
		invoicing.POST("/payments/import-n26/parse", handlers.ImportN26ParseHandler)
		invoicing.POST("/payments/import-n26/confirm", handlers.ImportN26ConfirmHandler)
		invoicing.GET("/payments", handlers.ListInvoicingPaymentsHandler)
		invoicing.PATCH("/payments/:id", handlers.PatchInvoicingPaymentHandler)
		invoicing.POST("/payments/manual", handlers.CreateManualPaymentHandler)
		invoicing.GET("/payers/candidates", handlers.ListPayerCandidatesHandler)
		invoicing.POST("/payers", handlers.AddPayersHandler)
		invoicing.GET("/expenses", handlers.ListInvoicingExpensesHandler)
		invoicing.POST("/expenses/manual", handlers.CreateManualExpenseHandler)
		invoicing.POST("/expenses/import-n26/confirm", handlers.ImportN26ExpensesConfirmHandler)
		// Remove, restore and delete for good (system_3 #10555-A2, design
		// §3.143 Decision 6): bulk forms take {"ids": [...]}, single forms the
		// path id; both are all or nothing. Purge is the only way to delete a
		// payment or an expense: the legacy DELETE /payments/:id and
		// /expenses/:id are retired (system_3 #10647-A2).
		for _, a := range []string{"remove", "restore", "purge"} {
			invoicing.POST("/payments/"+a, handlers.PaymentsRowActionHandler(a))
			invoicing.POST("/payments/:id/"+a, handlers.PaymentsRowActionHandler(a))
			invoicing.POST("/expenses/"+a, handlers.ExpensesRowActionHandler(a))
			invoicing.POST("/expenses/:id/"+a, handlers.ExpensesRowActionHandler(a))
		}
		invoicing.PATCH("/expenses/:id", handlers.PatchInvoicingExpenseHandler)
		invoicing.PUT("/expenses/:id/receipt", handlers.PutInvoicingExpenseReceiptHandler)
		invoicing.GET("/expenses/:id/receipt", handlers.GetInvoicingExpenseReceiptHandler)
		invoicing.DELETE("/expenses/:id/receipt", handlers.DeleteInvoicingExpenseReceiptHandler)
		invoicing.GET("/expense-categories", handlers.ListInvoicingExpenseCategoriesHandler)
		invoicing.POST("/expense-categories", handlers.CreateExpenseCategoryHandler)
		// Remove and restore one of zir own categories (system_3 #11579).
		invoicing.POST("/expense-categories/:id/remove", handlers.ExpenseCategoryActionHandler("remove"))
		invoicing.POST("/expense-categories/:id/restore", handlers.ExpenseCategoryActionHandler("restore"))
		// What the Book counts, and zir presets (system_3 #10555-A3, design
		// §3.143 Decision 8).
		invoicing.GET("/book/selection", handlers.GetInvoicingBookSelectionHandler)
		invoicing.PUT("/book/selection", handlers.PutInvoicingBookSelectionHandler)
		invoicing.POST("/book/presets", handlers.CreateInvoicingBookPresetHandler)
		invoicing.PUT("/book/presets/:id", handlers.UpdateInvoicingBookPresetHandler)
		invoicing.DELETE("/book/presets/:id", handlers.DeleteInvoicingBookPresetHandler)
		invoicing.POST("/expenses/import-paypal/confirm", handlers.ImportPayPalExpensesConfirmHandler)
		invoicing.GET("/export/book-report.csv", handlers.ExportBookReportHandler)
		invoicing.GET("/invoices", handlers.ListInvoicesHandler)
		invoicing.POST("/invoices", handlers.CreateInvoiceDraftHandler)
		invoicing.POST("/invoices/generate", handlers.GenerateInvoiceDraftsHandler)
		invoicing.GET("/invoices/:id", handlers.GetInvoiceHandler)
		invoicing.PUT("/invoices/:id", handlers.UpdateInvoiceDraftHandler)
		invoicing.DELETE("/invoices/:id", handlers.DeleteInvoiceDraftHandler)
		invoicing.POST("/invoices/:id/issue", handlers.IssueInvoiceHandler)
		invoicing.POST("/invoices/:id/cancel", handlers.CancelInvoiceHandler)
		invoicing.GET("/invoices/:id/pdf", handlers.GetInvoicePDFHandler)
		invoicing.GET("/export/invoices.csv", handlers.ExportAllInvoicesCSVHandler)
		invoicing.GET("/export/clients.csv", handlers.ExportClientsCSVHandler)
		invoicing.GET("/export/invoices.zip", handlers.ExportInvoicesZipHandler)
		invoicing.GET("/export/invoices-merged.pdf", handlers.ExportInvoicesMergedPDFHandler)
		// A posted PDF as one image or an images-only PDF at or under a size (#13292).
		invoicing.POST("/export/image", handlers.ExportInvoicingImageHandler)
		invoicing.GET("/validation", handlers.GetInvoicingValidationHandler)

		// Jobs overview (proxied to aspirant-browser /api/jobs* — the
		// deduplicated Berlin part-time English-job feed). Owned by vinoly
		// (#4196/#4194): a single-user Member app, so it is gated to the vinoly
		// account plus Admin, not all-Trusted. The shared feed + global
		// hide/save state stay as-is (operator ruled option B — single-tenant
		// gate, no per-user interaction model).
		trustedRoutes.Any("/jobs", handlers.ValidateUserOrAdmin(jobsOwnerUsername), handlers.JobsProxyHandler)
		trustedRoutes.Any("/jobs/*path", handlers.ValidateUserOrAdmin(jobsOwnerUsername), handlers.JobsProxyHandler)
	}

	// Admin-specific routes
	adminRoutes := router.Group("/")
	adminRoutes.Use(authMiddleware)
	{
		adminRoutes.Use(handlers.RequireTier(handlers.TierAdmin))
		adminRoutes.GET("/assets", handlers.ListAssetsHandler)
		adminRoutes.POST("/assets/upload", handlers.UploadImageHandler)
		adminRoutes.DELETE("/assets", handlers.DeleteAssetHandler)
		adminRoutes.GET("/data_models/roles", handlers.GetAllRolesHandler)
		// Reading the full user roster / a single account moved up from the
		// viewer tier (#5113 D3) — a signed-up viewer must not enumerate users.
		adminRoutes.GET("/data_models/users", handlers.GetAllUsersHandler)
		adminRoutes.GET("/data_models/users/:id", handlers.GetUserHandler)
		adminRoutes.POST("/data_models/users", handlers.CreateUserHandler)
		adminRoutes.PUT("/data_models/users/:id", handlers.UpdateUserHandler)
		adminRoutes.DELETE("/data_models/users/:id", handlers.DeleteUserHandler)
		// Sign-up kill-switch (#5289). The admin write half; the public read
		// half is GET /signup/status above. Enforcement is in SignupHandler.
		adminRoutes.PUT("/settings/signup", handlers.PutSignupSettingHandler)
		adminRoutes.GET("/files/usage", handlers.StorageUsageHandler)
		adminRoutes.DELETE("/files/shared/delete/:filename", handlers.DeleteSharedFileHandler)

		// Service health proxies
		adminRoutes.GET("/transcriber/health", handlers.GetTranscriberHealthHandler)
		adminRoutes.GET("/commander/health", handlers.GetCommanderHealthHandler)

		// Voice messages (proxied to transcriber service)
		adminRoutes.GET("/voice-messages", handlers.ListVoiceMessagesHandler)
		adminRoutes.GET("/voice-messages/:id", handlers.GetVoiceMessageHandler)
		adminRoutes.POST("/voice-messages", handlers.UploadVoiceMessageHandler)
		adminRoutes.DELETE("/voice-messages/:id", handlers.DeleteVoiceMessageHandler)
		adminRoutes.GET("/voice-messages/:id/audio", handlers.GetVoiceAudioHandler)

		// Commander (proxied to commander service)
		adminRoutes.GET("/commander/tasks", handlers.ListCommanderTasksHandler)
		adminRoutes.GET("/commander/tasks/:id", handlers.GetCommanderTaskHandler)
		adminRoutes.PATCH("/commander/tasks/:id", handlers.UpdateCommanderTaskHandler)
		adminRoutes.DELETE("/commander/tasks/:id", handlers.DeleteCommanderTaskHandler)
		adminRoutes.POST("/commander/process", handlers.TriggerCommanderProcessHandler)
		adminRoutes.GET("/commander/vocabulary", handlers.GetCommanderVocabularyHandler)

		// (operator-defaults PUT moved to trustedRoutes in #5924: identity is now
		// per-user and scoped by the proxy's forge-proof caller header, so it is no
		// longer a shared record needing the #3182 Admin gate.)

		// Commander notes (proxied to commander service)
		adminRoutes.GET("/commander/notes", handlers.ListCommanderNotesHandler)
		adminRoutes.GET("/commander/notes/:id", handlers.GetCommanderNoteHandler)
		adminRoutes.PATCH("/commander/notes/:id", handlers.UpdateCommanderNoteHandler)
		adminRoutes.DELETE("/commander/notes/:id", handlers.DeleteCommanderNoteHandler)

		// System monitoring (proxied to monitor sidecar + local DB stats)
		adminRoutes.GET("/system/health", handlers.GetMonitorHealthHandler)
		adminRoutes.GET("/system/containers", handlers.GetMonitorContainersHandler)
		adminRoutes.GET("/system/disk", handlers.GetMonitorDiskHandler)
		adminRoutes.GET("/system/db-stats", handlers.GetDBStatsHandler)
		adminRoutes.GET("/system/service-usage", handlers.GetServiceUsageHandler)
		adminRoutes.POST("/system/containers/:name/start", handlers.PostContainerStartHandler)
		adminRoutes.POST("/system/containers/:name/stop", handlers.PostContainerStopHandler)

		// Failed invoice-import uploads (system_3 #10536): Admin-tier only,
		// never the /invoicing group -- these are the owner's own uploaded
		// bank documents, kept for the operator, not for zir (security ruling
		// c65222 §2). The path deliberately does not start with "/invoicing/"
		// either: TestInvoicingRoutes_OnlyOwnerAndAdminPassTheGate treats that
		// whole prefix as owner-or-Admin by convention, which this is not.
		adminRoutes.GET("/admin/invoicing/import-failures", handlers.ListImportFailuresHandler)
		adminRoutes.GET("/admin/invoicing/import-failures/:id/download", handlers.DownloadImportFailureHandler)

		// Advisor (proxied to advisor service)
		adminRoutes.GET("/advisor/health", handlers.GetAdvisorHealthHandler)
		adminRoutes.GET("/advisor/sources", handlers.GetAdvisorSourcesHandler)
		adminRoutes.POST("/advisor/query", handlers.QueryAdvisorHandler)
		adminRoutes.GET("/advisor/documents", handlers.ListAdvisorDocumentsHandler)
		adminRoutes.GET("/advisor/documents/:id", handlers.GetAdvisorDocumentHandler)
		adminRoutes.GET("/advisor/documents/:id/chunks", handlers.GetAdvisorDocumentChunksHandler)
		adminRoutes.POST("/advisor/documents", handlers.UploadAdvisorDocumentHandler)
		adminRoutes.DELETE("/advisor/documents/:id", handlers.DeleteAdvisorDocumentHandler)
		adminRoutes.POST("/advisor/documents/:id/reprocess", handlers.ReprocessAdvisorDocumentHandler)
		adminRoutes.POST("/advisor/laws", handlers.IngestAdvisorLawsHandler)

		// Browser flows (proxied to aspirant-browser JSON API)
		adminRoutes.Any("/browser-flows", handlers.BrowserProxyHandler)
		adminRoutes.Any("/browser-flows/*path", handlers.BrowserProxyHandler)

		// Internal subrequest target for nginx auth_request. Wraps the
		// admin auth+role chain in a 200-vs-401/403 gate so nginx can
		// protect upstreams (e.g. aspirant-browser matrix HTML) without
		// each service re-implementing JWT parsing. Its 200 names the
		// caller in handlers.SubjectHeader (system_3 #14181).
		adminRoutes.GET("/internal/verify-admin", handlers.VerifyAdminHandler)

		// Easter Egg Hunt admin
		adminRoutes.POST("/games/easter-hunt/admin/reset", handlers.PostEasterHuntResetHandler)
		adminRoutes.GET("/games/easter-hunt/admin/reveal", handlers.GetEasterHuntRevealHandler)

		// Constellations card editor (system_3 #8634): an admin-only app
		// (operator decision 1), so every /cardgen/* route sits in this group
		// and the cardgen gate tests walk the whole prefix. #8643 is the
		// types, templates and versions API; #8642 adds the asset store under
		// the same prefix.
		cardgen := adminRoutes.Group("/cardgen")
		{
			cardgen.GET("/types", handlers.ListCardTypesHandler)
			cardgen.POST("/types", handlers.CreateCardTypeHandler)
			cardgen.PUT("/types/:id", handlers.UpdateCardTypeHandler)
			cardgen.GET("/templates", handlers.ListCardTemplatesHandler)
			cardgen.POST("/templates", handlers.CreateCardTemplateHandler)
			cardgen.GET("/templates/:id", handlers.GetCardTemplateHandler)
			cardgen.PUT("/templates/:id", handlers.UpdateCardTemplateHandler)
			cardgen.DELETE("/templates/:id", handlers.DeleteCardTemplateHandler)
			cardgen.GET("/templates/:id/versions", handlers.ListCardTemplateVersionsHandler)
			cardgen.POST("/templates/:id/versions", handlers.CreateCardTemplateVersionHandler)
			cardgen.POST("/templates/:id/versions/:n/restore", handlers.RestoreCardTemplateVersionHandler)
			cardgen.GET("/templates/:id/resolved", handlers.ResolveCardTemplateHandler)
			cardgen.POST("/assets", handlers.UploadCardAssetHandler)
			cardgen.GET("/assets", handlers.ListCardAssetsHandler)
			cardgen.GET("/assets/:id", handlers.GetCardAssetHandler)
			cardgen.GET("/assets/:id/content", handlers.GetCardAssetContentHandler)
			cardgen.GET("/assets/:id/usage", handlers.GetCardAssetUsageHandler)
			cardgen.DELETE("/assets/:id", handlers.DeleteCardAssetHandler)
			cardgen.GET("/export-profiles", handlers.ListCardExportProfilesHandler)
			cardgen.POST("/export-profiles", handlers.CreateCardExportProfileHandler)
			cardgen.GET("/export-profiles/:id", handlers.GetCardExportProfileHandler)
			cardgen.PUT("/export-profiles/:id", handlers.UpdateCardExportProfileHandler)
			cardgen.DELETE("/export-profiles/:id", handlers.DeleteCardExportProfileHandler)
			cardgen.GET("/cards", handlers.ListCardsHandler)
			cardgen.POST("/cards", handlers.CreateCardHandler)
			cardgen.GET("/cards/:id", handlers.GetCardHandler)
			cardgen.PUT("/cards/:id", handlers.UpdateCardHandler)
			cardgen.DELETE("/cards/:id", handlers.DeleteCardHandler)
			cardgen.GET("/cards/:id/versions", handlers.ListCardVersionsHandler)
			cardgen.POST("/cards/:id/versions", handlers.CreateCardVersionHandler)
			cardgen.POST("/cards/:id/versions/:n/restore", handlers.RestoreCardVersionHandler)
			cardgen.GET("/cards/:id/resolved", handlers.ResolveCardHandler)
		}

		// The Christmas cards' Control (system_3 #12582, #13666): Admin only.
		// It returns the words. Play is in the member group, for the player
		// and Admin. The Christmas gate test walks the whole /christmas prefix.
		christmas := adminRoutes.Group("/christmas")
		{
			christmas.GET("/control", handlers.GetChristmasControlHandler)
			christmas.GET("/control/cards/:n/picture", handlers.GetChristmasControlPictureHandler)
			christmas.PUT("/control/cards/:n/word", handlers.PutChristmasWordHandler)
			christmas.PUT("/control/cards/:n/picture", handlers.PutChristmasPictureHandler)
			christmas.PUT("/control/sentence", handlers.PutChristmasSentenceHandler)
			christmas.PUT("/control/opens", handlers.PutChristmasOpensHandler)
			christmas.POST("/control/reset", handlers.PostChristmasResetHandler)
		}
	}

	log.Println("Routes registered successfully")
}
