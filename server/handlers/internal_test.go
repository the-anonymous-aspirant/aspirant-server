package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
	"time"

	"aspirant-online/server/data_models"
	"aspirant-online/server/middleware"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jinzhu/gorm"
	_ "github.com/jinzhu/gorm/dialects/sqlite"
)

// Locks the nginx auth_request contract: /internal/verify-admin returns
// 200 to admin callers, 401 to unauthenticated callers, and 403 to
// authenticated non-admins. Nginx maps 200 → allow and both 401/403 →
// error_page → /login redirect, so any code path that reaches an
// upstream 5xx or bare status here would silently let the operator into
// the matrix without an Admin role.
func TestVerifyAdmin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// middleware.jwtSecret is captured at package init, so GenerateToken and
	// AuthMiddleware agree on whatever the process-wide value is — the test
	// does not need to override JWT_SECRET.

	adminToken, err := middleware.GenerateToken(1, "Admin")
	if err != nil {
		t.Fatalf("failed to mint admin token: %v", err)
	}
	// Legacy role name — a JWT minted before the #5113-A2 tier migration; it
	// must still resolve (Trusted → member tier) and be rejected below admin.
	trustedToken, err := middleware.GenerateToken(2, "Trusted")
	if err != nil {
		t.Fatalf("failed to mint trusted token: %v", err)
	}
	// New tier vocabulary — Member is below admin.
	memberToken, err := middleware.GenerateToken(3, "Member")
	if err != nil {
		t.Fatalf("failed to mint member token: %v", err)
	}
	// An admin token for user 1, signed with a key that is not the server's.
	forgedToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"user_id": 1, "role": "Admin", "iat": time.Now().Unix(),
		"exp": time.Now().Add(time.Hour).Unix(), "epoch": 0,
	}).SignedString([]byte("not-the-server-secret-not-the-server-secret"))
	if err != nil {
		t.Fatalf("failed to sign forged token: %v", err)
	}

	router := gin.New()
	// AuthMiddleware checks the caller's session-revocation watermark since
	// #5224 and fails closed without a db, so the fixture supplies one holding
	// the three token subjects, none of whom has revoked.
	router.Use(func(c *gin.Context) { c.Set("db", internalTestDB(t)); c.Next() })
	adminGroup := router.Group("/")
	adminGroup.Use(middleware.AuthMiddleware())
	adminGroup.Use(RequireTier(TierAdmin))
	adminGroup.GET("/internal/verify-admin", VerifyAdminHandler)

	cases := []struct {
		name       string
		header     string
		cookie     string
		wantStatus int
		// wantSubject is the SubjectHeader value; "" means no header at all.
		wantSubject string
	}{
		{"admin bearer token → 200", "Bearer " + adminToken, "", http.StatusOK, "user:1"},
		{"admin auth_token cookie → 200", "", adminToken, http.StatusOK, "user:1"},
		{"no credentials → 401", "", "", http.StatusUnauthorized, ""},
		{"gibberish token → 401", "Bearer not-a-jwt", "", http.StatusUnauthorized, ""},
		{"admin token signed with another key → 401", "Bearer " + forgedToken, "", http.StatusUnauthorized, ""},
		{"legacy trusted (member tier) → 403", "Bearer " + trustedToken, "", http.StatusForbidden, ""},
		{"member tier → 403", "Bearer " + memberToken, "", http.StatusForbidden, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodGet, "/internal/verify-admin", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			if tc.cookie != "" {
				req.AddCookie(&http.Cookie{Name: "auth_token", Value: tc.cookie})
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d, body = %s", w.Code, tc.wantStatus, w.Body.String())
			}
			got, present := w.Header()[http.CanonicalHeaderKey(SubjectHeader)]
			if tc.wantSubject == "" {
				if present {
					t.Fatalf("%s = %q on a %d, want no header", SubjectHeader, got, w.Code)
				}
				return
			}
			if len(got) != 1 || got[0] != tc.wantSubject {
				t.Fatalf("%s = %q, want exactly %q", SubjectHeader, got, tc.wantSubject)
			}
			if !driveSubjectPattern.MatchString(got[0]) {
				t.Fatalf("%s = %q does not fit the drive's event subject pattern", SubjectHeader, got[0])
			}
		})
	}
}

// driveSubjectPattern is the explorer drive's check on drive.events.subject
// (aspirant-deploy scripts/lake/drive.sql, event_subject_opaque). The header's
// value is written there as it comes.
var driveSubjectPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// TestVerifyAdminFailsClosedWithoutSubject calls the handler as if the
// middleware had let a request through without a user id. It must refuse,
// not answer 200 with no subject.
func TestVerifyAdminFailsClosedWithoutSubject(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name string
		set  func(c *gin.Context)
	}{
		{"no user_id", func(c *gin.Context) {}},
		{"user_id of zero", func(c *gin.Context) { c.Set("user_id", uint(0)) }},
		{"user_id of the wrong type", func(c *gin.Context) { c.Set("user_id", "1") }},
		{"user_id of nil", func(c *gin.Context) { c.Set("user_id", nil) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := gin.New()
			router.GET("/internal/verify-admin", func(c *gin.Context) { tc.set(c); c.Next() }, VerifyAdminHandler)
			req, _ := http.NewRequest(http.MethodGet, "/internal/verify-admin", nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", w.Code)
			}
			if got := w.Header().Get(SubjectHeader); got != "" {
				t.Fatalf("%s = %q on a refusal, want no header", SubjectHeader, got)
			}
		})
	}
}

// internalTestDB holds the three token subjects (ids 1, 2, 3), none of whom
// has revoked their sessions.
func internalTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("failed to open test db: %v", err)
	}
	db.AutoMigrate(&data_models.User{})
	for id := uint(1); id <= 3; id++ {
		u := data_models.User{Username: fmt.Sprintf("u%d", id), Email: fmt.Sprintf("u%d@example.com", id)}
		u.ID = id
		if err := db.Create(&u).Error; err != nil {
			t.Fatalf("seeding user %d: %v", id, err)
		}
	}
	t.Cleanup(func() { db.Close() })
	return db
}
