package handlers

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// system_3 #15417: the Files area's upload sessions and attachment
// downloads. The handlers run through a router that sets user_id from a test
// header, so two users can be driven in one test; the role gate is pinned in
// server/files_uploads_gate_test.go. filesBasePath points at a temporary
// directory and the part size is shrunk, so a multi-part file is a few KiB.

type uploadFixture struct {
	t    *testing.T
	base string
	r    *gin.Engine
}

func newUploadFixture(t *testing.T) *uploadFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	oldBase, oldPart, oldFree := filesBasePath, uploadPartSize, uploadFreeBytes
	filesBasePath = t.TempDir()
	uploadPartSize = 1024
	// A disk far above the floor, unless a test says otherwise.
	uploadFreeBytes = func(string) (int64, error) { return 1 << 50, nil }
	t.Cleanup(func() { filesBasePath, uploadPartSize, uploadFreeBytes = oldBase, oldPart, oldFree })

	r := gin.New()
	r.Use(func(c *gin.Context) {
		uid, _ := strconv.Atoi(c.GetHeader("X-Test-User"))
		if uid == 0 {
			uid = 7
		}
		c.Set("user_id", uint(uid))
		c.Set("role", "Member")
		c.Next()
	})
	r.POST("/files/uploads", CreateUploadSessionHandler)
	r.PUT("/files/uploads/:id/parts/:n", PutUploadPartHandler)
	r.POST("/files/uploads/:id/complete", CompleteUploadHandler)
	r.DELETE("/files/uploads/:id", AbortUploadHandler)
	r.GET("/files/download/:filename", DownloadFileHandler)
	r.GET("/files/shared/download/:filename", DownloadSharedFileHandler)
	return &uploadFixture{t: t, base: filesBasePath, r: r}
}

func (f *uploadFixture) do(method, path string, body []byte, user uint) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if user != 0 {
		req.Header.Set("X-Test-User", strconv.Itoa(int(user)))
	}
	w := httptest.NewRecorder()
	f.r.ServeHTTP(w, req)
	return w
}

func (f *uploadFixture) create(req map[string]any, user uint) (*httptest.ResponseRecorder, string) {
	f.t.Helper()
	b, _ := json.Marshal(req)
	w := f.do(http.MethodPost, "/files/uploads", b, user)
	var out struct {
		Data struct {
			ID       string `json:"id"`
			PartSize int64  `json:"part_size"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w, out.Data.ID
}

func (f *uploadFixture) put(id string, n int, body []byte, user uint) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.do(http.MethodPut, fmt.Sprintf("/files/uploads/%s/parts/%d", id, n), body, user)
}

func (f *uploadFixture) complete(id string, user uint) *httptest.ResponseRecorder {
	f.t.Helper()
	return f.do(http.MethodPost, "/files/uploads/"+id+"/complete", nil, user)
}

func payload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i/1024)
	}
	return b
}

func part(b []byte, n int) []byte {
	start := n * int(uploadPartSize)
	end := start + int(uploadPartSize)
	if end > len(b) {
		end = len(b)
	}
	return b[start:end]
}

func TestUploadSessionRefusesBadRequests(t *testing.T) {
	f := newUploadFixture(t)
	cases := []struct {
		name string
		req  map[string]any
	}{
		{"a name with a slash", map[string]any{"filename": "a/b.mp4", "size": 10}},
		{"a name with ..", map[string]any{"filename": "..", "size": 10}},
		{"the folder itself", map[string]any{"filename": ".", "size": 10}},
		{"no name", map[string]any{"filename": "", "size": 10}},
		{"a control character", map[string]any{"filename": "a\nb.mp4", "size": 10}},
		{"a path out of the folder", map[string]any{"filename": "a.mp4", "path": "../other", "size": 10}},
		{"a negative size", map[string]any{"filename": "a.mp4", "size": -1}},
		{"an empty file", map[string]any{"filename": "a.mp4", "size": 0}},
		{"a DEL character", map[string]any{"filename": "a\x7fb.mp4", "size": 10}},
		{"a name over 255 bytes", map[string]any{"filename": strings.Repeat("a", 256), "size": 10}},
		{"an unknown scope", map[string]any{"filename": "a.mp4", "size": 10, "scope": "everyone"}},
	}
	for _, tc := range cases {
		w, _ := f.create(tc.req, 0)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400: %s", tc.name, w.Code, w.Body.String())
		}
	}
	if entries, _ := os.ReadDir(uploadsDir()); len(entries) != 0 {
		t.Errorf("a refused request left %d session(s) behind", len(entries))
	}
}

func TestUploadSessionQuotaCountsOpenSessions(t *testing.T) {
	f := newUploadFixture(t)
	uploadPartSize = 16 << 20 // the real size: a 30 GB session then records 1920 parts, not 31 million
	thirty := int64(30) << 30
	if w, _ := f.create(map[string]any{"filename": "a.mov", "size": thirty}, 0); w.Code != http.StatusOK {
		t.Fatalf("first 30 GB session: %d, want 200: %s", w.Code, w.Body.String())
	}
	w, _ := f.create(map[string]any{"filename": "b.mov", "size": thirty}, 0)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Storage limit") {
		t.Fatalf("second 30 GB session: %d, want 400 on the quota, the first's reservation counted: %s", w.Code, w.Body.String())
	}
	// Another user's sessions count against their own quota, not this one's.
	if w, _ := f.create(map[string]any{"filename": "b.mov", "size": thirty}, 8); w.Code != http.StatusOK {
		t.Fatalf("another user's 30 GB session: %d, want 200: %s", w.Code, w.Body.String())
	}
	// Files already stored count too: a sparse 45 GB file, then 10 GB more.
	dir := getUserDir(9)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(createEmpty(t, filepath.Join(dir, "big.bin")), int64(45)<<30); err != nil {
		t.Fatal(err)
	}
	if w, _ := f.create(map[string]any{"filename": "c.mov", "size": int64(10) << 30}, 9); w.Code != http.StatusBadRequest {
		t.Fatalf("10 GB over 45 GB stored: %d, want 400", w.Code)
	}
}

func createEmpty(t *testing.T, path string) string {
	t.Helper()
	fh, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	fh.Close()
	return path
}

func TestUploadSessionOutOfOrderRetriedPartsGiveTheSameBytes(t *testing.T) {
	f := newUploadFixture(t)
	content := payload(3*1024 + 100) // four parts, the last 100 bytes
	w, id := f.create(map[string]any{"filename": "clip.mp4", "path": "videos", "size": len(content)}, 0)
	if w.Code != http.StatusOK || id == "" {
		t.Fatalf("create: %d: %s", w.Code, w.Body.String())
	}
	for _, n := range []int{3, 1, 0, 2, 1} { // out of order, part 1 twice
		if w := f.put(id, n, part(content, n), 0); w.Code != http.StatusOK {
			t.Fatalf("part %d: %d: %s", n, w.Code, w.Body.String())
		}
	}
	w = f.complete(id, 0)
	if w.Code != http.StatusOK {
		t.Fatalf("complete: %d: %s", w.Code, w.Body.String())
	}
	var out struct {
		Data struct {
			SHA256 string `json:"sha256"`
			Size   int64  `json:"size"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	got, err := os.ReadFile(filepath.Join(getUserDir(7), "videos", "clip.mp4"))
	if err != nil {
		t.Fatalf("the file is not in place: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("stored bytes differ from the upload (%d vs %d bytes)", len(got), len(content))
	}
	want := sha256.Sum256(content)
	if out.Data.SHA256 != hex.EncodeToString(want[:]) || out.Data.Size != int64(len(content)) {
		t.Fatalf("complete answered sha256 %s size %d, want %x size %d", out.Data.SHA256, out.Data.Size, want, len(content))
	}
	if _, err := os.Stat(uploadSessionDir(id)); !os.IsNotExist(err) {
		t.Fatalf("the session directory is still there after complete")
	}
}

func TestUploadSessionSharedScopeLandsInTheSharedFolder(t *testing.T) {
	f := newUploadFixture(t)
	content := payload(10)
	_, id := f.create(map[string]any{"filename": "song.flac", "size": len(content), "scope": "shared"}, 0)
	f.put(id, 0, content, 0)
	if w := f.complete(id, 0); w.Code != http.StatusOK {
		t.Fatalf("complete: %d: %s", w.Code, w.Body.String())
	}
	if got, err := os.ReadFile(filepath.Join(getSharedDir(), "song.flac")); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("shared file: %v", err)
	}
}

func TestUploadSessionRefusesAPartOfTheWrongLength(t *testing.T) {
	f := newUploadFixture(t)
	content := payload(2*1024 + 5)
	_, id := f.create(map[string]any{"filename": "a.wav", "size": len(content)}, 0)
	if w := f.put(id, 0, payload(1025), 0); w.Code != http.StatusBadRequest {
		t.Errorf("a part one byte long: %d, want 400", w.Code)
	}
	if w := f.put(id, 1, payload(1000), 0); w.Code != http.StatusBadRequest {
		t.Errorf("a short part that is not the last: %d, want 400", w.Code)
	}
	if w := f.put(id, 2, payload(6), 0); w.Code != http.StatusBadRequest {
		t.Errorf("a last part one byte long: %d, want 400", w.Code)
	}
	// A full-size part past the end (security c101255 condition 1): without
	// the bound it would be written at a far offset, real disk outside the
	// declared size and so outside the quota.
	for _, n := range []int{3, 999999} {
		if w := f.put(id, n, payload(1024), 0); w.Code != http.StatusBadRequest {
			t.Errorf("a full-size part %d past the end: %d, want 400", n, w.Code)
		}
	}
	if fi, err := os.Stat(filepath.Join(uploadSessionDir(id), "data")); err != nil || fi.Size() > int64(len(content)) {
		t.Errorf("the session's file grew past its declared %d bytes", len(content))
	}
	// A body shorter than the Content-Length it declares.
	req := httptest.NewRequest(http.MethodPut, "/files/uploads/"+id+"/parts/0", bytes.NewReader(payload(100)))
	req.ContentLength = 1024
	w := httptest.NewRecorder()
	f.r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("a body short of its Content-Length: %d, want 400", w.Code)
	}
	s, _ := readUploadSession(id)
	for i, got := range s.Received {
		if got {
			t.Errorf("part %d is recorded as received after a refused write", i)
		}
	}
}

func TestUploadSessionIsTheOwnersOnly(t *testing.T) {
	f := newUploadFixture(t)
	content := payload(10)
	_, id := f.create(map[string]any{"filename": "mine.mp4", "size": len(content)}, 7)
	for name, w := range map[string]*httptest.ResponseRecorder{
		"part":     f.put(id, 0, content, 8),
		"complete": f.complete(id, 8),
		"abort":    f.do(http.MethodDelete, "/files/uploads/"+id, nil, 8),
	} {
		if w.Code != http.StatusNotFound {
			t.Errorf("another user's %s: %d, want 404", name, w.Code)
		}
	}
	if _, err := os.Stat(uploadSessionDir(id)); err != nil {
		t.Fatalf("another user's abort removed the session: %v", err)
	}
	// An id that is not one of ours at all, and one that is not an id.
	for _, bad := range []string{strings.Repeat("a", 32), "..", "x"} {
		if w := f.complete(bad, 7); w.Code != http.StatusNotFound {
			t.Errorf("complete %q: %d, want 404", bad, w.Code)
		}
	}
}

// Condition 2 of security c101255: the id is parsed as 32 lowercase hex
// characters before it reaches a path. A session.json is planted where a
// looser parse would find one (uppercase hex, and ".." which joins to the
// Files root itself), owned by the caller, so only the parse refuses them.
func TestUploadSessionIDIsParsedStrictly(t *testing.T) {
	f := newUploadFixture(t)
	plant := func(dir string) {
		os.MkdirAll(dir, 0700)
		b, _ := json.Marshal(uploadSession{ID: "x", UserID: 7, Scope: "my", Filename: "p.bin", Size: 1, PartSize: 1024, Received: []bool{true}})
		os.WriteFile(filepath.Join(dir, "session.json"), b, 0600)
		os.WriteFile(filepath.Join(dir, "data"), []byte("x"), 0600)
	}
	upper := strings.Repeat("A", 32)
	plant(filepath.Join(uploadsDir(), upper))
	plant(filesBasePath)
	for _, id := range []string{upper, ".."} {
		for name, w := range map[string]*httptest.ResponseRecorder{
			"part":     f.put(id, 0, []byte("x"), 0),
			"complete": f.complete(id, 0),
			"abort":    f.do(http.MethodDelete, "/files/uploads/"+id, nil, 0),
		} {
			if w.Code != http.StatusNotFound {
				t.Errorf("%s with id %q: %d, want 404", name, id, w.Code)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(filesBasePath, "session.json")); err != nil {
		t.Fatalf("an abort with id \"..\" removed the Files root's contents")
	}
}

func TestUploadSessionCompleteRefusesAMissingPart(t *testing.T) {
	f := newUploadFixture(t)
	content := payload(3 * 1024)
	_, id := f.create(map[string]any{"filename": "half.mp4", "size": len(content)}, 0)
	f.put(id, 0, part(content, 0), 0)
	f.put(id, 2, part(content, 2), 0)
	w := f.complete(id, 0)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"missing":[1]`) {
		t.Fatalf("complete with part 1 missing: %d, want 409 naming part 1: %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(filepath.Join(getUserDir(7), "half.mp4")); !os.IsNotExist(err) {
		t.Fatalf("a refused complete put a file in place")
	}
	// Then the part arrives, and it completes.
	f.put(id, 1, part(content, 1), 0)
	if w := f.complete(id, 0); w.Code != http.StatusOK {
		t.Fatalf("complete once part 1 arrived: %d: %s", w.Code, w.Body.String())
	}
}

func TestUploadSessionAbortRemovesItsBytes(t *testing.T) {
	f := newUploadFixture(t)
	_, id := f.create(map[string]any{"filename": "gone.mp4", "size": 2048}, 0)
	f.put(id, 0, payload(1024), 0)
	if w := f.do(http.MethodDelete, "/files/uploads/"+id, nil, 0); w.Code != http.StatusOK {
		t.Fatalf("abort: %d", w.Code)
	}
	if _, err := os.Stat(uploadSessionDir(id)); !os.IsNotExist(err) {
		t.Fatalf("abort left the session directory")
	}
	if w := f.put(id, 1, payload(1024), 0); w.Code != http.StatusNotFound {
		t.Fatalf("a part after abort: %d, want 404", w.Code)
	}
}

func TestUploadSessionLimitOnOpenSessions(t *testing.T) {
	f := newUploadFixture(t)
	for i := 0; i < maxOpenUploadSessions; i++ {
		if w, _ := f.create(map[string]any{"filename": fmt.Sprintf("f%d", i), "size": 1}, 0); w.Code != http.StatusOK {
			t.Fatalf("session %d: %d", i, w.Code)
		}
	}
	if w, _ := f.create(map[string]any{"filename": "one-more", "size": 1}, 0); w.Code != http.StatusTooManyRequests {
		t.Fatalf("session %d: %d, want 429", maxOpenUploadSessions+1, w.Code)
	}
	// Other users fill the site-wide limit, each under their own.
	opened := maxOpenUploadSessions
	for u := uint(100); opened < maxOpenUploadSessionsTotal; u++ {
		for i := 0; i < maxOpenUploadSessions && opened < maxOpenUploadSessionsTotal; i++ {
			if w, _ := f.create(map[string]any{"filename": fmt.Sprintf("f%d", i), "size": 1}, u); w.Code != http.StatusOK {
				t.Fatalf("user %d session %d: %d", u, i, w.Code)
			}
			opened++
		}
	}
	if w, _ := f.create(map[string]any{"filename": "f0", "size": 1}, 99); w.Code != http.StatusTooManyRequests {
		t.Fatalf("a new user's first session with %d open on the site: %d, want 429", opened, w.Code)
	}
}

func TestUploadSessionFreeSpaceFloor(t *testing.T) {
	f := newUploadFixture(t)
	uploadFreeBytes = func(string) (int64, error) { return uploadFreeFloor + 10_000, nil }
	if w, _ := f.create(map[string]any{"filename": "fits.mp4", "size": 6_000}, 0); w.Code != http.StatusOK {
		t.Fatalf("6000 bytes with 10000 above the floor: %d, want 200: %s", w.Code, w.Body.String())
	}
	// The open session's 6000 count: 5000 more would cross the floor.
	w, _ := f.create(map[string]any{"filename": "over.mp4", "size": 5_000}, 8)
	if w.Code != http.StatusInsufficientStorage {
		t.Fatalf("5000 more bytes past the floor: %d, want 507: %s", w.Code, w.Body.String())
	}
	uploadFreeBytes = func(string) (int64, error) { return 0, fmt.Errorf("statfs failed") }
	if w, _ := f.create(map[string]any{"filename": "x.mp4", "size": 1}, 0); w.Code != http.StatusInternalServerError {
		t.Fatalf("an unreadable disk: %d, want 500", w.Code)
	}
}

func TestUploadSessionSharedQuotaCountsEveryUsersSessions(t *testing.T) {
	f := newUploadFixture(t)
	uploadPartSize = 16 << 20
	thirty := int64(30) << 30
	if w, _ := f.create(map[string]any{"filename": "a.mov", "size": thirty, "scope": "shared"}, 7); w.Code != http.StatusOK {
		t.Fatalf("user 7's shared session: %d: %s", w.Code, w.Body.String())
	}
	w, _ := f.create(map[string]any{"filename": "b.mov", "size": thirty, "scope": "shared"}, 8)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Storage limit") {
		t.Fatalf("user 8's shared session past user 7's reservation: %d, want 400: %s", w.Code, w.Body.String())
	}
}

func TestUploadSessionNeverReplacesAFile(t *testing.T) {
	for _, scope := range []string{"my", "shared"} {
		t.Run(scope, func(t *testing.T) {
			f := newUploadFixture(t)
			dir := destDirFor(7, scope, "")
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			old := []byte("another member's file")
			os.WriteFile(filepath.Join(dir, "taken.mp4"), old, 0644)
			// Refused at create, before any bytes are sent.
			if w, _ := f.create(map[string]any{"filename": "taken.mp4", "size": 10, "scope": scope}, 0); w.Code != http.StatusConflict {
				t.Fatalf("create over an existing name: %d, want 409", w.Code)
			}
			// And at complete, when the name is taken while the parts arrive.
			content := payload(10)
			_, id := f.create(map[string]any{"filename": "late.mp4", "size": len(content), "scope": scope}, 0)
			f.put(id, 0, content, 0)
			os.WriteFile(filepath.Join(dir, "late.mp4"), old, 0644)
			if w := f.complete(id, 0); w.Code != http.StatusConflict {
				t.Fatalf("complete over a name taken meanwhile: %d, want 409: %s", w.Code, w.Body.String())
			}
			for _, name := range []string{"taken.mp4", "late.mp4"} {
				if got, _ := os.ReadFile(filepath.Join(dir, name)); !bytes.Equal(got, old) {
					t.Fatalf("%s was replaced", name)
				}
			}
			// The session stays: with the old file moved away, complete works.
			os.Remove(filepath.Join(dir, "late.mp4"))
			if w := f.complete(id, 0); w.Code != http.StatusOK {
				t.Fatalf("complete once the name is free: %d: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestUploadSessionCompleteChecksTheNameAgain(t *testing.T) {
	f := newUploadFixture(t)
	content := payload(10)
	_, id := f.create(map[string]any{"filename": "ok.mp4", "size": len(content)}, 0)
	f.put(id, 0, content, 0)
	s, _ := readUploadSession(id)
	s.Filename = "../../escaped.mp4"
	writeUploadSession(s)
	if w := f.complete(id, 0); w.Code != http.StatusBadRequest {
		t.Fatalf("complete with a name that leaves the folder: %d, want 400", w.Code)
	}
	if _, err := os.Stat(filepath.Join(filesBasePath, "escaped.mp4")); !os.IsNotExist(err) {
		t.Fatalf("a file was written outside the user's folder")
	}
	s.Filename, s.Path = "ok.mp4", "../../.."
	writeUploadSession(s)
	if w := f.complete(id, 0); w.Code != http.StatusBadRequest {
		t.Fatalf("complete with a path that leaves the folder: %d, want 400", w.Code)
	}
}

func TestUploadSessionCompleteChecksTheQuotaAgain(t *testing.T) {
	f := newUploadFixture(t)
	content := payload(10)
	_, id := f.create(map[string]any{"filename": "late.mp4", "size": len(content)}, 0)
	f.put(id, 0, content, 0)
	// Files arrive by the single-request route meanwhile and fill the quota.
	dir := getUserDir(7)
	os.MkdirAll(dir, 0755)
	if err := os.Truncate(createEmpty(t, filepath.Join(dir, "filler.bin")), maxStoragePerUser-5); err != nil {
		t.Fatal(err)
	}
	if w := f.complete(id, 0); w.Code != http.StatusBadRequest {
		t.Fatalf("complete past the quota: %d, want 400", w.Code)
	}
	if _, err := os.Stat(filepath.Join(dir, "late.mp4")); !os.IsNotExist(err) {
		t.Fatalf("a file over the quota was put in place")
	}
}

func TestUploadSessionBytesCountInNoFolderSize(t *testing.T) {
	f := newUploadFixture(t)
	_, id := f.create(map[string]any{"filename": "a.mp4", "size": 2048}, 0)
	f.put(id, 0, payload(1024), 0)
	for _, dir := range []string{getUserDir(7), getSharedDir(), filepath.Join(filesBasePath, "users")} {
		os.MkdirAll(dir, 0755)
		if size, _, _ := dirSize(dir); size != 0 {
			t.Errorf("dirSize(%s) = %d, want 0: a session's bytes are its reservation, not a file", dir, size)
		}
	}
	if !strings.HasPrefix(uploadSessionDir(id), filepath.Join(filesBasePath, ".uploads")+string(filepath.Separator)) {
		t.Fatalf("session directory %s is not under .uploads", uploadSessionDir(id))
	}
}

func TestUploadSessionSweepRemovesOnlyStaleSessions(t *testing.T) {
	f := newUploadFixture(t)
	_, stale := f.create(map[string]any{"filename": "old.mp4", "size": 10}, 0)
	_, fresh := f.create(map[string]any{"filename": "new.mp4", "size": 10}, 0)
	s, _ := readUploadSession(stale)
	s.TouchedAt = time.Now().UTC().Add(-uploadSessionTTL - time.Minute)
	if err := writeUploadSession(s); err != nil {
		t.Fatal(err)
	}
	if n := sweepUploadSessions(time.Now()); n != 1 {
		t.Fatalf("sweep removed %d, want 1", n)
	}
	if _, err := os.Stat(uploadSessionDir(stale)); !os.IsNotExist(err) {
		t.Fatalf("the stale session is still there")
	}
	if _, err := os.Stat(uploadSessionDir(fresh)); err != nil {
		t.Fatalf("the sweep removed a fresh session: %v", err)
	}
	// A session whose part is still streaming in (its lock held) is left.
	s, _ = readUploadSession(fresh)
	s.TouchedAt = time.Now().UTC().Add(-uploadSessionTTL - time.Minute)
	writeUploadSession(s)
	uploadMu.Lock()
	l := sessionLock(fresh)
	uploadMu.Unlock()
	l.Lock()
	n := sweepUploadSessions(time.Now())
	l.Unlock()
	if n != 0 {
		t.Fatalf("the sweep removed a session whose part was still streaming")
	}
}

func TestDownloadIsAnAttachmentNeverInline(t *testing.T) {
	f := newUploadFixture(t)
	page := []byte("<html><script>alert(1)</script></html>")
	for _, dir := range []string{getUserDir(7), getSharedDir()} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "page.html"), page, 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"/files/download/page.html", "/files/shared/download/page.html"} {
		w := f.do(http.MethodGet, path, nil, 0)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d", path, w.Code)
		}
		if cd := w.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") || !strings.Contains(cd, "page.html") {
			t.Errorf("%s: Content-Disposition %q, want an attachment named page.html", path, cd)
		}
		if w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: no X-Content-Type-Options: nosniff", path)
		}
		if csp := w.Header().Get("Content-Security-Policy"); csp != "sandbox; default-src 'none'" {
			t.Errorf("%s: Content-Security-Policy %q, want the sandbox", path, csp)
		}
		if !bytes.Equal(w.Body.Bytes(), page) {
			t.Errorf("%s: body differs", path)
		}
	}
	// A folder is not served: http.ServeFile would list what is in it.
	os.MkdirAll(filepath.Join(getUserDir(7), "folder.mp4"), 0755)
	os.WriteFile(filepath.Join(getUserDir(7), "folder.mp4", "inside.txt"), []byte("x"), 0644)
	if w := f.do(http.MethodGet, "/files/download/folder.mp4", nil, 0); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "inside.txt") {
		t.Errorf("a folder's download: %d %q, want 404 and no listing", w.Code, w.Body.String())
	}
	// A large download can resume: a range answers 206 with those bytes.
	req := httptest.NewRequest(http.MethodGet, "/files/download/page.html", nil)
	req.Header.Set("Range", "bytes=0-9")
	w := httptest.NewRecorder()
	f.r.ServeHTTP(w, req)
	if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), page[:10]) {
		t.Fatalf("range request: %d %q, want 206 and the first ten bytes", w.Code, w.Body.String())
	}
}

// A file named index.html downloads like any other (security c101297):
// http.ServeFile, behind c.FileAttachment, answered a path ending in
// /index.html with a redirect to the folder. A name outside ASCII, or with a
// quote, stays inside the Content-Disposition header.
func TestDownloadServesAnyName(t *testing.T) {
	f := newUploadFixture(t)
	dir := getUserDir(7)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, path, wantCD string }{
		{"index.html", "/files/download/index.html", `attachment; filename=index.html`}, // a token needs no quotes (RFC 6266)
		{"café.mp3", "/files/download/caf%C3%A9.mp3", `attachment; filename*=utf-8''caf%C3%A9.mp3`},
		{`say "hi".txt`, "/files/download/say%20%22hi%22.txt", `attachment; filename="say \"hi\".txt"`},
	}
	for _, tc := range cases {
		body := []byte("the bytes of " + tc.name)
		if err := os.WriteFile(filepath.Join(dir, tc.name), body, 0644); err != nil {
			t.Fatal(err)
		}
		w := f.do(http.MethodGet, tc.path, nil, 0)
		if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), body) {
			t.Errorf("%s: %d %q, want 200 and its bytes (Location %q)", tc.name, w.Code, w.Body.String(), w.Header().Get("Location"))
			continue
		}
		if cd := w.Header().Get("Content-Disposition"); cd != tc.wantCD {
			t.Errorf("%s: Content-Disposition %q, want %q", tc.name, cd, tc.wantCD)
		}
	}
}
