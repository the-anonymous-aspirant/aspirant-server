package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"aspirant-online/server/data_models"
)

// system_3 #12350-A3 (#13052): invoices compare against Kept, a payment with
// nothing kept has nothing to invoice (ruling 10), and a hand-entered payment
// that a row follows keeps its method and reference (ruling 1). The spec's
// case A is a €120 payment with a €30 refund; case C is a €120 payment
// refunded in full. The names and ids are invented.

// The fixture's first payment (TX1, €100 on 2026-07-10, paid work) takes the
// part of the case's payment, with its amount set to €120. The fixture's
// profile is a Kleinunternehmer's, so a draft's total is its lines' sum.
//
// The file names no symbol the base branch lacks: codes and sentences are
// spelled out and left_out is read from the JSON, so the negative control
// runs it against the base branch's handlers unchanged.

const (
	wantNothingKeptCode = "payment_nothing_kept"
	wantNothingKeptMsg  = "This payment was refunded or reversed in full, so there is nothing to invoice."
	wantFollowedCode    = "payment_reference_followed"
	wantFollowedMsg     = "A refund or reversal follows this payment by its PayPal reference, so the method and reference stay."
)

// leftOut reads Generate's left_out list from its JSON answer, and whether
// the key is there at all.
func leftOut(t *testing.T, raw string) ([]map[string]interface{}, bool) {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	v, ok := m["left_out"]
	if !ok {
		return nil, false
	}
	var out []map[string]interface{}
	if err := json.Unmarshal(v, &out); err != nil {
		t.Fatalf("decode left_out %s: %v", v, err)
	}
	return out, true
}
func keptFixture(t *testing.T) *invoiceFixture {
	t.Helper()
	f := newInvoiceFixture(t)
	if err := f.db.Model(&f.payments[0]).Update("gross_cents", 12000).Error; err != nil {
		t.Fatal(err)
	}
	f.payments[0].GrossCents = 12000
	return f
}

func (f *invoiceFixture) refund(t *testing.T, txn string, cents int64) {
	t.Helper()
	seedRows(t, f.db, row(invoiceFixtureUser, txn, f.payments[0].TransactionID, data_models.PayPalRowRefundPaid, "2026-07-20", "EUR", cents))
}

func (f *invoiceFixture) caseA(t *testing.T) { f.refund(t, "RFA00000001", 3000) }
func (f *invoiceFixture) caseC(t *testing.T) { f.refund(t, "RFC00000001", 12000) }

func (f *invoiceFixture) detail(t *testing.T, id uint) invoiceDetail {
	t.Helper()
	w := invoicingDo(f.r, "GET", fmt.Sprintf("/invoicing/invoices/%d", id), "")
	if w.Code != http.StatusOK {
		t.Fatalf("get invoice %d: %d %s", id, w.Code, w.Body.String())
	}
	return decodeDetail(t, w.Body.Bytes())
}

func expectPriced(t *testing.T, d invoiceDetail, cents int64) {
	t.Helper()
	if len(d.LineItems) != 1 || d.LineItems[0].UnitPriceCents != cents || d.LineItems[0].LineTotalCents != cents || d.Invoice.TotalCents != cents {
		t.Errorf("draft priced %+v (total %d), want one line of %d", d.LineItems, d.Invoice.TotalCents, cents)
	}
	if len(d.Warnings) != 0 {
		t.Errorf("a draft priced at Kept warns: %v", d.Warnings)
	}
}

func expectNothingKept(t *testing.T, code int, body string, paymentID uint) {
	t.Helper()
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, `"`+wantNothingKeptCode+`"`) ||
		!strings.Contains(body, wantNothingKeptMsg) || !strings.Contains(body, fmt.Sprintf(`"payment_id":%d`, paymentID)) ||
		!strings.Contains(body, fmt.Sprintf(`"payment_ids":[%d]`, paymentID)) {
		t.Errorf("got %d %s, want 422 %s for payment %d", code, body, wantNothingKeptCode, paymentID)
	}
}

func TestKept_CreatePricesCaseAAtNinety(t *testing.T) {
	f := keptFixture(t)
	f.caseA(t)
	expectPriced(t, f.detail(t, f.draft(t, 0)), 9000)
}

func TestKept_GeneratePricesCaseAAtNinety(t *testing.T) {
	for _, body := range []string{`{"month":"2026-07"}`, `"ticked"`} {
		f := keptFixture(t)
		f.caseA(t)
		if body == `"ticked"` {
			body = paymentIDsBody(f.payments[0].ID)
		}
		code, resp, raw := generate(t, f, body)
		if code != http.StatusCreated || len(resp.Invoices) == 0 {
			t.Fatalf("%s: %d %s", body, code, raw)
		}
		expectPriced(t, f.detail(t, resp.Invoices[0].Invoice.ID), 9000)
		if lo, ok := leftOut(t, raw); ok {
			t.Errorf("%s left out %v", body, lo)
		}
	}
}

func TestKept_CreateRefusesCaseC(t *testing.T) {
	f := keptFixture(t)
	f.caseC(t)
	before := countInvoices(t, f)
	w := invoicingDo(f.r, "POST", "/invoicing/invoices", paymentIDsBody(f.payments[0].ID, f.payments[1].ID))
	expectNothingKept(t, w.Code, w.Body.String(), f.payments[0].ID)
	if n := countInvoices(t, f); n != before {
		t.Errorf("a refused Create stored %d invoices", n-before)
	}
	// The month's other payment alone is drafted as before.
	f.draft(t, 1)
}

func TestKept_TickedGenerateRefusesCaseC(t *testing.T) {
	f := keptFixture(t)
	f.caseC(t)
	before := countInvoices(t, f)
	code, _, raw := generate(t, f, paymentIDsBody(f.payments[1].ID, f.payments[0].ID))
	expectNothingKept(t, code, raw, f.payments[0].ID)
	if n := countInvoices(t, f); n != before {
		t.Errorf("a refused Generate stored %d invoices", n-before)
	}
}

// A ticked payment already on a draft is passed over as before, refunded in
// full or not: the draft is where its difference shows.
func TestKept_TickedGeneratePassesOverCaseCOnADraft(t *testing.T) {
	f := keptFixture(t)
	id := f.draft(t, 0)
	f.caseC(t)
	code, resp, raw := generate(t, f, paymentIDsBody(f.payments[0].ID))
	if code != http.StatusOK || len(resp.Skipped) != 1 || resp.Skipped[0].PaymentID != f.payments[0].ID || resp.Skipped[0].Invoice.ID != id {
		t.Errorf("got %d %s, want payment %d passed over on draft %d", code, raw, f.payments[0].ID, id)
	}
}

func TestKept_MonthGenerateLeavesCaseCOut(t *testing.T) {
	f := keptFixture(t)
	f.caseC(t)
	code, resp, raw := generate(t, f, `{"month":"2026-07"}`)
	if code != http.StatusCreated {
		t.Fatalf("generate: %d %s", code, raw)
	}
	var drafted []uint
	for _, d := range resp.Invoices {
		for _, p := range d.Payments {
			drafted = append(drafted, p.ID)
		}
	}
	if fmt.Sprint(drafted) != fmt.Sprint([]uint{f.payments[1].ID, f.payments[2].ID}) {
		t.Errorf("drafted %v, want the month's two other paid-work payments", drafted)
	}
	if len(resp.Skipped) != 0 {
		t.Errorf("case C is under skipped, which the client reads as on an invoice: %+v", resp.Skipped)
	}
	lo, _ := leftOut(t, raw)
	if fmt.Sprint(lo) != fmt.Sprintf("[map[payment_id:%d reason:nothing_kept]]", f.payments[0].ID) {
		t.Errorf("left out %v, want case C's payment, nothing_kept", lo)
	}
}

// A month whose every payment left is refunded in full drafts nothing and
// says which.
func TestKept_MonthGenerateOfOnlyCaseC(t *testing.T) {
	f := keptFixture(t)
	f.draft(t, 1)
	f.draft(t, 2)
	f.caseC(t)
	before := countInvoices(t, f)
	code, resp, raw := generate(t, f, `{"month":"2026-07"}`)
	lo, _ := leftOut(t, raw)
	if code != http.StatusOK || len(resp.Invoices) != 0 || len(resp.Skipped) != 2 ||
		fmt.Sprint(lo) != fmt.Sprintf("[map[payment_id:%d reason:nothing_kept]]", f.payments[0].ID) {
		t.Errorf("got %d %s", code, raw)
	}
	if n := countInvoices(t, f); n != before {
		t.Errorf("stored %d invoices", n-before)
	}
}

// A draft made before case C's refund is still edited and issued; it warns,
// and the check screen's "its payments total" reads Kept.
func TestKept_ADraftMadeBeforeCaseCStillIssues(t *testing.T) {
	f := keptFixture(t)
	id := f.draft(t, 0)
	f.caseC(t)

	d := f.detail(t, id)
	if want := "total_mismatch: invoice total 12000 cents, linked payments 0 cents"; fmt.Sprint(d.Warnings) != "["+want+"]" {
		t.Errorf("warnings %v, want [%s]", d.Warnings, want)
	}
	// The edit sends the draft's payment again, through the check that issue
	// and draft edit share: that check does not refuse it.
	w := invoicingDo(f.r, "PUT", fmt.Sprintf("/invoicing/invoices/%d", id), paymentIDsBody(f.payments[0].ID))
	if w.Code != http.StatusOK {
		t.Fatalf("edit: %d %s", w.Code, w.Body.String())
	}
	if d := decodeDetail(t, w.Body.Bytes()); len(d.Warnings) != 1 {
		t.Errorf("the edited draft warns %v", d.Warnings)
	}
	code, issued, raw := f.issue(id)
	if code != http.StatusOK {
		t.Fatalf("issue: %d %s", code, raw)
	}
	if len(issued.Warnings) != 1 || !strings.Contains(issued.Warnings[0], "linked payments 0 cents") {
		t.Errorf("the issued invoice warns %v", issued.Warnings)
	}
	var found []string
	for _, it := range f.validation(t).Warnings {
		if it.Code == "total_mismatch_payments" {
			found = append(found, it.Message)
		}
	}
	if len(found) != 1 || !strings.HasSuffix(found[0], "totals €120.00; its payments total €0.00.") {
		t.Errorf("check screen says %q, want its payments total €0.00", found)
	}
}

// Case A on an issued invoice priced before the refund: the check screen
// compares the €120 invoice with the €90 kept.
func TestKept_CheckScreenReadsCaseAsKept(t *testing.T) {
	f := keptFixture(t)
	id := f.draft(t, 0)
	if code, _, raw := f.issue(id); code != http.StatusOK {
		t.Fatalf("issue: %d %s", code, raw)
	}
	f.caseA(t)
	var found []string
	for _, it := range f.validation(t).Warnings {
		if it.Code == "total_mismatch_payments" {
			found = append(found, it.Message)
		}
	}
	if len(found) != 1 || !strings.HasSuffix(found[0], "totals €120.00; its payments total €90.00.") {
		t.Errorf("check screen says %q", found)
	}
	if d := f.detail(t, id); fmt.Sprint(d.Warnings) != "[total_mismatch: invoice total 12000 cents, linked payments 9000 cents]" {
		t.Errorf("issued invoice warns %v", d.Warnings)
	}
}

// With no row stored, nothing changes. This is the one test of the file
// that passes on the base branch too, and its figures are what the base
// branch answers: lines at the amount; the same difference warning, worded as
// before, when a draft and its payment differ; no left_out key in Generate's
// answer; and the check screen quiet.
func TestKept_NoRowsLeavesInvoicesAsTheyWere(t *testing.T) {
	f := keptFixture(t)
	id := f.draft(t, 0)
	expectPriced(t, f.detail(t, id), 12000)
	other := f.draft(t, 1)
	if err := f.db.Model(&f.payments[1]).Update("gross_cents", 25000).Error; err != nil {
		t.Fatal(err)
	}
	if d := f.detail(t, other); fmt.Sprint(d.Warnings) != "[total_mismatch: invoice total 20000 cents, linked payments 25000 cents]" {
		t.Errorf("warnings %v", d.Warnings)
	}
	if code, _, raw := f.issue(id); code != http.StatusOK {
		t.Fatalf("issue: %d %s", code, raw)
	}
	code, resp, raw := generate(t, f, `{"month":"2026-07"}`)
	if code != http.StatusCreated || len(resp.Invoices) != 1 || len(resp.Skipped) != 2 {
		t.Errorf("generate: %d %s", code, raw)
	}
	if lo, ok := leftOut(t, raw); ok {
		t.Errorf("Generate's answer gained left_out %v: %s", lo, raw)
	}
	for _, it := range f.validation(t).Warnings {
		if it.Code == "total_mismatch_payments" {
			t.Errorf("check screen warns %q", it.Message)
		}
	}
}

// Ruling 1's lock: the method and reference of a hand-entered payment that a
// row follows are fixed; its amount and day are not.
func TestKept_AFollowedReferenceIsFixed(t *testing.T) {
	f := keptFixture(t)
	byHand := data_models.InvoicingPayment{OwnerUserID: invoiceFixtureUser, Source: data_models.PaymentSourceManual, TransactionID: "M-7",
		Entry: data_models.PaymentEntryManual, Method: "paypal", Reference: "PPHAND00001", Kind: "incoming",
		PaidOn: mustParseDay(t, "2026-08-03"), Currency: "EUR", GrossCents: 12000, Category: data_models.PaymentCategoryPaidWork}
	if err := f.db.Create(&byHand).Error; err != nil {
		t.Fatal(err)
	}
	patch := func(body string) (int, string) {
		w := invoicingDo(f.r, "PATCH", fmt.Sprintf("/invoicing/payments/%d", byHand.ID), body)
		return w.Code, w.Body.String()
	}
	// Before a row follows it, the reference changes.
	if code, raw := patch(`{"reference":"PPHAND00002"}`); code != http.StatusOK {
		t.Fatalf("unfollowed: %d %s", code, raw)
	}
	seedRows(t, f.db, row(invoiceFixtureUser, "RFH00000001", "PPHAND00002", data_models.PayPalRowRefundPaid, "2026-08-10", "EUR", 3000))

	for _, body := range []string{`{"reference":"PPHAND00003"}`, `{"method":"bank_transfer"}`, `{"method":"bank_transfer","reference":""}`, `{"reference":"pphand00003","gross_cents":9000}`} {
		code, raw := patch(body)
		if code != http.StatusUnprocessableEntity || !strings.Contains(raw, `"`+wantFollowedCode+`"`) || !strings.Contains(raw, wantFollowedMsg) {
			t.Errorf("%s: got %d %s, want 422 %s", body, code, raw, wantFollowedCode)
		}
	}
	// The same reference sent again, in its other case, is no change.
	for _, body := range []string{`{"reference":"pphand00002"}`, `{"gross_cents":13000}`, `{"paid_on":"2026-08-04"}`, `{"method":"paypal","note":"Commission"}`} {
		if code, raw := patch(body); code != http.StatusOK {
			t.Errorf("%s: got %d %s, want 200", body, code, raw)
		}
	}
	p, err := data_models.GetInvoicingPayment(f.db, invoiceFixtureUser, byHand.ID)
	if err != nil || p.Method != "paypal" || p.Reference != "PPHAND00002" || p.GrossCents != 13000 {
		t.Errorf("stored %+v (%v)", p, err)
	}
}
