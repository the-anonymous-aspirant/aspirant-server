package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"aspirant-online/server/data_models"
	"aspirant-online/server/middleware"

	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
	_ "github.com/jinzhu/gorm/dialects/sqlite"
)

// --- IsPubliclyPublishedETag: whitelist lookup semantics ---

// A hash that appears in getDefaultAssetMappings — game-bg-music, a
// public asset that GameWordWeaver fetches unauthenticated.
const knownDefaultETag = "07ba67e86c21edb47a67728cfb6aa4ad"

// A random 32-hex string that must not collide with any default
// mapping; if this ever starts hitting the whitelist, either the
// defaults changed or a real MD5 collision was discovered — either
// way the test wants to know.
const unknownETag = "deadbeefdeadbeefdeadbeefdeadbeef"

func TestIsPubliclyPublishedETag_KnownDefaultReturnsTrue(t *testing.T) {
	if !IsPubliclyPublishedETag(knownDefaultETag) {
		t.Fatalf("known default ETag %s should be in the whitelist", knownDefaultETag)
	}
}

func TestIsPubliclyPublishedETag_UnknownReturnsFalse(t *testing.T) {
	if IsPubliclyPublishedETag(unknownETag) {
		t.Fatalf("random ETag %s should NOT be in the whitelist", unknownETag)
	}
}

func TestIsPubliclyPublishedETag_EmptyRejected(t *testing.T) {
	if IsPubliclyPublishedETag("") {
		t.Fatal("empty ETag must never pass the gate")
	}
}

func TestIsPubliclyPublishedETag_StripsQuotedInput(t *testing.T) {
	// S3-style quoted ETag: an upstream cache or client may send the
	// quoted form. The whitelist must match the same underlying MD5.
	quoted := "\"" + knownDefaultETag + "\""
	if !IsPubliclyPublishedETag(quoted) {
		t.Fatalf("quoted ETag %s should match unquoted whitelist entry", quoted)
	}
}

// The Support nav icon and the support page's "Buy me a coffee" button
// (system_3 #9231) fetch this hash unauthenticated on every route; it
// must be in the default whitelist, not just in the client's asset map.
const coffeeMugETag = "b5eeea9419635aaa0313bc4167c95731"

func TestIsPubliclyPublishedETag_CoffeeMugReturnsTrue(t *testing.T) {
	if !IsPubliclyPublishedETag(coffeeMugETag) {
		t.Fatalf("coffee mug ETag %s should be in the whitelist", coffeeMugETag)
	}
}

// --- FetchObjectHandler: gate behaviour ---

func newFetchObjectRouter() *gin.Engine {
	return newFetchObjectRouterWithDB(nil)
}

// newFetchObjectRouterWithDB wires a db into the request context the way
// main.go does. The bypass path goes through ParseTokenIfPresent, which since
// #5224 checks the caller's session-revocation watermark and fails closed
// without a db — so a bypass test needs one, and the seeded user has never
// revoked.
func newFetchObjectRouterWithDB(db *gorm.DB) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if db != nil {
		r.Use(func(c *gin.Context) { c.Set("db", db); c.Next() })
	}
	r.GET("/fetch-object/:etag", FetchObjectHandler)
	return r
}

// fetchObjectTestDB holds one user with the given id who has never revoked.
func fetchObjectTestDB(t *testing.T, id uint) *gorm.DB {
	t.Helper()
	db, err := gorm.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}
	db.AutoMigrate(&data_models.User{})
	u := data_models.User{Username: "bypass", Email: "bypass@example.com"}
	u.ID = id
	if err := db.Create(&u).Error; err != nil {
		t.Fatalf("seeding user: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestFetchObjectHandler_UnknownETagUnauthenticatedReturns404(t *testing.T) {
	r := newFetchObjectRouter()
	req := httptest.NewRequest(http.MethodGet, "/fetch-object/"+unknownETag, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	// Gate returns 404 (Asset not found) so an unauthenticated probe
	// cannot distinguish "not in registry" from "not in storage".
	if w.Code != http.StatusNotFound {
		t.Fatalf("unauthenticated unknown ETag: want 404, got %d — body=%s", w.Code, w.Body.String())
	}
}

func TestFetchObjectHandler_EmptyETagReturns400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "etag", Value: ""}}
	FetchObjectHandler(c)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty etag: want 400, got %d — body=%s", w.Code, w.Body.String())
	}
}

// Storage is intentionally NOT wired in this test — a request that
// PASSES the gate must reach the "Asset storage not configured" 500
// path. Reaching 500 (not 404) proves the gate opened.
func TestFetchObjectHandler_KnownETagPassesGate(t *testing.T) {
	r := newFetchObjectRouter()
	req := httptest.NewRequest(http.MethodGet, "/fetch-object/"+knownDefaultETag, nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code == http.StatusNotFound {
		t.Fatalf("known ETag was refused at the gate (got 404); expected 500 (storage unwired). body=%s", w.Body.String())
	}
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("known ETag: want 500 (storage unwired), got %d — body=%s", w.Code, w.Body.String())
	}
}

func TestFetchObjectHandler_TrustedBearerBypassesGate(t *testing.T) {
	// Even for an ETag that is NOT in the whitelist, an authenticated
	// Trusted caller must pass the gate — the admin Assets.vue viewer
	// depends on this to preview uploaded files whose MD5 the admin
	// just listed via /assets.
	token, err := middleware.GenerateToken(42, "Trusted")
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}

	r := newFetchObjectRouterWithDB(fetchObjectTestDB(t, 42))
	req := httptest.NewRequest(http.MethodGet, "/fetch-object/"+unknownETag, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code == http.StatusNotFound {
		t.Fatalf("Trusted bearer failed to bypass the gate (got 404); expected 500 (storage unwired). body=%s", w.Body.String())
	}
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("Trusted bearer + unknown ETag: want 500 (storage unwired), got %d — body=%s", w.Code, w.Body.String())
	}
}

func TestFetchObjectHandler_AdminBearerBypassesGate(t *testing.T) {
	token, err := middleware.GenerateToken(1, "Admin")
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}

	r := newFetchObjectRouterWithDB(fetchObjectTestDB(t, 1))
	req := httptest.NewRequest(http.MethodGet, "/fetch-object/"+unknownETag, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code == http.StatusNotFound {
		t.Fatalf("Admin bearer failed to bypass the gate (got 404). body=%s", w.Body.String())
	}
}

func TestFetchObjectHandler_MalformedBearerTreatedAsUnauthenticated(t *testing.T) {
	// A garbage Bearer must NOT surface a 401 — the endpoint is
	// public-shaped; the malformed token is simply ignored and the
	// caller falls through to the whitelist gate.
	r := newFetchObjectRouter()
	req := httptest.NewRequest(http.MethodGet, "/fetch-object/"+unknownETag, nil)
	req.Header.Set("Authorization", "Bearer not.a.jwt")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("malformed bearer: want 404 (fall through to gate), got %d — body=%s", w.Code, w.Body.String())
	}
}

func TestFetchObjectHandler_UnprivilegedRoleDoesNotBypass(t *testing.T) {
	// A "User" role token — valid signature, wrong role — must not
	// bypass the gate. Only Trusted/Admin do; regular users get the
	// same public-facing behaviour as unauthenticated callers.
	token, err := middleware.GenerateToken(99, "User")
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}

	r := newFetchObjectRouter()
	req := httptest.NewRequest(http.MethodGet, "/fetch-object/"+unknownETag, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("User-role bearer: want 404 (no bypass), got %d — body=%s", w.Code, w.Body.String())
	}
}

// --- Member-only assets stay out of the public registry ---

// Hashes of images that only a signed-in page uses (a personal app in the
// Member area). The client names them in src/asset_manager.js. They must not
// be in the registry: a signed-out caller is refused, and a Member or above
// still reaches them through the bypass.
var memberOnlyETags = []string{
	"f87358812d08ff6809f2bdd6115b66a8",
	"c66478d942db796f4392a1203bd47418",
	"b54091ffd7469d4dc70450011ef33a68",
	"3ba022e66246dd2a160693a9fc289e42",
	"353b3b7aa247975cf7477d604782ffb0",
	"7a48c472ff20d3d096823fa6f3dcd7bd",
	"cdebc9f38911a72bea5508f99dd4537e",
	"62b04e506ce3010ede70bc247e80bddb",
	"251aedf920f534f50b7aaf12ececaa6a",
	"796f215d76aa3e1db1fb24d6fa5032d8",
	"c21f41ffd5314e235f78fd3efe3e7464",
}

func TestIsPubliclyPublishedETag_MemberOnlyAssetsAreNotPublic(t *testing.T) {
	for _, etag := range memberOnlyETags {
		if IsPubliclyPublishedETag(etag) {
			t.Errorf("member-only ETag %s is in the public registry", etag)
		}
	}
}

func TestFetchObjectHandler_MemberOnlyAssetSignedOutReturns404(t *testing.T) {
	r := newFetchObjectRouter()
	for _, etag := range memberOnlyETags {
		req := httptest.NewRequest(http.MethodGet, "/fetch-object/"+etag, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("signed-out fetch of member-only ETag %s: want 404, got %d — body=%s", etag, w.Code, w.Body.String())
		}
	}
}

// As in TestFetchObjectHandler_KnownETagPassesGate, storage is not wired, so
// a request that passes the gate reaches the 500, not the gate's 404.
func TestFetchObjectHandler_MemberBearerReachesMemberOnlyAsset(t *testing.T) {
	token, err := middleware.GenerateToken(43, "Member")
	if err != nil {
		t.Fatalf("generate token: %v", err)
	}

	r := newFetchObjectRouterWithDB(fetchObjectTestDB(t, 43))
	req := httptest.NewRequest(http.MethodGet, "/fetch-object/"+memberOnlyETags[1], nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("Member bearer + member-only ETag: want 500 (gate passed, storage unwired), got %d — body=%s", w.Code, w.Body.String())
	}
}
