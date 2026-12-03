package handlers

import (
	"net/http"
	"testing"

	"aspirant-online/server/middleware"

	"github.com/gin-gonic/gin"
)

// system_3 #12331: a tier or password change and the revocation of the
// account's sessions succeed or fail together. Before, a failed revocation was
// only logged: the change was kept, the admin read "User updated
// successfully", and the old tier stayed live on the account's token for up to
// 24 hours.

// failRevocation makes any write that moves a user's session_epoch fail, which
// is what RevokeSessions does and an ordinary save (same epoch) does not.
func failRevocation(t *testing.T, h *signupHarness) {
	t.Helper()
	if err := h.db.Exec(`CREATE TRIGGER revoke_fails BEFORE UPDATE OF session_epoch ON users
		WHEN NEW.session_epoch <> OLD.session_epoch
		BEGIN SELECT RAISE(ABORT, 'forced revocation failure'); END`).Error; err != nil {
		t.Fatalf("trigger: %v", err)
	}
}

func TestTierChangeIsNotSavedWhenRevocationFails(t *testing.T) {
	h := newRevocationHarness(t)
	loadSignupTestJWTSecret(t)
	user := seedVerifiedUser(t, h, "kept", "kept@example.com", goodPassword)
	before := h.user(t, "kept").Role.RoleName
	failRevocation(t, h)

	w := h.put(t, "/data_models/users/"+itoaU(user.ID), gin.H{
		"username": "kept", "email": "kept@example.com", "access_role": "Blocked",
	})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("tier change with a failing revocation: %d %s, want 500", w.Code, w.Body.String())
	}
	if got := h.user(t, "kept").Role.RoleName; got != before {
		t.Fatalf("role = %q after the failed change, want it unchanged (%q)", got, before)
	}
}

func TestPasswordChangeIsNotSavedWhenRevocationFails(t *testing.T) {
	h := newRevocationHarness(t)
	loadSignupTestJWTSecret(t)
	user := seedVerifiedUser(t, h, "pw", "pw@example.com", goodPassword)
	hashBefore := h.user(t, "pw").Password
	failRevocation(t, h)

	w := h.put(t, "/data_models/users/"+itoaU(user.ID), gin.H{
		"username": "pw", "email": "pw@example.com", "password": "an-entirely-new-passphrase-42",
	})
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("password change with a failing revocation: %d %s, want 500", w.Code, w.Body.String())
	}
	if h.user(t, "pw").Password != hashBefore {
		t.Fatal("the password changed although its revocation failed")
	}
	if w := h.login(t, "pw", goodPassword); w.Code != http.StatusOK {
		t.Fatalf("the old password no longer logs in: %d", w.Code)
	}
}

// An edit that changes neither revokes nothing, so the failing revocation
// cannot touch it.
func TestOtherEditsSaveWhileRevocationWouldFail(t *testing.T) {
	h := newRevocationHarness(t)
	loadSignupTestJWTSecret(t)
	user := seedVerifiedUser(t, h, "note", "note@example.com", goodPassword)
	live, err := middleware.GenerateToken(user.ID, "Viewer")
	if err != nil {
		t.Fatalf("GenerateToken: %v", err)
	}
	failRevocation(t, h)

	if w := h.put(t, "/data_models/users/"+itoaU(user.ID), gin.H{
		"username": "note", "email": "note@example.com", "access_role": "Viewer", "comment": "a note",
	}); w.Code != http.StatusOK {
		t.Fatalf("comment edit: %d %s", w.Code, w.Body.String())
	}
	if got := h.user(t, "note").Comment; got != "a note" {
		t.Errorf("comment = %q, want saved", got)
	}
	if code := h.gatedWith(t, live); code != http.StatusOK {
		t.Errorf("a comment edit signed the account out: %d", code)
	}
}
