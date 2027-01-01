package handlers

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
)

// Upload sessions for the Files area (system_3 #15417): a file of any type
// and any size up to the storage quota, sent in parts.
//
// One request cannot carry a large file: Cloudflare, in front of the site,
// refuses a request body over 100 MB whatever nginx allows, and nginx keeps
// 25m on every location but the parts' own (aspirant-client default.conf,
// `location /api/files/uploads/`). So the browser opens a session, PUTs the
// file in parts of uploadPartSize, and completes it:
//
//	POST   /files/uploads                 {scope, path, filename, size} -> {id, part_size}
//	PUT    /files/uploads/:id/parts/:n    the raw bytes of part n
//	POST   /files/uploads/:id/complete    -> {sha256, size}
//	DELETE /files/uploads/:id             abort
//
// A part is a raw application/octet-stream body, never multipart, so Gin
// never spools it to a temporary file in the container's writable layer
// (the unencrypted root volume); it is written at its offset straight into
// the session's file under filesBasePath, on the encrypted /data. A retried
// part overwrites itself. A session belongs to the user who opened it: any
// other user gets 404 for it. The quota counts every open session's declared
// size, so sessions cannot together pass it. Sessions untouched for
// uploadSessionTTL are removed by StartFileUploadSweep.

// uploadPartSize is what the server tells the browser to send. 16 MiB stays
// well under nginx's 20m cap on the parts' location and Cloudflare's 100 MB,
// and keeps one part short enough to send within Cloudflare's timeouts on a
// slow uplink. The browser reads it from the session, so it can change here
// alone. A var only so tests can use small parts.
var uploadPartSize int64 = 16 << 20

// uploadSessionTTL is how long a session may sit untouched before the sweep
// removes it and its bytes.
const uploadSessionTTL = 24 * time.Hour

// maxOpenUploadSessions bounds how many sessions one user may hold open,
// and maxOpenUploadSessionsTotal how many all users together may: declared
// sizes bound the bytes, not the count of session directories (security
// c101255 condition 4).
const (
	maxOpenUploadSessions      = 8
	maxOpenUploadSessionsTotal = 64
)

// uploadFreeFloor is the free space /data must keep after an upload's
// declared size and every open session's (security c101255 condition 3).
// /data also holds the lake and the databases, and 50 GB a member is not
// bounded by the disk.
const uploadFreeFloor int64 = 100 << 30

// uploadFreeBytes reports the bytes free to this process on path's
// filesystem. A var so tests can put the disk near its floor.
var uploadFreeBytes = func(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

const (
	uploadScopeMine   = "my"
	uploadScopeShared = "shared"
)

var uploadIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// uploadMu serialises reads and writes of session metadata, and guards
// sessionLocks. It is never held while a body streams in.
var uploadMu sync.Mutex

// sessionLocks holds one lock per session, taken for the whole of a part's
// write, and by complete and abort: a part still streaming in can never land
// in a file that complete has already moved into place. A slow part holds
// up only its own session.
var sessionLocks = map[string]*sync.Mutex{}

// sessionLock returns id's lock. Called with uploadMu held.
func sessionLock(id string) *sync.Mutex {
	l, ok := sessionLocks[id]
	if !ok {
		l = &sync.Mutex{}
		sessionLocks[id] = l
	}
	return l
}

// forgetSession drops a finished session's lock. Called with uploadMu held.
func forgetSession(id string) { delete(sessionLocks, id) }

type uploadSession struct {
	ID        string    `json:"id"`
	UserID    uint      `json:"user_id"`
	Scope     string    `json:"scope"`
	Path      string    `json:"path"`
	Filename  string    `json:"filename"`
	Size      int64     `json:"size"`
	PartSize  int64     `json:"part_size"`
	Received  []bool    `json:"received"`
	CreatedAt time.Time `json:"created_at"`
	TouchedAt time.Time `json:"touched_at"`
}

func uploadsDir() string { return filepath.Join(filesBasePath, ".uploads") }

func uploadSessionDir(id string) string { return filepath.Join(uploadsDir(), id) }

func (s *uploadSession) parts() int64 {
	return partCount(s.Size, s.PartSize)
}

func partCount(size, partSize int64) int64 {
	return (size + partSize - 1) / partSize
}

// partLength is the byte length part n must have: partSize for every part
// but the last, which carries the remainder.
func (s *uploadSession) partLength(n int64) int64 {
	if n == s.parts()-1 {
		return s.Size - n*s.PartSize
	}
	return s.PartSize
}

func (s *uploadSession) destDir() string { return destDirFor(s.UserID, s.Scope, s.Path) }

func destDirFor(userID uint, scope, path string) string {
	if scope == uploadScopeShared {
		return filepath.Join(getSharedDir(), path)
	}
	return filepath.Join(getUserDir(userID), path)
}

func readUploadSession(id string) (*uploadSession, error) {
	b, err := os.ReadFile(filepath.Join(uploadSessionDir(id), "session.json"))
	if err != nil {
		return nil, err
	}
	var s uploadSession
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// writeUploadSession replaces session.json whole: a crash mid-write leaves
// the previous version, never half of one.
func writeUploadSession(s *uploadSession) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	dir := uploadSessionDir(s.ID)
	tmp := filepath.Join(dir, "session.json.tmp")
	if err := os.WriteFile(tmp, b, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "session.json"))
}

// listUploadSessions reads every session there is; one that cannot be read
// is skipped (the sweep removes it once it is old enough).
func listUploadSessions() []*uploadSession {
	entries, err := os.ReadDir(uploadsDir())
	if err != nil {
		return nil
	}
	var out []*uploadSession
	for _, e := range entries {
		if !e.IsDir() || !uploadIDPattern.MatchString(e.Name()) {
			continue
		}
		if s, err := readUploadSession(e.Name()); err == nil {
			out = append(out, s)
		}
	}
	return out
}

// openSessions sums up the sessions open now, for create's checks.
type openSessions struct {
	reserved int64 // declared against the same storage as the scope asked
	all      int64 // declared by every open session, for the free-space floor
	mine     int   // this user's open sessions
	total    int   // everyone's
}

// countOpenSessions reads every open session. The reservation for scope is
// the user's own sessions for "my", and every user's shared sessions for
// "shared", which all count against the one shared quota.
func countOpenSessions(userID uint, scope string) openSessions {
	var o openSessions
	for _, s := range listUploadSessions() {
		o.total++
		o.all += s.Size
		if s.UserID == userID {
			o.mine++
		}
		if s.Scope != scope {
			continue
		}
		if scope == uploadScopeMine && s.UserID != userID {
			continue
		}
		o.reserved += s.Size
	}
	return o
}

// quotaFor returns the folder a scope's files count against and its cap.
func quotaFor(userID uint, scope string) (string, int64) {
	if scope == uploadScopeShared {
		return getSharedDir(), maxStorageShared
	}
	return getUserDir(userID), maxStoragePerUser
}

// validUploadFilename is validateFilename plus what a name the browser sends
// must not be: "." (the folder itself) or anything with a control character.
func validUploadFilename(name string) bool {
	if validateFilename(name) != nil || name == "." || len(name) > 255 {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

type createUploadRequest struct {
	Scope    string `json:"scope"`
	Path     string `json:"path"`
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
}

// CreateUploadSessionHandler opens a session: POST /files/uploads.
func CreateUploadSessionHandler(c *gin.Context) {
	userID, ok := uploadUserID(c)
	if !ok {
		return
	}
	var req createUploadRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		RespondWithError(c, http.StatusBadRequest, "Invalid request")
		return
	}
	if req.Scope == "" {
		req.Scope = uploadScopeMine
	}
	if req.Scope != uploadScopeMine && req.Scope != uploadScopeShared {
		RespondWithError(c, http.StatusBadRequest, "Invalid scope")
		return
	}
	if err := validateSubpath(req.Path); err != nil {
		RespondWithError(c, http.StatusBadRequest, "Invalid path")
		return
	}
	if !validUploadFilename(req.Filename) {
		RespondWithError(c, http.StatusBadRequest, "Invalid filename")
		return
	}
	// An empty file goes by the single-request route; a session is for bytes.
	if req.Size <= 0 {
		RespondWithError(c, http.StatusBadRequest, "Invalid size")
		return
	}

	uploadMu.Lock()
	defer uploadMu.Unlock()

	base, limit := quotaFor(userID, req.Scope)
	used, _, err := dirSize(base)
	if err != nil {
		log.Printf("upload session: storage usage for user %d: %v", userID, err)
		RespondWithError(c, http.StatusInternalServerError, "Failed to check storage usage")
		return
	}
	open := countOpenSessions(userID, req.Scope)
	if open.mine >= maxOpenUploadSessions {
		RespondWithError(c, http.StatusTooManyRequests,
			fmt.Sprintf("Too many uploads in progress (at most %d); finish or cancel one first", maxOpenUploadSessions))
		return
	}
	if open.total >= maxOpenUploadSessionsTotal {
		RespondWithError(c, http.StatusTooManyRequests, "Too many uploads in progress on the site; try again later")
		return
	}
	if used+open.reserved+req.Size > limit {
		RespondWithError(c, http.StatusBadRequest, "Storage limit exceeded (50 GB)")
		return
	}
	if err := os.MkdirAll(uploadsDir(), 0700); err != nil {
		log.Printf("upload session: mkdir %s: %v", uploadsDir(), err)
		RespondWithError(c, http.StatusInternalServerError, "Failed to start the upload")
		return
	}
	free, err := uploadFreeBytes(uploadsDir())
	if err != nil {
		log.Printf("upload session: statfs %s: %v", uploadsDir(), err)
		RespondWithError(c, http.StatusInternalServerError, "Failed to check free disk space")
		return
	}
	if free-open.all-req.Size < uploadFreeFloor {
		RespondWithError(c, http.StatusInsufficientStorage, "The server is short of disk space; this upload cannot start")
		return
	}
	// No upload replaces a file (security c101255 condition 5): in shared/
	// the file there is another member's. Said now, before gigabytes are
	// sent; complete checks again, atomically.
	if _, err := os.Lstat(filepath.Join(destDirFor(userID, req.Scope, req.Path), req.Filename)); err == nil {
		RespondWithError(c, http.StatusConflict, "A file of that name is already there; rename it or delete the old one first")
		return
	}

	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		RespondWithError(c, http.StatusInternalServerError, "Failed to start the upload")
		return
	}
	now := time.Now().UTC()
	s := &uploadSession{
		ID: hex.EncodeToString(idBytes), UserID: userID, Scope: req.Scope,
		Path: req.Path, Filename: req.Filename, Size: req.Size, PartSize: uploadPartSize,
		CreatedAt: now, TouchedAt: now,
	}
	s.Received = make([]bool, s.parts())
	dir := uploadSessionDir(s.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		log.Printf("upload session: mkdir %s: %v", dir, err)
		RespondWithError(c, http.StatusInternalServerError, "Failed to start the upload")
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, "data"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		err = f.Close()
	}
	if err == nil {
		err = writeUploadSession(s)
	}
	if err != nil {
		os.RemoveAll(dir)
		log.Printf("upload session: create %s: %v", dir, err)
		RespondWithError(c, http.StatusInternalServerError, "Failed to start the upload")
		return
	}
	log.Printf("User %d opened upload %s: %s (%d bytes, %s)", userID, s.ID, s.Filename, s.Size, s.Scope)
	RespondWithSuccess(c, gin.H{"id": s.ID, "part_size": s.PartSize, "parts": s.parts()}, "Upload started")
}

// ownSession loads the session named by :id for the calling user, or
// answers 404: a session of another user's is not there, as far as the
// caller can tell. Called with uploadMu held.
func ownSession(c *gin.Context, userID uint) (*uploadSession, bool) {
	id := c.Param("id")
	if !uploadIDPattern.MatchString(id) {
		RespondWithError(c, http.StatusNotFound, "Upload not found")
		return nil, false
	}
	s, err := readUploadSession(id)
	if err != nil || s.UserID != userID {
		RespondWithError(c, http.StatusNotFound, "Upload not found")
		return nil, false
	}
	return s, true
}

// lockOwnSession takes the calling user's session lock for :id, or answers
// 404. The lock order everywhere is the session's lock, then uploadMu.
func lockOwnSession(c *gin.Context, userID uint) (*sync.Mutex, bool) {
	uploadMu.Lock()
	s, ok := ownSession(c, userID)
	var lock *sync.Mutex
	if ok {
		lock = sessionLock(s.ID)
	}
	uploadMu.Unlock()
	if !ok {
		return nil, false
	}
	lock.Lock()
	return lock, true
}

// PutUploadPartHandler writes one part: PUT /files/uploads/:id/parts/:n.
func PutUploadPartHandler(c *gin.Context) {
	userID, ok := uploadUserID(c)
	if !ok {
		return
	}
	lock, ok := lockOwnSession(c, userID)
	if !ok {
		return
	}
	defer lock.Unlock()
	uploadMu.Lock()
	s, ok := ownSession(c, userID)
	uploadMu.Unlock()
	if !ok {
		return
	}
	n, err := strconv.ParseInt(c.Param("n"), 10, 64)
	if err != nil || n < 0 || n >= s.parts() {
		RespondWithError(c, http.StatusBadRequest, "Invalid part number")
		return
	}
	want := s.partLength(n)
	if c.Request.ContentLength != want {
		RespondWithError(c, http.StatusBadRequest,
			fmt.Sprintf("Part %d must be exactly %d bytes", n, want))
		return
	}

	f, err := os.OpenFile(filepath.Join(uploadSessionDir(s.ID), "data"), os.O_WRONLY, 0600)
	if err != nil {
		RespondWithError(c, http.StatusNotFound, "Upload not found")
		return
	}
	body := http.MaxBytesReader(c.Writer, c.Request.Body, want)
	written, err := io.Copy(io.NewOffsetWriter(f, n*s.PartSize), body)
	closeErr := f.Close()
	if err != nil || closeErr != nil || written != want {
		RespondWithError(c, http.StatusBadRequest,
			fmt.Sprintf("Part %d was not received whole; send it again", n))
		return
	}

	uploadMu.Lock()
	defer uploadMu.Unlock()
	// Re-read: the session may have been completed or aborted meanwhile.
	cur, err := readUploadSession(s.ID)
	if err != nil || cur.UserID != userID {
		RespondWithError(c, http.StatusNotFound, "Upload not found")
		return
	}
	cur.Received[n] = true
	cur.TouchedAt = time.Now().UTC()
	if err := writeUploadSession(cur); err != nil {
		log.Printf("upload session %s: record part %d: %v", s.ID, n, err)
		RespondWithError(c, http.StatusInternalServerError, "Failed to record the part; send it again")
		return
	}
	RespondWithSuccess(c, gin.H{"part": n}, "Part received")
}

// CompleteUploadHandler puts the file in place: POST /files/uploads/:id/complete.
func CompleteUploadHandler(c *gin.Context) {
	userID, ok := uploadUserID(c)
	if !ok {
		return
	}
	lock, ok := lockOwnSession(c, userID)
	if !ok {
		return
	}
	defer lock.Unlock()
	uploadMu.Lock()
	defer uploadMu.Unlock()
	s, ok := ownSession(c, userID)
	if !ok {
		return
	}
	var missing []int64
	for i, got := range s.Received {
		if !got {
			missing = append(missing, int64(i))
		}
	}
	if len(missing) > 0 {
		c.JSON(http.StatusConflict, gin.H{"error": gin.H{
			"code":    http.StatusConflict,
			"message": fmt.Sprintf("%d of %d parts have not arrived", len(missing), s.parts()),
		}, "missing": firstN(missing, 50)})
		return
	}
	// The name and path again (security c101255 condition 6): session.json
	// is the server's own file, but what reaches a path join is checked where
	// it is joined.
	if !validUploadFilename(s.Filename) || validateSubpath(s.Path) != nil ||
		(s.Scope != uploadScopeMine && s.Scope != uploadScopeShared) {
		RespondWithError(c, http.StatusBadRequest, "Invalid filename or path")
		return
	}
	data := filepath.Join(uploadSessionDir(s.ID), "data")
	st, err := os.Stat(data)
	if err != nil || st.Size() != s.Size {
		RespondWithError(c, http.StatusConflict, "The upload's size does not match what was declared")
		return
	}

	// The quota again, without this session's own reservation: files may
	// have arrived by the single-request route since the session opened.
	base, limit := quotaFor(userID, s.Scope)
	used, _, err := dirSize(base)
	if err != nil {
		RespondWithError(c, http.StatusInternalServerError, "Failed to check storage usage")
		return
	}
	if used+s.Size > limit {
		RespondWithError(c, http.StatusBadRequest, "Storage limit exceeded (50 GB)")
		return
	}

	sum, err := fileSHA256(data)
	if err != nil {
		log.Printf("upload session %s: hash: %v", s.ID, err)
		RespondWithError(c, http.StatusInternalServerError, "Failed to finish the upload")
		return
	}
	dir := s.destDir()
	if err := os.MkdirAll(dir, 0755); err != nil {
		log.Printf("upload session %s: mkdir %s: %v", s.ID, dir, err)
		RespondWithError(c, http.StatusInternalServerError, "Failed to create storage directory")
		return
	}
	// Never over an existing name: a hard link fails, atomically, where a
	// rename would silently replace. The session stays, so the user can
	// rename the old file and complete again.
	dest := filepath.Join(dir, s.Filename)
	if err := os.Chmod(data, 0644); err != nil {
		log.Printf("upload session %s: chmod: %v", s.ID, err)
	}
	if err := os.Link(data, dest); err != nil {
		if errors.Is(err, fs.ErrExist) {
			RespondWithError(c, http.StatusConflict, "A file of that name is already there; rename it or delete the old one first")
			return
		}
		log.Printf("upload session %s: link to %s: %v", s.ID, dest, err)
		RespondWithError(c, http.StatusInternalServerError, "Failed to save file")
		return
	}
	os.RemoveAll(uploadSessionDir(s.ID))
	forgetSession(s.ID)
	log.Printf("User %d uploaded file: %s (%d bytes, %s, sha256 %s)", userID, s.Filename, s.Size, s.Scope, sum)
	RespondWithSuccess(c, gin.H{"sha256": sum, "size": s.Size, "filename": s.Filename}, "File uploaded successfully")
}

// AbortUploadHandler removes a session and its bytes: DELETE /files/uploads/:id.
func AbortUploadHandler(c *gin.Context) {
	userID, ok := uploadUserID(c)
	if !ok {
		return
	}
	lock, ok := lockOwnSession(c, userID)
	if !ok {
		return
	}
	defer lock.Unlock()
	uploadMu.Lock()
	defer uploadMu.Unlock()
	s, ok := ownSession(c, userID)
	if !ok {
		return
	}
	if err := os.RemoveAll(uploadSessionDir(s.ID)); err != nil {
		RespondWithError(c, http.StatusInternalServerError, "Failed to cancel the upload")
		return
	}
	forgetSession(s.ID)
	RespondWithSuccess(c, nil, "Upload cancelled")
}

// StartFileUploadSweep removes sessions untouched for uploadSessionTTL, once
// at start and then hourly, as StartImportFailureSweep does.
func StartFileUploadSweep() {
	go func() {
		sweepUploadSessionsSafely(time.Now())
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for now := range ticker.C {
			sweepUploadSessionsSafely(now)
		}
	}()
}

func sweepUploadSessionsSafely(now time.Time) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("upload session sweep: recovered from panic: %v", r)
		}
	}()
	if n := sweepUploadSessions(now); n > 0 {
		log.Printf("upload session sweep: removed %d stale session(s)", n)
	}
}

// sweepUploadSessions removes every session untouched since now minus
// uploadSessionTTL, and any session directory whose metadata cannot be read
// and that is itself that old. Returns how many it removed.
func sweepUploadSessions(now time.Time) int {
	uploadMu.Lock()
	defer uploadMu.Unlock()
	entries, err := os.ReadDir(uploadsDir())
	if err != nil {
		return 0
	}
	cutoff := now.Add(-uploadSessionTTL)
	removed := 0
	for _, e := range entries {
		if !e.IsDir() || !uploadIDPattern.MatchString(e.Name()) {
			continue
		}
		touched := time.Time{}
		if s, err := readUploadSession(e.Name()); err == nil {
			touched = s.TouchedAt
		} else if info, err := e.Info(); err == nil {
			touched = info.ModTime()
		}
		if !touched.Before(cutoff) {
			continue
		}
		// A part still streaming in holds the session's lock: leave it.
		l := sessionLock(e.Name())
		if !l.TryLock() {
			continue
		}
		if os.RemoveAll(uploadSessionDir(e.Name())) == nil {
			removed++
			forgetSession(e.Name())
		}
		l.Unlock()
	}
	return removed
}

func uploadUserID(c *gin.Context) (uint, bool) {
	v, exists := c.Get("user_id")
	id, ok := v.(uint)
	if !exists || !ok {
		RespondWithError(c, http.StatusUnauthorized, "User not authenticated")
		return 0, false
	}
	return id, true
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func firstN(xs []int64, n int) []int64 {
	if len(xs) > n {
		return xs[:n]
	}
	return xs
}

// downloadAsAttachment serves a stored file for download, never for display:
// any file type may be uploaded (#15417), and an .html or .svg served inline
// would run on the site's own origin. The sandbox CSP renders nothing active
// even if a later edit drops the attachment (security c101255 condition 7).
// A directory is refused. Range requests still work, so a large download can
// resume.
//
// It serves with http.ServeContent, not c.FileAttachment: that goes through
// http.ServeFile, which answers any request path ending in /index.html with a
// redirect to its folder, so a stored file named index.html could not be
// downloaded (security c101297), and which would list a directory.
func downloadAsAttachment(c *gin.Context, filePath, filename string) {
	f, err := os.Open(filePath)
	if err != nil {
		RespondWithError(c, http.StatusNotFound, "File not found")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		RespondWithError(c, http.StatusNotFound, "File not found")
		return
	}
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Security-Policy", "sandbox; default-src 'none'")
	// FormatMediaType quotes an ASCII name and writes any other as RFC 2231
	// filename*, so no name can break out of the header.
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	http.ServeContent(c.Writer, c.Request, filename, fi.ModTime(), f)
}
