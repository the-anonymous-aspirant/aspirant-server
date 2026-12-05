package handlers

import (
	"archive/zip"
	"bytes"
	"net/http"
	"time"

	"aspirant-online/server/data_models"

	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
)

// Download all invoices: one ZIP holding the stored PDF of every issued
// invoice, named by its number, and nothing else. A cancelled invoice is left
// out: its stored PDF is the original, which carries no cancellation mark, so
// in the ZIP it would read as valid. The invoice list CSV still lists it.

// invoicesZipBase is the ZIP's name before exportFilename adds the export time.
const invoicesZipBase = "Rechnungen"

// ExportInvoicesZipHandler serves Rechnungen-<export time>.zip.
func ExportInvoicesZipHandler(c *gin.Context) {
	db := c.MustGet("db").(*gorm.DB)
	if !runExportValidation(c, db) {
		return
	}
	var issued []data_models.InvoicingInvoice
	if err := db.Where("owner_user_id = ? AND status = ?", invoicingUserID(c), data_models.InvoiceStatusIssued).Order("prefix asc, number asc").Find(&issued).Error; err != nil {
		respondInvoicingInternal(c, nil, "building the invoices ZIP", err)
		return
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, inv := range issued {
		pdf, err := data_models.GetInvoicePDF(db, inv.ID)
		if err != nil {
			respondInvoicingInternal(c, nil, "building the invoices ZIP", err)
			return
		}
		// The validation above refuses an issued invoice without a PDF, so a
		// nil here means the data changed in between; fail rather than ship
		// a ZIP with a hole in it.
		if pdf == nil || inv.InvoiceNumber == nil {
			respondInvoicingInternal(c, nil, "building the invoices ZIP", errMissingPDF(inv.ID))
			return
		}
		name := "Rechnung-" + unsafeFilenameChars.ReplaceAllString(*inv.InvoiceNumber, "_") + ".pdf"
		// Deflate is what zw.Create used; CreateHeader would store it raw.
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: zipEntryTime(inv)})
		if err == nil {
			_, err = w.Write(pdf.Content)
		}
		if err != nil {
			respondInvoicingInternal(c, nil, "building the invoices ZIP", err)
			return
		}
	}
	if err := zw.Close(); err != nil {
		respondInvoicingInternal(c, nil, "building the invoices ZIP", err)
		return
	}
	if err := data_models.RecordInvoicingAuditEvent(db, invoicingUserID(c), invoicingActionExport, invoicingEntityExport, 0,
		auditDetails(gin.H{"kind": "invoices_zip", "invoices": len(issued)})); err != nil {
		respondInvoicingInternal(c, nil, "recording the export", err)
		return
	}
	c.Header("Content-Disposition", `attachment; filename="`+exportFilename(invoicesZipBase, "zip")+`"`)
	c.Data(http.StatusOK, "application/zip", buf.Bytes())
}

// zipEntryTime is the modified time an invoice's PDF carries in the ZIP: the
// moment it was issued, on the Berlin clock (system_3 #12309), so the
// unpacked files show a true date and sort in issue order. A ZIP entry holds
// it twice: the old local date fields, which Go writes in the time's own zone
// and many unpackers read alone, and an extended timestamp in UTC. Both say
// the same moment only when the time is in Berlin's zone here.
//
// An invoice with no issued_at takes its issue date at 12:00 Berlin. One with
// neither gets the zero time, which the ZIP writes as 1980: the issue path
// sets both in one transaction, so this guards the pointers and does not
// refuse an export over a date.
func zipEntryTime(inv data_models.InvoicingInvoice) time.Time {
	berlin := data_models.BerlinLocation()
	if inv.IssuedAt != nil {
		return inv.IssuedAt.In(berlin)
	}
	if inv.IssueDate != nil {
		d := *inv.IssueDate
		return time.Date(d.Year(), d.Month(), d.Day(), 12, 0, 0, 0, berlin)
	}
	return time.Time{}
}

type missingPDFError uint

func (e missingPDFError) Error() string { return "issued invoice has no stored PDF" }

func errMissingPDF(id uint) error { return missingPDFError(id) }
