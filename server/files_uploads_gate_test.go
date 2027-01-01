package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestFileUploadSessionRoutesGate (system_3 #15417): the four upload-session
// routes sit behind the same gate as the single-request upload they extend,
// POST /files/upload. An unauthenticated caller gets 401 and a Viewer 403;
// a Member clears the gate. The existing route is run through the same
// checks as the control, so a change to the gate shows as a difference
// between them, not as four silent passes.
func TestFileUploadSessionRoutesGate(t *testing.T) {
	loadTestJWTSecret(t)
	r := realRouter(t)
	id := strings.Repeat("0", 32)
	routes := []struct{ method, path string }{
		{http.MethodPost, "/files/upload"}, // the control
		{http.MethodPost, "/files/uploads"},
		{http.MethodPut, "/files/uploads/" + id + "/parts/0"},
		{http.MethodPost, "/files/uploads/" + id + "/complete"},
		{http.MethodDelete, "/files/uploads/" + id},
	}
	call := func(method, path, token string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	viewer := mustToken(t, 3, "Viewer")
	member := mustToken(t, 1, "Member")
	for _, rt := range routes {
		name := rt.method + " " + rt.path
		if code, _ := call(rt.method, rt.path, ""); code != http.StatusUnauthorized {
			t.Errorf("unauthenticated %s = %d, want 401", name, code)
		}
		if code, _ := call(rt.method, rt.path, viewer); code != http.StatusForbidden {
			t.Errorf("Viewer %s = %d, want 403", name, code)
		}
		// Past the gate a handler answers: 400 for the empty body, or the
		// handler's own JSON 404 for a session that does not exist. Gin's
		// plain-text "404 page not found" would mean the route is missing.
		code, body := call(rt.method, rt.path, member)
		if code == http.StatusUnauthorized || code == http.StatusForbidden || strings.Contains(body, "404 page not found") {
			t.Errorf("Member %s = %d (%s), want the request to reach its handler", name, code, body)
		}
	}
}
