package handlers

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"testing"
	"time"

	"aspirant-online/server/data_models"

	"github.com/jinzhu/gorm"
)

// Each PDF in the invoices ZIP carries the moment its invoice was issued, on
// the Berlin clock (system_3 #12309). Before, every entry read 1980.
//
// A ZIP entry holds its time twice: the old local date fields, with no zone,
// and an extended timestamp in UTC. Go's reader prefers the extended one, so
// a check of Modified alone passes whether the local fields hold UTC or
// Berlin time; these tests decode the local fields themselves.

// dosTime decodes an entry's local date fields (MS-DOS format: two-second
// resolution, no zone) into a wall-clock reading.
func dosTime(h *zip.FileHeader) (y int, mo time.Month, d, hh, mm, ss int) {
	return int(h.ModifiedDate>>9) + 1980, time.Month(h.ModifiedDate >> 5 & 0x0f), int(h.ModifiedDate & 0x1f),
		int(h.ModifiedTime >> 11), int(h.ModifiedTime >> 5 & 0x3f), int(h.ModifiedTime&0x1f) * 2
}

func TestExport_InvoicesZipEntriesCarryTheIssueTimeInBerlin(t *testing.T) {
	f := newInvoiceFixture(t)
	f.r.GET("/invoicing/export/invoices.zip", ExportInvoicesZipHandler)
	var ids []uint
	for i := 0; i < 3; i++ {
		id := f.draft(t, i)
		if code, _, body := f.issue(id); code != http.StatusOK {
			t.Fatalf("issue %d: %d %s", i, code, body)
		}
		ids = append(ids, id)
	}

	berlin := data_models.BerlinLocation()
	cases := []struct {
		name string
		// In number order and after the fixture's July payments, as the
		// export's validation expects of issue dates.
		issuedAt  interface{} // a time.Time, or NULL
		issueDate time.Time
		// The entry's local date fields, read as a wall clock.
		want time.Time
	}{
		// Summer time: 23:30 UTC on 31 July is 01:30 on 1 August in Berlin
		// (REVIEW4 finding 1). Read as UTC it would show the day before.
		{"summer, across midnight", time.Date(2026, 7, 31, 23, 30, 0, 0, time.UTC), time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 8, 1, 1, 30, 0, 0, time.UTC)},
		// No issued_at: the issue date at 12:00 Berlin (the spec's ruling 1).
		{"no issued_at", gorm.Expr("NULL"), time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)},
		// Winter time: one hour ahead of UTC.
		{"winter", time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC), time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 11, 16, 11, 0, 0, 0, time.UTC)},
	}
	numbers := map[string]int{}
	for i, c := range cases {
		if err := f.db.Model(&data_models.InvoicingInvoice{}).Where("id = ?", ids[i]).
			UpdateColumns(map[string]interface{}{"issued_at": c.issuedAt, "issue_date": c.issueDate}).Error; err != nil {
			t.Fatalf("seed %s: %v", c.name, err)
		}
		inv, err := data_models.GetInvoicingInvoice(f.db, invoiceFixtureUser, ids[i])
		if err != nil || inv.InvoiceNumber == nil {
			t.Fatalf("load %s: %v", c.name, err)
		}
		numbers["Rechnung-"+unsafeFilenameChars.ReplaceAllString(*inv.InvoiceNumber, "_")+".pdf"] = i
	}

	// After the last issue date, so no date is in the future.
	withInvoicingClock(t, time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC))
	w := invoicingDo(f.r, "GET", "/invoicing/export/invoices.zip", "")
	if w.Code != http.StatusOK {
		t.Fatalf("zip: %d %s", w.Code, w.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatalf("read zip: %v", err)
	}
	if len(zr.File) != len(cases) {
		t.Fatalf("%d entries, want %d", len(zr.File), len(cases))
	}
	for _, zf := range zr.File {
		i, ok := numbers[zf.Name]
		if !ok {
			t.Fatalf("unexpected entry %q", zf.Name)
		}
		c := cases[i]
		y, mo, d, hh, mm, ss := dosTime(&zf.FileHeader)
		got := time.Date(y, mo, d, hh, mm, ss, 0, time.UTC)
		if !got.Equal(c.want) {
			t.Errorf("%s: local date fields read %s, want %s", c.name, got.Format("2006-01-02 15:04:05"), c.want.Format("2006-01-02 15:04:05"))
		}
		// The extended timestamp names the same moment.
		moment := time.Date(c.want.Year(), c.want.Month(), c.want.Day(), c.want.Hour(), c.want.Minute(), 0, 0, berlin)
		if !zf.Modified.Equal(moment) {
			t.Errorf("%s: Modified %s, want %s", c.name, zf.Modified.UTC(), moment.UTC())
		}
		// Still deflated, as zw.Create wrote it, and still the stored bytes.
		if zf.Method != zip.Deflate {
			t.Errorf("%s: method %d, want Deflate", c.name, zf.Method)
		}
		rc, err := zf.Open()
		if err != nil {
			t.Fatalf("%s: open: %v", c.name, err)
		}
		content, _ := io.ReadAll(rc)
		rc.Close()
		stored, _ := data_models.GetInvoicePDF(f.db, ids[i])
		if stored == nil || !bytes.Equal(content, stored.Content) {
			t.Errorf("%s: entry bytes differ from the stored PDF", c.name)
		}
	}
}

// An invoice with neither an issued_at nor an issue date is still exported:
// its entry has no time, and nothing dereferences a nil pointer.
func TestZipEntryTime_NoDatesAtAllIsZero(t *testing.T) {
	if got := zipEntryTime(data_models.InvoicingInvoice{}); !got.IsZero() {
		t.Fatalf("got %s, want the zero time", got)
	}
}
