package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aspirant-online/server/data_models"
)

// system_3 #12350 (after #12259): a refund or reversal in a PayPal file is
// stored beside its payment, whatever file order, and named in the import's
// answer. The names and ids are invented.

const undoPayment = "03.10.2026,Mara Esempio,Express Checkout Payment,Completed,EUR,120.00,PPUNDO00001,\n"

// undoRefund is case A's row: €30.00 refunded on 2026-11-12.
const undoRefund = "12.11.2026,Mara Esempio,Payment Refund,Completed,EUR,-30.00,PPUNDO00002,PPUNDO00001\n"

type importAnswer struct {
	Summary    invoicingImportSummary   `json:"summary"`
	Undone     *[]paypalUndone          `json:"undone"`
	Rows       *paypalRowsAnswer        `json:"paypal_rows"`
	Candidates []paypalExpenseCandidate `json:"expense_candidates"`
}

func decodeImport(t *testing.T, w *httptest.ResponseRecorder) importAnswer {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("import: %d %s", w.Code, w.Body.String())
	}
	var a importAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatalf("decode: %v (%s)", err, w.Body.String())
	}
	if a.Undone == nil || a.Rows == nil {
		t.Fatalf("the answer has no undone list or paypal_rows: %s", w.Body.String())
	}
	s := a.Summary
	if s.RowsRead != s.Imported+s.RefundsOrReversals+s.Duplicates+s.Skipped {
		t.Errorf("the counts do not add up: %+v", s)
	}
	return a
}

func storedPayment(t *testing.T, r http.Handler, txn string) data_models.InvoicingPayment {
	t.Helper()
	for _, p := range listedPayments(t, r, "") {
		if p.TransactionID == txn {
			return p
		}
	}
	t.Fatalf("payment %s is not listed", txn)
	return data_models.InvoicingPayment{}
}

func listedPayments(t *testing.T, r http.Handler, query string) []data_models.InvoicingPayment {
	t.Helper()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/invoicing/payments"+query, nil)
	r.ServeHTTP(w, req)
	var resp struct {
		Payments []data_models.InvoicingPayment `json:"payments"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp)
	return resp.Payments
}

func listedRows(t *testing.T, r http.Handler) map[string]paypalRowView {
	t.Helper()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/invoicing/paypal-rows", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("rows: %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Rows []paypalRowView `json:"rows"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp)
	out := map[string]paypalRowView{}
	for _, row := range resp.Rows {
		out[row.TransactionID] = row
	}
	return out
}

func followsPayment(row paypalRowView, id uint) bool {
	return row.PaymentID != nil && *row.PaymentID == id
}

func setPaidWork(t *testing.T, r http.Handler, id uint) {
	t.Helper()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("PATCH", "/invoicing/payments/"+jsonID(id), strings.NewReader(`{"category":"paid_work"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("set paid work: %d %s", w.Code, w.Body.String())
	}
}

// The user question, case A: the refund's file comes after the payment's.
// The row is stored with its own id, kind, day, currency and amount, follows
// the payment, and is no expense candidate. The payment does not change.
func TestImportPayPal_ARefundInALaterFileIsStoredBesideItsPayment(t *testing.T) {
	db, r := setupPayPalExpensesRouter(t, 7)
	decodeImport(t, uploadCSV(t, r, reversalHeader+undoPayment, ""))
	paid := storedPayment(t, r, "PPUNDO00001")
	setPaidWork(t, r, paid.ID)

	a := decodeImport(t, uploadCSV(t, r, reversalHeader+undoRefund, ""))
	if s := a.Summary; s.RowsRead != 1 || s.RefundsOrReversals != 1 || s.Skipped != 0 || len(s.SkippedReasons) != 0 || s.Imported != 0 {
		t.Fatalf("summary: %+v", s)
	}
	if len(a.Candidates) != 0 {
		t.Errorf("a refund is never an expense candidate: %+v", a.Candidates)
	}
	var stored data_models.InvoicingPayPalRow
	if err := db.Where("owner_user_id = ? AND transaction_id = ?", 7, "PPUNDO00002").First(&stored).Error; err != nil {
		t.Fatalf("the row is not stored: %v", err)
	}
	if stored.Kind != data_models.PayPalRowRefundPaid || stored.ReferenceTxnID != "PPUNDO00001" || stored.AmountCents != 3000 ||
		stored.Currency != "EUR" || stored.PaidOn.Format("2006-01-02") != "2026-11-12" || stored.FeeCents != 0 {
		t.Errorf("stored: %+v", stored)
	}
	if len(a.Rows.Lines) != 1 {
		t.Fatalf("lines: %+v", a.Rows.Lines)
	}
	line := a.Rows.Lines[0]
	if line.Kind != data_models.PayPalRowRefundPaid || line.AmountCents != 3000 || line.PaidOn != "2026-11-12" ||
		line.Payment.ID != paid.ID || line.Payment.GrossCents != 12000 || line.Payment.SenderName != "Mara Esempio" ||
		line.Book != (paypalRowBook{State: paypalRowBookFull, CountedCents: 3000}) {
		t.Errorf("line: %+v", line)
	}
	// #12259's list, for the served client: the same refund, partial.
	if u := *a.Undone; len(u) != 1 || u[0].Kind != "refund" || u[0].Full || u[0].Payment.ID != paid.ID {
		t.Errorf("undone: %+v", u)
	}
	if rows := listedRows(t, r); !followsPayment(rows["PPUNDO00002"], paid.ID) {
		t.Errorf("rows route: %+v", rows)
	}
	// The payment is as it was, and the payments list holds no row.
	if after := storedPayment(t, r, "PPUNDO00001"); after.GrossCents != 12000 || after.RemovedAt != nil {
		t.Errorf("the payment changed: %+v", after)
	}
	if n := len(listedPayments(t, r, "")); n != 1 {
		t.Errorf("the payments list holds %d entries, want the payment alone", n)
	}
}

// The same file twice: the row is stored once, then counted as already
// imported. A later file with the row's amount changed leaves the first.
func TestImportPayPal_ARowIsStoredOnceAndTheFirstAmountStands(t *testing.T) {
	db, r := setupPayPalExpensesRouter(t, 7)
	file := reversalHeader + undoPayment + undoRefund
	first := decodeImport(t, uploadCSV(t, r, file, ""))
	if s := first.Summary; s.Imported != 1 || s.RefundsOrReversals != 1 || s.Duplicates != 0 {
		t.Fatalf("first: %+v", s)
	}
	again := decodeImport(t, uploadCSV(t, r, file, ""))
	if s := again.Summary; s.Imported != 0 || s.RefundsOrReversals != 0 || s.Duplicates != 2 || s.Skipped != 0 {
		t.Fatalf("again: %+v", s)
	}
	if len(again.Rows.Lines) != 0 {
		t.Errorf("an already imported row is in no line: %+v", again.Rows.Lines)
	}
	changed := decodeImport(t, uploadCSV(t, r, reversalHeader+
		"12.11.2026,Mara Esempio,Payment Refund,Completed,EUR,-45.00,PPUNDO00002,PPUNDO00001\n", ""))
	if s := changed.Summary; s.Duplicates != 1 || s.RefundsOrReversals != 0 {
		t.Fatalf("changed: %+v", s)
	}
	var rows []data_models.InvoicingPayPalRow
	db.Where("owner_user_id = ?", 7).Find(&rows)
	if len(rows) != 1 || rows[0].AmountCents != 3000 {
		t.Errorf("rows: %+v", rows)
	}
}

// Ruling 2: a payment and a reversal naming it in one file are both stored.
// Case D's file: the payment on 10-03, its reversal on 10-20.
func TestImportPayPal_APaymentAndItsReversalInOneFileAreBothStored(t *testing.T) {
	_, r := setupPayPalExpensesRouter(t, 7)
	a := decodeImport(t, uploadCSV(t, r, reversalHeader+undoPayment+
		"20.10.2026,Mara Esempio,Payment Reversal,Completed,EUR,-120.00,PPUNDO00003,PPUNDO00001\n", ""))
	if s := a.Summary; s.Imported != 1 || s.RefundsOrReversals != 1 || s.Skipped != 0 || s.SkippedReasons[paypalSkipReversed] != 0 {
		t.Fatalf("summary: %+v", s)
	}
	paid := storedPayment(t, r, "PPUNDO00001")
	if len(a.Rows.Lines) != 1 || a.Rows.Lines[0].Payment.ID != paid.ID || a.Rows.Lines[0].Kind != data_models.PayPalRowReversal {
		t.Fatalf("lines: %+v", a.Rows.Lines)
	}
	// The payment is Uncategorised, so the Book counts neither yet.
	if a.Rows.Lines[0].Book.State != paypalRowBookNotCounted {
		t.Errorf("book: %+v", a.Rows.Lines[0].Book)
	}
}

// Sequence 1: the refund's file comes before the payment's. The refund is
// stored and waits; the payment's import names it.
func TestImportPayPal_ARefundImportedBeforeItsPaymentIsNamedWhenThePaymentArrives(t *testing.T) {
	_, r := setupPayPalExpensesRouter(t, 7)
	first := decodeImport(t, uploadCSV(t, r, reversalHeader+undoRefund, ""))
	if s := first.Summary; s.RefundsOrReversals != 1 || first.Rows.Unmatched != 1 || len(first.Rows.Lines) != 0 {
		t.Fatalf("first: %+v %+v", s, first.Rows)
	}
	if rows := listedRows(t, r); rows["PPUNDO00002"].PaymentID != nil {
		t.Errorf("an unmatched row follows nothing: %+v", rows)
	}
	second := decodeImport(t, uploadCSV(t, r, reversalHeader+undoPayment, ""))
	paid := storedPayment(t, r, "PPUNDO00001")
	if s := second.Summary; s.Imported != 1 || s.RefundsOrReversals != 0 {
		t.Fatalf("second: %+v", s)
	}
	if len(second.Rows.Lines) != 1 || second.Rows.Lines[0].TransactionID != "PPUNDO00002" || second.Rows.Lines[0].Payment.ID != paid.ID {
		t.Fatalf("second lines: %+v", second.Rows.Lines)
	}
	if rows := listedRows(t, r); !followsPayment(rows["PPUNDO00002"], paid.ID) {
		t.Errorf("rows: %+v", rows)
	}
}

// Sequence 2: the payment is removed when the refund's file arrives. The row
// is stored and named with its payment removed; restored, the payment has it.
func TestImportPayPal_ARefundOfARemovedPaymentFollowsItOnceRestored(t *testing.T) {
	_, r := setupPayPalExpensesRouter(t, 7)
	decodeImport(t, uploadCSV(t, r, reversalHeader+undoPayment, ""))
	paid := storedPayment(t, r, "PPUNDO00001")
	if w := invoicingDo(r, "POST", "/invoicing/payments/"+jsonID(paid.ID)+"/remove", ""); w.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", w.Code, w.Body.String())
	}
	a := decodeImport(t, uploadCSV(t, r, reversalHeader+undoRefund, ""))
	if len(a.Rows.Lines) != 1 || !a.Rows.Lines[0].Payment.Removed || a.Rows.Lines[0].Book.State != paypalRowBookRemoved {
		t.Fatalf("lines: %+v", a.Rows.Lines)
	}
	if len(*a.Undone) != 0 {
		t.Errorf("#12259's list names only live payments: %+v", *a.Undone)
	}
	if w := invoicingDo(r, "POST", "/invoicing/payments/"+jsonID(paid.ID)+"/restore", ""); w.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", w.Code, w.Body.String())
	}
	if rows := listedRows(t, r); !followsPayment(rows["PPUNDO00002"], paid.ID) {
		t.Errorf("rows: %+v", rows)
	}
}

// Sequence 3: the payment was entered by hand as a PayPal payment with
// PayPal's id as its reference, and never imported.
func TestImportPayPal_ARefundFollowsAHandEnteredPayPalPayment(t *testing.T) {
	db, r := setupPayPalExpensesRouter(t, 7)
	day := time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)
	byHand := data_models.InvoicingPayment{OwnerUserID: 7, Source: data_models.PaymentSourceManual, TransactionID: "M-1",
		Entry: data_models.PaymentEntryManual, Method: "paypal", Reference: "PPUNDO00001", Kind: "incoming", PaidOn: day,
		Currency: "EUR", GrossCents: 12000, SenderName: "Mara Esempio", Category: "paid_work"}
	if err := db.Create(&byHand).Error; err != nil {
		t.Fatal(err)
	}
	a := decodeImport(t, uploadCSV(t, r, reversalHeader+
		"12.11.2026,Mara Esempio,Payment Refund,Completed,EUR,-30.00,PPUNDO00002,ppundo00001\n", ""))
	if len(a.Rows.Lines) != 1 || a.Rows.Lines[0].Payment.ID != byHand.ID || a.Rows.Lines[0].Book.State != paypalRowBookFull {
		t.Fatalf("lines: %+v", a.Rows.Lines)
	}
}

// Sequence 4 and ruling 4's lines c and d: a refund naming an imported
// payment deleted for good is already imported, and is stored once the
// payment is entered again by hand with PayPal's id.
func TestImportPayPal_ARefundOfAPaymentDeletedForGood(t *testing.T) {
	db, r := setupPayPalExpensesRouter(t, 7)
	decodeImport(t, uploadCSV(t, r, reversalHeader+undoPayment, ""))
	paid := storedPayment(t, r, "PPUNDO00001")
	for _, step := range []string{"remove", "purge"} {
		if w := invoicingDo(r, "POST", "/invoicing/payments/"+jsonID(paid.ID)+"/"+step, ""); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", step, w.Code, w.Body.String())
		}
	}
	d := decodeImport(t, uploadCSV(t, r, reversalHeader+undoRefund, ""))
	if s := d.Summary; s.Duplicates != 1 || s.DeletedEarlier != 1 || s.RefundsOrReversals != 0 || s.Skipped != 0 {
		t.Fatalf("line d: %+v", s)
	}
	var n int
	db.Model(&data_models.InvoicingPayPalRow{}).Count(&n)
	if n != 0 {
		t.Fatalf("line d stores nothing: %d rows", n)
	}
	byHand := data_models.InvoicingPayment{OwnerUserID: 7, Source: data_models.PaymentSourceManual, TransactionID: "M-2",
		Entry: data_models.PaymentEntryManual, Method: "paypal", Reference: "PPUNDO00001", Kind: "incoming",
		PaidOn: time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC), Currency: "EUR", GrossCents: 12000, Category: "paid_work"}
	if err := db.Create(&byHand).Error; err != nil {
		t.Fatal(err)
	}
	c := decodeImport(t, uploadCSV(t, r, reversalHeader+undoRefund, ""))
	if s := c.Summary; s.RefundsOrReversals != 1 || s.DeletedEarlier != 0 {
		t.Fatalf("line c: %+v", s)
	}
	if rows := listedRows(t, r); !followsPayment(rows["PPUNDO00002"], byHand.ID) {
		t.Errorf("rows: %+v", rows)
	}
}

// Sequence 5: a file that overlaps one already imported. The stored payment
// and row are already imported; the new reversal is stored.
func TestImportPayPal_AnOverlappingFile(t *testing.T) {
	_, r := setupPayPalExpensesRouter(t, 7)
	decodeImport(t, uploadCSV(t, r, reversalHeader+undoPayment+undoRefund, ""))
	a := decodeImport(t, uploadCSV(t, r, reversalHeader+undoPayment+undoRefund+
		"20.11.2026,Mara Esempio,Payment Reversal,Completed,EUR,-120.00,PPUNDO00003,PPUNDO00001\n", ""))
	if s := a.Summary; s.RowsRead != 3 || s.Duplicates != 2 || s.RefundsOrReversals != 1 || s.Skipped != 0 {
		t.Fatalf("summary: %+v", s)
	}
	if len(a.Rows.Lines) != 1 || a.Rows.Lines[0].TransactionID != "PPUNDO00003" {
		t.Fatalf("lines: %+v", a.Rows.Lines)
	}
}

// Sequence 7 and ruling 1's third look-up: a return whose Reference Txn ID
// is its reversal's own id finds the payment through the reversal, in
// either order of files.
func TestImportPayPal_AReturnThatNamesItsReversalFindsThePayment(t *testing.T) {
	reversal := "20.11.2026,Mara Esempio,Payment Reversal,Completed,EUR,-120.00,PPUNDO00003,PPUNDO00001\n"
	returned := "05.12.2026,Mara Esempio,Chargeback Reversal,Completed,EUR,120.00,PPUNDO00004,PPUNDO00003\n"
	for _, files := range [][]string{{undoPayment, reversal, returned}, {returned + reversal, undoPayment}} {
		_, r := setupPayPalExpensesRouter(t, 7)
		for _, f := range files {
			decodeImport(t, uploadCSV(t, r, reversalHeader+f, ""))
		}
		paid := storedPayment(t, r, "PPUNDO00001")
		rows := listedRows(t, r)
		if !followsPayment(rows["PPUNDO00003"], paid.ID) || !followsPayment(rows["PPUNDO00004"], paid.ID) ||
			rows["PPUNDO00004"].Kind != data_models.PayPalRowReversalReturned {
			t.Errorf("rows: %+v", rows)
		}
	}
}

// Ruling 4, line b: a row whose own id is already an expense in the book,
// live or removed, is already imported and not stored. Once the expense is
// deleted for good, the next import stores it.
func TestImportPayPal_ARowAlreadyInTheBookAsAnExpense(t *testing.T) {
	db, r := setupPayPalExpensesRouter(t, 7)
	decodeImport(t, uploadCSV(t, r, reversalHeader+undoPayment, ""))
	removed := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for _, e := range []data_models.InvoicingExpense{
		{OwnerUserID: 7, Source: "paypal", TransactionID: "PPUNDO00002", PaidOn: removed, Currency: "EUR", AmountCents: 3000, Category: "other"},
		{OwnerUserID: 7, Source: "paypal", TransactionID: "PPUNDO00005", PaidOn: removed, Currency: "EUR", AmountCents: 1000, Category: "other", RemovedAt: &removed},
	} {
		e := e
		if err := db.Create(&e).Error; err != nil {
			t.Fatal(err)
		}
	}
	file := reversalHeader + undoRefund + "13.11.2026,Mara Esempio,Payment Refund,Completed,EUR,-10.00,PPUNDO00005,PPUNDO00001\n"
	a := decodeImport(t, uploadCSV(t, r, file, ""))
	if s := a.Summary; s.Duplicates != 2 || s.RefundsOrReversals != 0 || s.Skipped != 0 || a.Rows.AsExpense != 2 || len(a.Rows.Lines) != 0 {
		t.Fatalf("line b: %+v %+v", s, a.Rows)
	}
	db.Where("owner_user_id = ? AND transaction_id IN (?)", 7, []string{"PPUNDO00002", "PPUNDO00005"}).Delete(&data_models.InvoicingExpense{})
	again := decodeImport(t, uploadCSV(t, r, file, ""))
	if s := again.Summary; s.RefundsOrReversals != 2 || again.Rows.AsExpense != 0 {
		t.Fatalf("after the delete: %+v %+v", s, again.Rows)
	}
}

// Ruling 4, line e and the count identity: a return naming a stored
// withdrawal, a withdrawal and a return naming it in one file, and a refund
// with no Reference Txn ID all stay skipped with today's reason.
func TestImportPayPal_RowsNamingAWithdrawalStaySkipped(t *testing.T) {
	_, r := setupPayPalExpensesRouter(t, 7)
	decodeImport(t, uploadCSV(t, r, reversalHeader+"04.10.2026,,User Initiated Withdrawal,Completed,EUR,-80.00,PPWD00001,\n", ""))
	a := decodeImport(t, uploadCSV(t, r, reversalHeader+
		"20.10.2026,,Payment Reversal,Completed,EUR,80.00,PPRV00001,PPWD00001\n"+
		"05.10.2026,,User Initiated Withdrawal,Completed,EUR,-60.00,PPWD00002,\n"+
		"21.10.2026,,Payment Reversal,Completed,EUR,60.00,PPRV00002,PPWD00002\n"+
		"22.10.2026,Buyer,Payment Refund,Completed,EUR,-15.00,PPRF00001,\n", ""))
	s := a.Summary
	if s.RefundsOrReversals != 0 || s.SkippedReasons[paypalSkipReversal] != 2 || s.SkippedReasons[paypalSkipOutgoing] != 1 {
		t.Fatalf("summary: %+v", s)
	}
	if rows := listedRows(t, r); len(rows) != 0 {
		t.Errorf("rows: %+v", rows)
	}
}

// Another owner's payment is never found, nor one in another currency than
// the row's: such a row is stored and waits (line f).
func TestImportPayPal_ARowNeverFollowsAnotherBooksPaymentOrAnotherCurrency(t *testing.T) {
	db, r := setupPayPalExpensesRouter(t, 7)
	if err := db.Create(&data_models.InvoicingPayment{OwnerUserID: 8, Source: "paypal", TransactionID: "PPOTHER0001", Kind: "incoming",
		Currency: "EUR", GrossCents: 12000, Category: "paid_work", PaidOn: time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)}).Error; err != nil {
		t.Fatal(err)
	}
	decodeImport(t, uploadCSV(t, r, reversalHeader+undoPayment, ""))
	a := decodeImport(t, uploadCSV(t, r, reversalHeader+
		"20.10.2026,X,Payment Reversal,Completed,EUR,-120.00,R1,PPOTHER0001\n"+
		"20.10.2026,X,Payment Reversal,Completed,USD,-120.00,R4,PPUNDO00001\n", ""))
	if a.Rows.Unmatched != 2 || len(a.Rows.Lines) != 0 || a.Summary.RefundsOrReversals != 2 {
		t.Fatalf("answer: %+v %+v", a.Summary, a.Rows)
	}
	for id, row := range listedRows(t, r) {
		if row.PaymentID != nil {
			t.Errorf("%s follows payment %d", id, *row.PaymentID)
		}
	}
}

// Undone in full, on an issued invoice: the line names the invoice.
func TestImportPayPal_AReversalNamesTheIssuedInvoiceItsPaymentIsOn(t *testing.T) {
	f := newInvoiceFixture(t)
	draft := f.draft(t, 1) // TX2, €200.00
	if code, _, body := f.issue(draft); code != http.StatusOK {
		t.Fatalf("issue: %d %s", code, body)
	}
	f.draft(t, 2) // TX3, on a draft only
	a := decodeImport(t, uploadCSV(t, f.r, reversalHeader+
		"20.10.2026,Galerie Nord,Payment Reversal,Completed,EUR,-200.00,R2,TX2\n"+
		"20.10.2026,Galerie Nord,Payment Reversal,Completed,EUR,-300.00,R3,TX3\n", ""))
	if len(a.Rows.Lines) != 2 {
		t.Fatalf("lines: %+v", a.Rows.Lines)
	}
	byPayment := map[string]paypalRowLine{}
	for _, l := range a.Rows.Lines {
		byPayment[l.Payment.TransactionID] = l
	}
	if issued := byPayment["TX2"]; issued.Invoice == nil || issued.Invoice.ID != draft || issued.Invoice.InvoiceNumber == "" {
		t.Errorf("on an issued invoice: %+v", issued)
	}
	if onDraft := byPayment["TX3"]; onDraft.Invoice != nil {
		t.Errorf("on a draft: %+v", onDraft)
	}
}

// The expense confirm refuses a row stored beside its payment, as it refuses
// an invalid row.
func TestImportPayPalExpensesConfirm_RefusesAStoredRow(t *testing.T) {
	db, r := setupPayPalExpensesRouter(t, 7)
	decodeImport(t, uploadCSV(t, r, reversalHeader+undoPayment+undoRefund, ""))
	w := confirmPayPalExpenses(r, []paypalExpenseCandidate{{TransactionID: "PPUNDO00002", PaidOn: "2026-11-12", Currency: "EUR",
		AmountCents: 3000, PayeeName: "Mara Esempio"}}, "")
	if w.Code == http.StatusOK || !strings.Contains(w.Body.String(), "This PayPal row is a refund or reversal of a payment and cannot be added as an expense.") {
		t.Fatalf("confirm: %d %s", w.Code, w.Body.String())
	}
	var n int
	db.Model(&data_models.InvoicingExpense{}).Count(&n)
	if n != 0 {
		t.Errorf("%d expenses stored", n)
	}
}

// c76987: a row keeps its Fee as the file gives it, 0 when the file has no
// fee column, and nothing else differs.
func TestImportPayPal_ARowKeepsItsFee(t *testing.T) {
	withFee := "Date,Name,Type,Status,Currency,Gross,Fee,Transaction ID,Reference Txn ID\n" +
		"03.10.2026,Mara Esempio,Express Checkout Payment,Completed,EUR,120.00,-3.20,PPUNDO00001,\n" +
		"12.11.2026,Mara Esempio,Payment Refund,Completed,EUR,-30.00,0.80,PPUNDO00002,PPUNDO00001\n"
	fees := map[string]int64{}
	answers := map[string]importAnswer{}
	for name, file := range map[string]string{"fee": withFee, "none": reversalHeader + undoPayment + undoRefund} {
		db, r := setupPayPalExpensesRouter(t, 7)
		answers[name] = decodeImport(t, uploadCSV(t, r, file, ""))
		var row data_models.InvoicingPayPalRow
		db.Where("transaction_id = ?", "PPUNDO00002").First(&row)
		fees[name] = row.FeeCents
		if n := len(listedPayments(t, r, "")); n != 1 {
			t.Errorf("%s: %d payments listed", name, n)
		}
	}
	if fees["fee"] != 80 || fees["none"] != 0 {
		t.Errorf("fees: %v", fees)
	}
	if answers["fee"].Summary.RefundsOrReversals != answers["none"].Summary.RefundsOrReversals {
		t.Errorf("summaries differ: %+v %+v", answers["fee"].Summary, answers["none"].Summary)
	}
}

// Nothing that lists or looks up payments or expenses sees a row: it is in
// its own table, and a reader that does not know about rows leaves them out.
func TestImportPayPal_NoListOrLookUpReturnsARow(t *testing.T) {
	db, r := setupPayPalExpensesRouter(t, 7)
	decodeImport(t, uploadCSV(t, r, reversalHeader+undoRefund+
		"20.11.2026,Mara Esempio,Payment Reversal,Completed,EUR,-120.00,PPUNDO00003,PPUNDO00009\n", ""))
	if n := len(listedRows(t, r)); n != 2 {
		t.Fatalf("%d rows stored, want 2", n)
	}
	payments, err := data_models.ListInvoicingPayments(db, 7, "", "")
	if err != nil || len(payments) != 0 {
		t.Errorf("payments: %+v %v", payments, err)
	}
	removed, err := data_models.ListRemovedInvoicingPayments(db, 7)
	if err != nil || len(removed) != 0 {
		t.Errorf("removed payments: %+v %v", removed, err)
	}
	expenses, err := data_models.ListInvoicingExpenses(db, 7, "")
	if err != nil || len(expenses) != 0 {
		t.Errorf("expenses: %+v %v", expenses, err)
	}
	day := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	if twin, err := findPaymentTwin(db, 7, day, 3000, "EUR", []string{"Mara Esempio"}); twin != nil || err != nil {
		t.Errorf("payment twin: %+v %v", twin, err)
	}
	if twin, err := findExpenseTwin(db, 7, day, 3000, "EUR", "Mara Esempio"); twin != nil || err != nil {
		t.Errorf("expense twin: %+v %v", twin, err)
	}
}

func jsonID(id uint) string {
	b, _ := json.Marshal(id)
	return string(b)
}
