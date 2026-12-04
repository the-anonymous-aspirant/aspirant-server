package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"aspirant-online/server/data_models"
	"aspirant-online/server/invoicing_pdf"

	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
)

// Issuing and Storno for the invoicing app (system_3 #8367-B2). Issuing is
// the one place an invoice gets its number and its date, and both come from
// the server (spec §4.6). The §10 guardrails are checked here, inside the
// issuing transaction, so no client can skip them.

const (
	invoicingActionIssue  = "issue"
	invoicingActionCancel = "cancel"
)

// invoicingNow is the clock issuing reads. Tests swap it.
var invoicingNow = func() time.Time { return time.Now() }

// berlinToday is the issue date: the calendar day in Europe/Berlin (spec §6),
// as a UTC-midnight date like every other date column.
func berlinToday() time.Time {
	t := invoicingNow().In(data_models.BerlinLocation())
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// berlinDay is the moment t in Europe/Berlin, for printing the day of a stored
// UTC moment such as a Storno (system_3 #12267, #12269): an invoice cancelled
// between 00:00 and 01:00 Berlin time (02:00 in summer) was cancelled on the
// Berlin day, not the UTC day before it.
func berlinDay(t time.Time) time.Time {
	return t.In(data_models.BerlinLocation())
}

func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// profileMissing names what the issuer profile lacks for an issue, in the
// order the profile form shows them; a missing profile lacks all three.
func profileMissing(p *data_models.InvoicingProfile) []string {
	var out []string
	if p == nil || p.FullName == "" {
		out = append(out, "name")
	}
	if p == nil || p.Address == "" {
		out = append(out, "address")
	}
	if p == nil || strings.TrimSpace(p.Steuernummer) == "" {
		out = append(out, "steuernummer")
	}
	return out
}

func profileIncomplete(missing []string) *invoicingGuardError {
	return guard(http.StatusUnprocessableEntity, "profile_incomplete",
		"the issuer profile needs a name, an address and a Steuernummer before an invoice can be issued").with("missing", missing)
}

// checkIssuable runs every guardrail that does not depend on the number. It
// returns the profile and client to snapshot.
func checkIssuable(tx *gorm.DB, owner uint, inv *data_models.InvoicingInvoice, items []data_models.InvoicingLineItem, issueDate time.Time) (*data_models.InvoicingProfile, *data_models.InvoicingClient, *invoicingGuardError, error) {
	if inv.Status != data_models.InvoiceStatusDraft {
		return nil, nil, guard(http.StatusConflict, "not_a_draft", "invoice %d is already %s", inv.ID, inv.Status).
			with("status", inv.Status), nil
	}

	profile, err := data_models.GetInvoicingProfile(tx, owner)
	if err != nil {
		return nil, nil, nil, err
	}
	if missing := profileMissing(profile); len(missing) > 0 {
		return nil, nil, profileIncomplete(missing), nil
	}

	if inv.ClientID == nil {
		return nil, nil, guard(http.StatusUnprocessableEntity, "client_incomplete", "the invoice has no client").
			with("missing", "client"), nil
	}
	client, err := data_models.GetInvoicingClient(tx, owner, *inv.ClientID)
	if err != nil {
		return nil, nil, nil, err
	}
	if client == nil || strings.TrimSpace(client.Name) == "" {
		return nil, nil, guard(http.StatusUnprocessableEntity, "client_incomplete", "the client needs a name").
			with("missing", "name"), nil
	}

	if len(items) == 0 {
		return nil, nil, guard(http.StatusUnprocessableEntity, "line_items_incomplete", "the invoice has no line items").
			with("missing", "lines"), nil
	}
	for _, it := range items {
		if strings.TrimSpace(it.Description) == "" || it.QuantityMilli <= 0 || it.UnitPriceCents <= 0 {
			return nil, nil, guard(http.StatusUnprocessableEntity, "line_items_incomplete",
				"line item %d needs a description, a quantity above zero and a price above zero", it.Position).
				with("position", it.Position), nil
		}
	}
	// Every line above zero can still round to a total of 0,00 (0.001 x
	// 0,01 EUR): such an invoice is refused, not issued (system_3 #12274
	// ruling 8). A difference from the payments stays a warning.
	totals := *inv
	recomputeTotals(&totals, items, profile.IsKleinunternehmer)
	if totals.TotalCents <= 0 {
		return nil, nil, guard(http.StatusUnprocessableEntity, "total_zero", "the invoice totals %s, so it cannot be issued",
			invoicing_pdf.FormatEuro(totals.TotalCents, totals.Currency)).with("total_cents", totals.TotalCents, "currency", totals.Currency), nil
	}

	// The recipient's address is an issue-time rule on the gross total, not
	// a property of the client (system_3 #9835): up to 250 EUR gross the
	// invoice is a §33 UStDV Kleinbetragsrechnung and needs none. The total
	// is the one issuing is about to freeze, computed the same way.
	if !client.HasPostalAddress() {
		gross := *inv
		recomputeTotals(&gross, items, profile.IsKleinunternehmer)
		if data_models.InvoiceNeedsRecipientAddress(gross.TotalCents, gross.Currency) {
			// Its own code since system_3 #12274, with the figures the
			// dialog's sentence names.
			return nil, nil, guard(http.StatusUnprocessableEntity, "client_address_required",
				"the client has no postal address, and this invoice totals %s gross: above %s an invoice must name the recipient's full address (§14 Abs. 4 UStG, §34a UStDV). Add the client's postal address to issue it",
				invoicing_pdf.FormatEuro(gross.TotalCents, gross.Currency), invoicing_pdf.FormatEuro(data_models.KleinbetragLimitCents, "EUR")).
				with("total_cents", gross.TotalCents, "currency", gross.Currency, "limit_cents", int64(data_models.KleinbetragLimitCents)), nil
		}
	}

	if inv.ServiceDateFrom == nil {
		return nil, nil, guard(http.StatusUnprocessableEntity, "service_date_invalid", "the invoice has no service date").
			with("reason", "missing"), nil
	}
	// The floor of a draft's save, held again here for a draft stored before
	// it (system_3 #12312 ruling 3).
	for _, d := range []*time.Time{inv.ServiceDateFrom, inv.ServiceDateTo} {
		if d != nil && dateOnly(*d).Before(earliestPaymentDate) {
			return nil, nil, guard(http.StatusUnprocessableEntity, "service_date_invalid",
				"the service date %s is before 2000-01-01: check the year", d.Format(invoicingDateLayout)), nil
		}
	}
	end := dateOnly(*inv.ServiceDateFrom)
	if inv.ServiceDateTo != nil {
		to := dateOnly(*inv.ServiceDateTo)
		if to.Before(end) {
			return nil, nil, guard(http.StatusUnprocessableEntity, "service_date_invalid", "the service period ends before it starts").
				with("reason", "ends_before_start"), nil
		}
		end = to
	}
	if end.After(issueDate) {
		return nil, nil, guard(http.StatusUnprocessableEntity, "service_date_invalid",
			"the service date %s is after today's issue date %s", end.Format(invoicingDateLayout), issueDate.Format(invoicingDateLayout)).
			with("reason", "after_today", "date", end.Format(invoicingDateLayout)), nil
	}

	payments, err := data_models.ListInvoicePayments(tx, inv.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	ids := make([]uint, 0, len(payments))
	for _, p := range payments {
		ids = append(ids, p.ID)
	}
	linked, g, err := checkInvoiceablePayments(tx, owner, ids, inv.ID)
	if err != nil || g != nil {
		return nil, nil, g, err
	}
	// A draft made before system_3 #12258 may hold two currencies: it is not
	// issued as one total.
	if g := mixedCurrencies(linked, inv.Currency); g != nil {
		return nil, nil, g, nil
	}

	latest, err := data_models.LatestIssueDate(tx, owner)
	if err != nil {
		return nil, nil, nil, err
	}
	if latest != nil && issueDate.Before(dateOnly(*latest)) {
		return nil, nil, guard(http.StatusUnprocessableEntity, "issue_date_before_previous",
			"today (%s) is before the previous invoice's issue date (%s); check the server clock", issueDate.Format(invoicingDateLayout), latest.Format(invoicingDateLayout)).
			with("latest", latest.Format(invoicingDateLayout)), nil
	}
	return profile, client, nil, nil
}

// lockBook is the book lock (data_models.LockInvoicingBook), which every
// handler takes through here. A test stands in for it to pin that each writer
// locks the book before it reads a client it will name (system_3 #13359).
var lockBook = data_models.LockInvoicingBook

// lockIssuing takes the owner's book lock (LockInvoicingBook), so every issue
// — and every write that could change what an issue checks — runs one at a
// time within the book. Postgres runs at READ COMMITTED: without this lock two
// concurrent issues each read their checks before either commits, so one
// draft could be issued twice or one payment land on two invoices
// (@security F1, c51467 on #8371). The reads after the lock see every
// committed issue. The lock holds whether or not the owner has saved a
// profile (security review of PR 172 F1); it reports whether they have.
func lockIssuing(tx *gorm.DB, owner uint) (bool, error) {
	if err := lockBook(tx, owner); err != nil {
		return false, err
	}
	var n int
	err := tx.Model(&data_models.InvoicingProfile{}).Where("owner_user_id = ?", owner).Count(&n).Error
	return n == 1, err
}

// lockInvoiceRow takes the invoice row's lock with a no-op UPDATE, so an
// edit, delete, issue or cancel of the same invoice waits for any other in
// flight and then reads its committed status. It reports whether the owner
// has an invoice with this id.
func lockInvoiceRow(tx *gorm.DB, owner, id uint) (bool, error) {
	if !data_models.InvoicingIDInRange(id) {
		return false, nil
	}
	res := tx.Model(&data_models.InvoicingInvoice{}).Where("id = ? AND owner_user_id = ?", id, owner).
		UpdateColumn("status", gorm.Expr("status"))
	return res.RowsAffected == 1, res.Error
}

// nextInvoiceNumber draws the next number from the profile's counter inside
// the caller's transaction. The UPDATE takes the profile row's lock on
// Postgres, so a concurrent issue waits for this transaction and then reads
// the advanced counter: two issues cannot draw the same number. A rollback
// rolls the counter back too, so a refused issue leaves no gap.
func nextInvoiceNumber(tx *gorm.DB, owner uint) (int, error) {
	res := tx.Model(&data_models.InvoicingProfile{}).Where("owner_user_id = ?", owner).
		UpdateColumn("next_invoice_number", gorm.Expr("next_invoice_number + 1"))
	if res.Error != nil {
		return 0, res.Error
	}
	if res.RowsAffected != 1 {
		return 0, fmt.Errorf("issuer profile row missing")
	}
	var p data_models.InvoicingProfile
	if err := tx.Where("owner_user_id = ?", owner).First(&p).Error; err != nil {
		return 0, err
	}
	return p.NextInvoiceNumber - 1, nil
}

// IssueInvoiceHandler issues a draft: guardrails, then the number and today's
// Berlin date, the profile and client snapshots, totals, and the audit row —
// all in one transaction.
func IssueInvoiceHandler(c *gin.Context) {
	db := c.MustGet("db").(*gorm.DB)
	id, ok := parseInvoiceID(c)
	if !ok {
		return
	}
	// Issuing takes no input: a body naming a date or a number is refused
	// rather than ignored, so nobody believes they set one.
	// ContentLength is -1 for a chunked body, so test != 0, not > 0.
	if c.Request.ContentLength != 0 {
		var body map[string]json.RawMessage
		if err := c.ShouldBindJSON(&body); err != nil {
			RespondWithError(c, http.StatusBadRequest, "Issuing takes no request body")
			return
		}
		if g := checkFieldAllowlist(body, map[string]bool{}); g != nil {
			respondGuard(c, nil, g)
			return
		}
	}

	issueDate := berlinToday()
	tx := db.Begin()
	defer tx.RollbackUnlessCommitted()
	// Locks first, reads after: profile row (serialises all issues), then
	// this invoice's row. Every check below reads committed state.
	hasProfile, err := lockIssuing(tx, invoicingUserID(c))
	if err != nil {
		respondInvoicingInternal(c, tx, "issuing invoice", err)
		return
	}
	exists, err := lockInvoiceRow(tx, invoicingUserID(c), id)
	if err != nil {
		respondInvoicingInternal(c, tx, "issuing invoice", err)
		return
	}
	if !exists {
		tx.Rollback()
		RespondWithError(c, http.StatusNotFound, "Invoice not found")
		return
	}
	if !hasProfile {
		respondGuard(c, tx, profileIncomplete(profileMissing(nil)))
		return
	}
	inv, err := data_models.GetInvoicingInvoice(tx, invoicingUserID(c), id)
	if err != nil {
		respondInvoicingInternal(c, tx, "issuing invoice", err)
		return
	}
	if inv == nil {
		tx.Rollback()
		RespondWithError(c, http.StatusNotFound, "Invoice not found")
		return
	}
	items, err := data_models.ListInvoiceLineItems(tx, inv.ID)
	if err != nil {
		respondInvoicingInternal(c, tx, "issuing invoice", err)
		return
	}
	profile, client, g, err := checkIssuable(tx, invoicingUserID(c), inv, items, issueDate)
	if err != nil {
		respondInvoicingInternal(c, tx, "issuing invoice", err)
		return
	}
	if g != nil {
		respondGuard(c, tx, g)
		return
	}
	// The counter cannot move past the column's largest value, so that value
	// draws no number: refused before the draw, the draft stays a draft and
	// no number is used (system_3 #12268).
	if profile.NextInvoiceNumber >= data_models.MaxInvoiceNumber {
		respondGuard(c, tx, guard(http.StatusUnprocessableEntity, "invoice_numbers_exhausted",
			"the next invoice number is %d, the largest the book can hold; no further invoice can be numbered", profile.NextInvoiceNumber))
		return
	}

	number, err := nextInvoiceNumber(tx, invoicingUserID(c))
	if err != nil {
		respondInvoicingInternal(c, tx, "issuing invoice", err)
		return
	}
	invoiceNumber := fmt.Sprintf("%s-%03d", profile.InvoiceNumberPrefix, number)
	now := time.Now().UTC()
	userID := invoicingUserID(c)

	recomputeTotals(inv, items, profile.IsKleinunternehmer)
	inv.Status = data_models.InvoiceStatusIssued
	inv.Prefix = profile.InvoiceNumberPrefix
	inv.Number = &number
	inv.InvoiceNumber = &invoiceNumber
	inv.IssueDate = &issueDate
	inv.ProfileSnapshot = auditDetails(profile)
	// Frozen without zir private notes (system_3 #9962) or zir ways of
	// reaching the client (#9971); the PDF below renders from the same value.
	frozenClient := client.ForInvoice()
	inv.ClientSnapshot = auditDetails(frozenClient)
	inv.IssuedAt = &now
	inv.IssuedBy = userID
	inv.UpdatedAt = now
	// The transition is conditional on the row still being a draft, so even
	// a path that skipped the locks above could not issue an invoice twice.
	res := tx.Model(&data_models.InvoicingInvoice{}).
		Where("id = ? AND status = ?", inv.ID, data_models.InvoiceStatusDraft).
		Updates(map[string]interface{}{
			"status": inv.Status, "prefix": inv.Prefix, "number": number, "invoice_number": invoiceNumber,
			"issue_date": issueDate, "net_cents": inv.NetCents, "vat_cents": inv.VatCents, "total_cents": inv.TotalCents,
			"profile_snapshot": inv.ProfileSnapshot, "client_snapshot": inv.ClientSnapshot,
			"issued_at": now, "issued_by": userID, "updated_at": now,
		})
	if res.Error != nil {
		respondInvoicingInternal(c, tx, "issuing invoice", res.Error)
		return
	}
	if res.RowsAffected != 1 {
		respondGuard(c, tx, guard(http.StatusConflict, "not_a_draft", "invoice %d is no longer a draft", inv.ID))
		return
	}
	// The PDF is rendered from the snapshots just frozen and stored in the
	// same transaction: an issued invoice always has its document, and a
	// render failure leaves the draft (and the number) untouched.
	logo, logoSHA, err := invoiceLogo(tx, invoicingUserID(c))
	if err != nil {
		respondInvoicingInternal(c, tx, "loading the logo", err)
		return
	}
	pdfSHA, err := storeInvoicePDF(tx, inv, profile, &frozenClient, items, logo)
	if unprintable := asUnprintable(err); unprintable != nil {
		respondGuard(c, tx, guard(http.StatusUnprocessableEntity, "unprintable_characters",
			"the invoice would print without %q, which the invoice font cannot show; change those characters in the profile, the client or the line items", string(unprintable.Runes)).
			with("characters", string(unprintable.Runes)))
		return
	}
	if err != nil {
		respondInvoicingInternal(c, tx, "rendering the invoice PDF", err)
		return
	}
	// The invoice keeps its own copy of the payments it covers, so its record
	// does not change once a Storno frees them (system_3 #12266).
	if err := data_models.CopyInvoicePayments(tx, inv.ID); err != nil {
		respondInvoicingInternal(c, tx, "issuing invoice", err)
		return
	}
	if err := data_models.RecordInvoicingAuditEvent(tx, userID, invoicingActionIssue, invoicingEntityInvoice, inv.ID,
		auditDetails(gin.H{"invoice_number": invoiceNumber, "issue_date": issueDate.Format(invoicingDateLayout), "total_cents": inv.TotalCents, "pdf_sha256": pdfSHA, "logo_sha256": logoSHA})); err != nil {
		respondInvoicingInternal(c, tx, "issuing invoice", err)
		return
	}
	if err := tx.Commit().Error; err != nil {
		respondInvoicingInternal(c, nil, "issuing invoice", err)
		return
	}
	detail, err := loadInvoiceDetail(db, invoicingUserID(c), *inv)
	if err != nil {
		respondInvoicingInternal(c, nil, "loading invoice", err)
		return
	}
	c.JSON(http.StatusOK, detail)
}

type cancelInvoiceRequest struct {
	Reason string `json:"reason"`
}

// CancelInvoiceHandler is the Storno: an issued invoice is marked cancelled
// and kept on record; its payments become free for a corrected invoice.
func CancelInvoiceHandler(c *gin.Context) {
	db := c.MustGet("db").(*gorm.DB)
	id, ok := parseInvoiceID(c)
	if !ok {
		return
	}
	var req cancelInvoiceRequest
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Reason) == "" {
		RespondWithError(c, http.StatusBadRequest, "A cancellation needs a reason")
		return
	}
	tx := db.Begin()
	defer tx.RollbackUnlessCommitted()
	if _, err := lockInvoiceRow(tx, invoicingUserID(c), id); err != nil {
		respondInvoicingInternal(c, tx, "cancelling invoice", err)
		return
	}
	inv, err := data_models.GetInvoicingInvoice(tx, invoicingUserID(c), id)
	if err != nil {
		respondInvoicingInternal(c, tx, "cancelling invoice", err)
		return
	}
	if inv == nil {
		tx.Rollback()
		RespondWithError(c, http.StatusNotFound, "Invoice not found")
		return
	}
	if inv.Status != data_models.InvoiceStatusIssued {
		respondGuard(c, tx, guard(http.StatusConflict, "not_issued", "only an issued invoice can be cancelled; invoice %d is %s", inv.ID, inv.Status))
		return
	}
	now := invoicingNow().UTC()
	userID := invoicingUserID(c)
	inv.Status = data_models.InvoiceStatusCancelled
	inv.CancelledAt = &now
	inv.CancelledBy = userID
	inv.CancelReason = strings.TrimSpace(req.Reason)
	res := tx.Model(&data_models.InvoicingInvoice{}).
		Where("id = ? AND status = ?", inv.ID, data_models.InvoiceStatusIssued).
		Updates(map[string]interface{}{"status": inv.Status, "cancelled_at": now, "cancelled_by": userID, "cancel_reason": inv.CancelReason, "updated_at": now})
	if res.Error != nil {
		respondInvoicingInternal(c, tx, "cancelling invoice", res.Error)
		return
	}
	if res.RowsAffected != 1 {
		respondGuard(c, tx, guard(http.StatusConflict, "not_issued", "invoice %d is no longer issued", inv.ID))
		return
	}
	// The Storno frees the payments, so an invoice issued before it kept its
	// own copy takes one now, while they are still as they were at issue
	// (system_3 #12266). One that has a copy keeps it.
	if err := data_models.CopyInvoicePayments(tx, inv.ID); err != nil {
		respondInvoicingInternal(c, tx, "cancelling invoice", err)
		return
	}
	if err := data_models.RecordInvoicingAuditEvent(tx, userID, invoicingActionCancel, invoicingEntityInvoice, inv.ID,
		auditDetails(gin.H{"invoice_number": inv.InvoiceNumber, "reason": inv.CancelReason})); err != nil {
		respondInvoicingInternal(c, tx, "cancelling invoice", err)
		return
	}
	if err := tx.Commit().Error; err != nil {
		respondInvoicingInternal(c, nil, "cancelling invoice", err)
		return
	}
	detail, err := loadInvoiceDetail(db, invoicingUserID(c), *inv)
	if err != nil {
		respondInvoicingInternal(c, nil, "loading invoice", err)
		return
	}
	c.JSON(http.StatusOK, detail)
}
