package handlers

import (
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aspirant-online/server/invoicing_pdf"
)

// system_3 #12331: one logo decode at a time in the process. A decode within
// the pixel caps can take a couple of hundred MB, and the server runs with no
// memory limit.

// countingNormalize swaps normalizeLogo for a wrapper that records how many
// decodes run at once, holding each one open for hold so overlaps would show.
func countingNormalize(t *testing.T, hold time.Duration) *int32 {
	t.Helper()
	var inFlight, peak int32
	orig := normalizeLogo
	normalizeLogo = func(raw []byte) (invoicing_pdf.Logo, error) {
		n := atomic.AddInt32(&inFlight, 1)
		for {
			p := atomic.LoadInt32(&peak)
			if n <= p || atomic.CompareAndSwapInt32(&peak, p, n) {
				break
			}
		}
		time.Sleep(hold)
		defer atomic.AddInt32(&inFlight, -1)
		return orig(raw)
	}
	t.Cleanup(func() { normalizeLogo = orig })
	return &peak
}

func TestInvoicingLogo_ConcurrentUploadsNeverDecodeAtOnce(t *testing.T) {
	db := setupInvoicingDB(t)
	// The in-memory database is per connection: one, so every request sees it.
	db.DB().SetMaxOpenConns(1)
	r := withLogoRoutes(setupInvoicingRouter(db, 42))
	peak := countingNormalize(t, 30*time.Millisecond)
	raw := testLogoPNG(t, 200, 100)

	const uploads = 4
	codes := make([]int, uploads)
	var wg sync.WaitGroup
	for i := 0; i < uploads; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i] = uploadLogo(r, "logo", raw).Code
		}(i)
	}
	wg.Wait()

	for i, code := range codes {
		if code != http.StatusOK {
			t.Errorf("upload %d: %d, want 200 (each waits its turn)", i, code)
		}
	}
	if got := atomic.LoadInt32(peak); got != 1 {
		t.Fatalf("%d decodes ran at once, want 1", got)
	}
}

func TestInvoicingLogo_BusyAfterWaitingForTheSlot(t *testing.T) {
	db := setupInvoicingDB(t)
	r := withLogoRoutes(setupInvoicingRouter(db, 42))

	origWait := logoDecodeWait
	logoDecodeWait = 50 * time.Millisecond
	t.Cleanup(func() { logoDecodeWait = origWait })
	// Another upload holds the slot for longer than the wait.
	logoDecodeSlot <- struct{}{}
	released := false
	release := func() {
		if !released {
			<-logoDecodeSlot
			released = true
		}
	}
	t.Cleanup(release)

	w := uploadLogo(r, "logo", testLogoPNG(t, 200, 100))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("upload while the slot is held: %d %s, want 503", w.Code, w.Body.String())
	}
	var body struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Error.Code != codeBusy || body.Error.Message == "" {
		t.Errorf("error = %+v, want code %q with a message", body.Error, codeBusy)
	}
	if got := invoicingDo(r, "GET", "/invoicing/profile/logo", ""); got.Code != http.StatusNotFound {
		t.Errorf("GET after the busy answer: %d, want 404 (nothing saved)", got.Code)
	}

	// Once the slot is free, the same file goes through.
	release()
	if w := uploadLogo(r, "logo", testLogoPNG(t, 200, 100)); w.Code != http.StatusOK {
		t.Fatalf("upload after the slot came free: %d %s", w.Code, w.Body.String())
	}
}
