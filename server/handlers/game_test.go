package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aspirant-online/server/data_models"

	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
	_ "github.com/jinzhu/gorm/dialects/sqlite"
)

func newGameTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}
	db.AutoMigrate(&data_models.Role{}, &data_models.User{}, &data_models.UserDisplayName{}, &data_models.GameScore{})
	return db
}

// The public /games/scores leaderboard is unauthenticated (routes.go), so it
// must publish the display name, never the login username — otherwise it hands
// anonymous callers a valid username list (security-finding #3094).
func TestGameScoresEmitsDisplayNameNotLoginUsername(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := newGameTestDB(t)
	defer db.Close()

	role := data_models.Role{RoleName: "Admin", RoleDescription: "Administrator"}
	if err := db.Create(&role).Error; err != nil {
		t.Fatalf("failed to seed role: %v", err)
	}

	// The AfterCreate hook opens a display row = "login_secret"; then we switch
	// the public display name so it deliberately differs from the credential.
	user := data_models.User{Username: "login_secret", Email: "hero@example.com", RoleID: role.ID}
	if err := db.Create(&user).Error; err != nil {
		t.Fatalf("failed to seed user: %v", err)
	}
	if err := data_models.SetDisplayName(db, user.ID, "PublicHero"); err != nil {
		t.Fatalf("failed to set display name: %v", err)
	}

	score := data_models.GameScore{UserID: int(user.ID), Game: "word_weaver", Score: 42}
	if err := db.Create(&score).Error; err != nil {
		t.Fatalf("failed to seed score: %v", err)
	}

	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("db", db); c.Next() })
	router.GET("/games/scores", GetGameScoresHandler)

	req, _ := http.NewRequest(http.MethodGet, "/games/scores?game=word_weaver", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	var resp struct {
		Items []map[string]interface{} `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode response: %v (body=%s)", err, w.Body.String())
	}
	if len(resp.Items) != 1 {
		t.Fatalf("expected 1 leaderboard row, got %d (body=%s)", len(resp.Items), w.Body.String())
	}

	got := resp.Items[0]["username"]
	if got != "PublicHero" {
		t.Errorf("leaderboard username = %v, want the display name %q", got, "PublicHero")
	}
	if got == "login_secret" {
		t.Errorf("leaderboard leaked the login username %q", "login_secret")
	}
}

// --- Per-game boards (system_3 #15472): Ice Breaker ranks fewest moves first,
// one board per level and per played seed, each player's best run only. Every
// other game keeps the original board: every row, highest score first.

type boardRow struct {
	Username string `json:"username"`
	Score    int    `json:"score"`
	Mode     string `json:"mode"`
}

type boardResp struct {
	Items []boardRow `json:"items"`
	Total int64      `json:"total"`
}

// seedPlayers creates one user per name; the AfterCreate hook makes each name
// the player's display name, which is what the board publishes.
func seedPlayers(t *testing.T, db *gorm.DB, names ...string) map[string]uint {
	t.Helper()
	role := data_models.Role{RoleName: "Viewer", RoleDescription: "Viewer"}
	if err := db.Create(&role).Error; err != nil {
		t.Fatalf("failed to seed role: %v", err)
	}
	ids := map[string]uint{}
	for _, n := range names {
		u := data_models.User{Username: n, Email: n + "@example.com", RoleID: role.ID}
		if err := db.Create(&u).Error; err != nil {
			t.Fatalf("failed to seed user %s: %v", n, err)
		}
		ids[n] = u.ID
	}
	return ids
}

// seedScore inserts rows in call order, so a later call is a later row.
func seedScore(t *testing.T, db *gorm.DB, userID uint, game, mode string, score int) {
	t.Helper()
	s := data_models.GameScore{UserID: int(userID), Game: game, Mode: mode, Score: score}
	if err := db.Create(&s).Error; err != nil {
		t.Fatalf("failed to seed score: %v", err)
	}
}

func boardRouter(db *gorm.DB, userID uint) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("db", db); c.Set("user_id", userID); c.Next() })
	router.GET("/games/scores", GetGameScoresHandler)
	router.POST("/games/scores", SaveGameScoreHandler)
	return router
}

func getBoard(t *testing.T, router *gin.Engine, query string) (int, boardResp) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "/games/scores?"+query, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	var resp boardResp
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to decode board: %v (body=%s)", err, w.Body.String())
		}
	}
	return w.Code, resp
}

func postScore(router *gin.Engine, body string) *httptest.ResponseRecorder {
	req, _ := http.NewRequest(http.MethodPost, "/games/scores", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func names(rows []boardRow) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, fmt.Sprintf("%s:%d", r.Username, r.Score))
	}
	return out
}

func TestIceBreakerBoardRanksEachPlayersFewestMovesFirst(t *testing.T) {
	db := newGameTestDB(t)
	defer db.Close()
	p := seedPlayers(t, db, "ada", "bo", "cy")
	// ada improves from 9 to 5, then plays a worse 7; bo plays once; cy plays
	// 6 twice. Another level's row and another game's row must not leak in.
	seedScore(t, db, p["ada"], "ice_breaker", "level-3", 9)
	seedScore(t, db, p["bo"], "ice_breaker", "level-3", 8)
	seedScore(t, db, p["ada"], "ice_breaker", "level-3", 5)
	seedScore(t, db, p["cy"], "ice_breaker", "level-3", 6)
	seedScore(t, db, p["ada"], "ice_breaker", "level-3", 7)
	seedScore(t, db, p["cy"], "ice_breaker", "level-3", 6)
	seedScore(t, db, p["bo"], "ice_breaker", "level-4", 1)
	seedScore(t, db, p["bo"], "word_weaver", "level-3", 2)

	code, board := getBoard(t, boardRouter(db, p["ada"]), "game=ice_breaker&mode=level-3")
	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	got := strings.Join(names(board.Items), " ")
	if want := "ada:5 cy:6 bo:8"; got != want {
		t.Errorf("board = %q, want %q (ascending, one best row per player)", got, want)
	}
	if board.Total != 3 {
		t.Errorf("total = %d, want 3 players", board.Total)
	}
}

func TestIceBreakerBoardTieGoesToTheEarlierRun(t *testing.T) {
	db := newGameTestDB(t)
	defer db.Close()
	p := seedPlayers(t, db, "late", "early")
	seedScore(t, db, p["early"], "ice_breaker", "seed-penguin", 4)
	seedScore(t, db, p["late"], "ice_breaker", "seed-penguin", 4)

	_, board := getBoard(t, boardRouter(db, p["late"]), "game=ice_breaker&mode=seed-penguin")
	if got := strings.Join(names(board.Items), " "); got != "early:4 late:4" {
		t.Errorf("board = %q, want the earlier run first", got)
	}
}

func TestOtherGamesKeepEveryRowHighestFirst(t *testing.T) {
	db := newGameTestDB(t)
	defer db.Close()
	p := seedPlayers(t, db, "ada", "bo")
	seedScore(t, db, p["ada"], "word_weaver", "daily", 10)
	seedScore(t, db, p["ada"], "word_weaver", "daily", 30)
	seedScore(t, db, p["bo"], "word_weaver", "daily", 20)

	router := boardRouter(db, p["ada"])
	for _, q := range []string{"game=word_weaver&mode=daily", "game=word_weaver"} {
		code, board := getBoard(t, router, q)
		if code != http.StatusOK {
			t.Fatalf("%s: expected 200, got %d", q, code)
		}
		if got := strings.Join(names(board.Items), " "); got != "ada:30 bo:20 ada:10" {
			t.Errorf("%s: board = %q, want every row, highest first", q, got)
		}
		if board.Total != 3 {
			t.Errorf("%s: total = %d, want 3 rows", q, board.Total)
		}
	}
}

func TestIceBreakerBoardRefusesAModeThatNamesNoBoard(t *testing.T) {
	db := newGameTestDB(t)
	defer db.Close()
	p := seedPlayers(t, db, "ada")
	router := boardRouter(db, p["ada"])

	bad := []string{
		"", "level-0", "level-11", "level-01", "level-", "Level-3", "seed-",
		"seed-" + strings.Repeat("a", 25), "seed-a%20b", "seed-%3Cb%3E", "seed-%C3%A9",
		"seed-abc%0A", "other",
	}
	for _, m := range bad {
		if code, _ := getBoard(t, router, "game=ice_breaker&mode="+m); code != http.StatusBadRequest {
			t.Errorf("GET mode %q: got %d, want 400", m, code)
		}
	}
	good := []string{"level-1", "level-9", "level-10", "seed-a", "seed-Pen_gu-1n", "seed-" + strings.Repeat("Z", 24)}
	for _, m := range good {
		if code, _ := getBoard(t, router, "game=ice_breaker&mode="+m); code != http.StatusOK {
			t.Errorf("GET mode %q: got %d, want 200", m, code)
		}
	}
}

func TestIceBreakerSubmitValidatesModeAndMoveCount(t *testing.T) {
	db := newGameTestDB(t)
	defer db.Close()
	p := seedPlayers(t, db, "ada")
	router := boardRouter(db, p["ada"])

	refused := []string{
		`{"game":"ice_breaker","mode":"level-11","score":5}`,
		`{"game":"ice_breaker","mode":"","score":5}`,
		`{"game":"ice_breaker","mode":"seed-<b>","score":5}`,
		`{"game":"ice_breaker","mode":"level-2","score":0}`,
	}
	for _, b := range refused {
		w := postScore(router, b)
		if w.Code != http.StatusBadRequest {
			t.Errorf("POST %s: got %d, want 400", b, w.Code)
		}
		if strings.Contains(w.Body.String(), "<b>") {
			t.Errorf("POST %s: the refusal echoed the submitted mode: %s", b, w.Body.String())
		}
	}
	var n int
	db.Model(&data_models.GameScore{}).Count(&n)
	if n != 0 {
		t.Fatalf("refused submissions stored %d rows", n)
	}

	for _, b := range []string{
		`{"game":"ice_breaker","mode":"level-2","score":1}`,
		`{"game":"ice_breaker","mode":"seed-penguin","score":12}`,
		// Games with no rule are unchanged: any mode, a zero score.
		`{"game":"word_weaver","mode":"anything at all","score":0}`,
	} {
		if w := postScore(router, b); w.Code != http.StatusOK {
			t.Errorf("POST %s: got %d, want 200 (%s)", b, w.Code, w.Body.String())
		}
	}
	db.Model(&data_models.GameScore{}).Count(&n)
	if n != 3 {
		t.Errorf("stored %d rows, want 3", n)
	}
}

// TestIceBreakerBoardHandlesOnePlayersManyRows bounds how long the
// leaderboard GET may take when one player has many rows on one board, to
// guard the best-row-per-player ranking query's performance at scale.
func TestIceBreakerBoardHandlesOnePlayersManyRows(t *testing.T) {
	db := newGameTestDB(t)
	defer db.Close()
	p := seedPlayers(t, db, "grinder", "ada", "bo")
	seedScore(t, db, p["ada"], "ice_breaker", "level-5", 50)
	seedScore(t, db, p["bo"], "ice_breaker", "level-5", 60)

	const rows = 4000
	tx := db.Begin()
	for i := 1; i <= rows; i++ {
		if err := tx.Create(&data_models.GameScore{
			UserID: int(p["grinder"]), Game: "ice_breaker", Mode: "level-5", Score: rows - i + 1,
		}).Error; err != nil {
			t.Fatalf("seeding row %d: %v", i, err)
		}
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatalf("commit seed rows: %v", err)
	}

	router := boardRouter(db, p["grinder"])
	start := time.Now()
	code, board := getBoard(t, router, "game=ice_breaker&mode=level-5")
	elapsed := time.Since(start)

	if code != http.StatusOK {
		t.Fatalf("expected 200, got %d", code)
	}
	if board.Total != 3 {
		t.Fatalf("total = %d, want 3 players (grinder, ada, bo)", board.Total)
	}
	got := strings.Join(names(board.Items), " ")
	if want := "grinder:1 ada:50 bo:60"; got != want {
		t.Errorf("board = %q, want %q (grinder's best of %d rows, ranked with the others)", got, want, rows)
	}

	const bound = 5 * time.Second
	if elapsed > bound {
		t.Errorf("GET took %s for one player's %d rows, want under %s", elapsed, rows, bound)
	}
}
