package server

import (
	"net/http"
	"strings"
	"testing"

	"aspirant-online/server/data_models"
	"aspirant-online/server/handlers"

	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
	_ "github.com/jinzhu/gorm/dialects/sqlite"
)

const christmasPlayerID uint = 4

// christmasGateRouter is the card editor's gate fixture plus the player's
// account, under the name the server keeps the hunt for.
func christmasGateRouter(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}
	db.AutoMigrate(&data_models.User{}, &data_models.SiteSetting{}, &data_models.CardAsset{})
	for id, name := range map[uint]string{
		cardgenMemberID:   "a_member",
		cardgenViewerID:   "a_viewer",
		cardgenAdminID:    "an_admin",
		christmasPlayerID: handlers.ChristmasPlayerUsername,
	} {
		u := data_models.User{Username: name, Email: name + "@example.test"}
		u.ID = id
		if err := db.Create(&u).Error; err != nil {
			t.Fatalf("seeding %s: %v", name, err)
		}
	}
	t.Cleanup(func() { db.Close() })

	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("db", db); c.Next() })
	RegisterRoutes(r, db)
	return r
}

// The Christmas cards (system_3 #12582, #13666): the player plays, and only
// Admin sets the hunt up. Play (/christmas/play and /christmas/cards/...) lets
// the player's account and Admin through; Control (/christmas/control...) lets
// Admin only. Every route under /christmas is walked through the real
// RegisterRoutes router, so a route added to the wrong group fails here.
func TestChristmasRoutes_PlayerPlaysOnlyAdminControls(t *testing.T) {
	loadTestJWTSecret(t)
	r := christmasGateRouter(t)

	var play, control []string
	for _, ri := range r.Routes() {
		if !strings.HasPrefix(ri.Path, "/christmas/") {
			continue
		}
		route := ri.Method + " " + strings.ReplaceAll(ri.Path, ":n", "1")
		if strings.HasPrefix(ri.Path, "/christmas/control") {
			control = append(control, route)
		} else {
			play = append(play, route)
		}
	}
	// Positive controls: an empty enumeration would pass every assertion below.
	if len(play) != 3 || len(control) < 7 {
		t.Fatalf("found %d Play and %d Control routes, want Play's 3 and Control's 7", len(play), len(control))
	}

	member := mustToken(t, cardgenMemberID, "Member")
	viewer := mustToken(t, cardgenViewerID, "Viewer")
	admin := mustToken(t, cardgenAdminID, "Admin")
	player := mustToken(t, christmasPlayerID, "Member")

	check := func(routes []string, playerPasses bool) {
		for _, route := range routes {
			method, path, _ := strings.Cut(route, " ")
			t.Run(route, func(t *testing.T) {
				if code := cardgenCall(r, method, path, ""); code != http.StatusUnauthorized {
					t.Errorf("unauthenticated: got %d, want 401", code)
				}
				if code := cardgenCall(r, method, path, viewer); code != http.StatusForbidden {
					t.Errorf("Viewer: got %d, want 403", code)
				}
				if code := cardgenCall(r, method, path, member); code != http.StatusForbidden {
					t.Errorf("another Member: got %d, want 403", code)
				}
				code := cardgenCall(r, method, path, player)
				if playerPasses && (code == http.StatusUnauthorized || code == http.StatusForbidden) {
					t.Errorf("the player: got %d, want the gate to let the player through", code)
				}
				if !playerPasses && code != http.StatusForbidden {
					t.Errorf("the player: got %d, want 403: Control is Admin's", code)
				}
				if code := cardgenCall(r, method, path, admin); code == http.StatusUnauthorized || code == http.StatusForbidden {
					t.Errorf("Admin: got %d, want the gate to let Admin through", code)
				}
			})
		}
	}
	check(play, true)
	check(control, false)
}
