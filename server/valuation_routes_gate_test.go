package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"aspirant-online/server/data_models"

	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
	_ "github.com/jinzhu/gorm/dialects/sqlite"
)

// Värdeutlåtande is Jenny's and an Admin's (system_3 #14343; operator c87411
// on #12886), and aspirant-deploy's valuation smoke reaches its journey as a
// passwordless service account (security ruling c91395). Every route under
// /commander/valuation-statement/ is walked through the real RegisterRoutes
// router, with commander replaced by a stub that counts what reaches it, so a
// route added to the wrong group, or without a gate, fails here.

const (
	valuationOtherMemberID uint = 1
	valuationAdminID       uint = 3
	valuationJennyID       uint = 5
)

// The smoke's Part B, as aspirant-deploy scripts/smoke_valuation_e2e.py calls
// it (:290, :324, :332). The only routes the smoke account may pass.
var valuationSmokeJourney = map[string]bool{
	"POST /commander/valuation-statement/decide":        true,
	"POST /commander/valuation-statement/extract-async": true,
	"GET /commander/valuation-statement/jobs/:id":       true,
}

type valuationGateFixture struct {
	router *gin.Engine
	db     *gorm.DB
	hits   *int64
}

func valuationGateRouter(t *testing.T) valuationGateFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)

	var hits int64
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(stub.Close)
	t.Setenv("COMMANDER_URL", stub.URL)

	db, err := gorm.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}
	db.AutoMigrate(&data_models.User{}, &data_models.SiteSetting{})
	for id, name := range map[uint]string{
		valuationOtherMemberID: "a_member",
		valuationAdminID:       "an_admin",
		valuationJennyID:       valuationOwnerUsername,
		valuationSmokeUserID:   "valuation_smoke",
	} {
		u := data_models.User{Username: name, Email: name + "@example.test", Password: "$2a$10$not-a-real-hash"}
		u.ID = id
		if err := db.Create(&u).Error; err != nil {
			t.Fatalf("seeding %s: %v", name, err)
		}
	}
	// The smoke account as it is on the cell: password NULL, not "". This is
	// the value gorm v1 must read back as "" for the gate to admit it.
	if err := db.Exec("UPDATE users SET password = NULL WHERE id = ?", valuationSmokeUserID).Error; err != nil {
		t.Fatalf("clearing the smoke account's password: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("db", db); c.Next() })
	RegisterRoutes(r, db)
	return valuationGateFixture{router: r, db: db, hits: &hits}
}

// valuationRoutes lists every registered route under the tool's prefix, as
// "METHOD /path" with its :id left in.
func valuationRoutes(t *testing.T, r *gin.Engine) []string {
	t.Helper()
	var out []string
	for _, ri := range r.Routes() {
		if strings.HasPrefix(ri.Path, "/commander/valuation-statement/") {
			out = append(out, ri.Method+" "+ri.Path)
		}
	}
	// Positive control: an empty enumeration would pass every assertion.
	if len(out) != 13 {
		t.Fatalf("found %d valuation routes, want the 13 the gate covers: %v", len(out), out)
	}
	return out
}

// call sends one request and reports its status and whether it reached the
// commander stub.
func (f valuationGateFixture) call(route, token string) (int, bool) {
	method, path, _ := strings.Cut(route, " ")
	path = strings.ReplaceAll(path, ":id", "x1")
	before := atomic.LoadInt64(f.hits)
	code := cardgenCall(f.router, method, path, token)
	return code, atomic.LoadInt64(f.hits) > before
}

func TestValuationRoutes_JennyAndAdminOnly_SmokeOnlyOnItsJourney(t *testing.T) {
	loadTestJWTSecret(t)
	f := valuationGateRouter(t)

	member := mustToken(t, valuationOtherMemberID, "Member")
	trustedMember := mustToken(t, valuationOtherMemberID, "Trusted")
	jenny := mustToken(t, valuationJennyID, "Member")
	admin := mustToken(t, valuationAdminID, "Admin")
	smoke := mustToken(t, valuationSmokeUserID, "Member")

	journey := 0
	for _, route := range valuationRoutes(t, f.router) {
		if valuationSmokeJourney[route] {
			journey++
		}
		t.Run(route, func(t *testing.T) {
			if code, reached := f.call(route, ""); code != http.StatusUnauthorized || reached {
				t.Errorf("unauthenticated: got %d (reached commander: %v), want 401 and no request", code, reached)
			}
			for name, tok := range map[string]string{"another Member": member, "another Trusted user": trustedMember} {
				if code, reached := f.call(route, tok); code != http.StatusForbidden || reached {
					t.Errorf("%s: got %d (reached commander: %v), want 403 and no request", name, code, reached)
				}
			}
			for name, tok := range map[string]string{"jenny": jenny, "Admin": admin} {
				if code, reached := f.call(route, tok); code == http.StatusUnauthorized || code == http.StatusForbidden || !reached {
					t.Errorf("%s: got %d (reached commander: %v), want the gate to let it through to commander", name, code, reached)
				}
			}
			code, reached := f.call(route, smoke)
			if valuationSmokeJourney[route] {
				if code == http.StatusUnauthorized || code == http.StatusForbidden || !reached {
					t.Errorf("the smoke account on its journey: got %d (reached commander: %v), want it let through", code, reached)
				}
			} else if code != http.StatusForbidden || reached {
				t.Errorf("the smoke account off its journey: got %d (reached commander: %v), want 403 and no request", code, reached)
			}
		})
	}
	// Positive control: every journey route is registered, so none was
	// renamed out of the smoke's reach.
	if journey != len(valuationSmokeJourney) {
		t.Fatalf("found %d of the smoke's %d journey routes", journey, len(valuationSmokeJourney))
	}
}

// Once the smoke account has a password it could log in, so the gate stops
// admitting it, on its journey too (security ruling c91395).
func TestValuationRoutes_SmokeAccountWithAPasswordIsRefused(t *testing.T) {
	loadTestJWTSecret(t)
	f := valuationGateRouter(t)
	smoke := mustToken(t, valuationSmokeUserID, "Member")

	// Positive control: as seeded (NULL) it passes its journey.
	if code, reached := f.call("POST /commander/valuation-statement/decide", smoke); code == http.StatusForbidden || !reached {
		t.Fatalf("with no password: got %d (reached commander: %v), want the journey open", code, reached)
	}

	if err := f.db.Exec("UPDATE users SET password = ? WHERE id = ?", "$2a$10$set-by-an-admin", valuationSmokeUserID).Error; err != nil {
		t.Fatalf("setting a password: %v", err)
	}
	for route := range valuationSmokeJourney {
		if code, reached := f.call(route, smoke); code != http.StatusForbidden || reached {
			t.Errorf("%s with a password set: got %d (reached commander: %v), want 403 and no request", route, code, reached)
		}
	}
}

// An empty password is a login that cannot work either, so it is admitted as
// NULL is; the two are what "cannot log in" covers.
func TestValuationRoutes_SmokeAccountWithAnEmptyPasswordPasses(t *testing.T) {
	loadTestJWTSecret(t)
	f := valuationGateRouter(t)
	smoke := mustToken(t, valuationSmokeUserID, "Member")

	if err := f.db.Exec("UPDATE users SET password = '' WHERE id = ?", valuationSmokeUserID).Error; err != nil {
		t.Fatalf("emptying the password: %v", err)
	}
	if code, reached := f.call("POST /commander/valuation-statement/decide", smoke); code == http.StatusForbidden || !reached {
		t.Fatalf("with an empty password: got %d (reached commander: %v), want the journey open", code, reached)
	}
}

// The smoke exception is matched on the account's id, never on "has no
// password" alone: another passwordless Member is refused on the journey
// routes too (security c97200 on system_3 #14343).
func TestValuationRoutes_AnotherPasswordlessMemberIsRefusedOnTheJourney(t *testing.T) {
	loadTestJWTSecret(t)
	f := valuationGateRouter(t)
	smoke := mustToken(t, valuationSmokeUserID, "Member")
	member := mustToken(t, valuationOtherMemberID, "Member")

	if err := f.db.Exec("UPDATE users SET password = NULL WHERE id = ?", valuationOtherMemberID).Error; err != nil {
		t.Fatalf("clearing the other member's password: %v", err)
	}
	// Positive control: in the same fixture the smoke account still passes,
	// so the refusals below are the id condition's, not a closed gate's.
	if code, reached := f.call("POST /commander/valuation-statement/decide", smoke); code == http.StatusForbidden || !reached {
		t.Fatalf("the smoke account: got %d (reached commander: %v), want the journey open", code, reached)
	}
	for route := range valuationSmokeJourney {
		if code, reached := f.call(route, member); code != http.StatusForbidden || reached {
			t.Errorf("%s as another passwordless Member: got %d (reached commander: %v), want 403 and no request", route, code, reached)
		}
	}
}
