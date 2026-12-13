package handlers

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	"aspirant-online/server/data_models"

	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
)

// system_3 #12350-A2 (#13051): the bookkeeping CSV counts refund and reversal
// rows (rulings 3 and 9), and Delete for good takes a payment's rows with it
// (ruling 11). The names and ids are invented.

const (
	casePayment = "PPCASE00001"
	rowsLabel   = "Erstattungen und Rückbuchungen"
	returnLabel = "davon zurückerhaltene Rückbuchungen"
)

// setupBookRowsRouter is the import's router with the Book CSV and the
// expenses' row actions beside it, for one owner.
func setupBookRowsRouter(t *testing.T, owner uint) (*gorm.DB, *gin.Engine) {
	t.Helper()
	db, r := setupPayPalExpensesRouter(t, owner)
	// An expense's Delete for good reads its receipt.
	db.AutoMigrate(&data_models.InvoicingExpenseReceipt{})
	// The counting these tests pin, which the served handler has switched
	// off until the Book counts rows too (bookCountsPayPalRows).
	r.GET("/invoicing/export/book-report.csv", func(c *gin.Context) { exportBookReport(c, true) })
	registerExpenseRowActions(r)
	return db, r
}

// The served file, with the switch off: stored rows that would count, one of
// them alone in its own month, change no byte of it, with or without a month
// asked for. Deleting the switch (#13055) deletes this test.
func TestExportBookReport_SwitchedOffTheServedFileIsTodays(t *testing.T) {
	if bookCountsPayPalRows {
		t.Fatal("bookCountsPayPalRows is on; it is deleted, not turned on, with #13055")
	}
	db, r := setupBookRowsRouter(t, bookReportUser)
	r.GET("/invoicing/export/served-book-report.csv", ExportBookReportHandler)
	seedImportedPayment(t, db, bookReportUser, casePayment, "2026-10-03", "EUR", data_models.PaymentCategoryPaidWork, 12000)
	seedExpense(t, db, bookReportUser, "E1", "2026-10-20", "travel", 1000)
	queries := []string{"", "?month=2026-10", "?month=2026-11", "?month=2026-12"}
	before := map[string]string{}
	for _, q := range queries {
		before[q] = invoicingDo(r, "GET", "/invoicing/export/served-book-report.csv"+q, "").Body.String()
	}
	seedRows(t, db,
		row(bookReportUser, "R1", casePayment, data_models.PayPalRowRefundPaid, "2026-11-12", "EUR", 3000),
		row(bookReportUser, "V1", casePayment, data_models.PayPalRowReversal, "2026-11-20", "EUR", 9000),
		row(bookReportUser, "W1", casePayment, data_models.PayPalRowReversalReturned, "2026-12-05", "EUR", 9000))
	for _, q := range queries {
		if after := invoicingDo(r, "GET", "/invoicing/export/served-book-report.csv"+q, "").Body.String(); after != before[q] {
			t.Errorf("the served file changed for %q:\nbefore %q\nafter  %q", q, before[q], after)
		}
	}
	// The same rows, counted, do change it: the comparison above can fail.
	if counted := invoicingDo(r, "GET", "/invoicing/export/book-report.csv", "").Body.String(); counted == before[""] {
		t.Error("counting the rows left the file as it was; the off test proves nothing")
	}
}

// seedImportedPayment stores an imported PayPal payment of money in, as the
// import would.
func seedImportedPayment(t *testing.T, db *gorm.DB, owner uint, txn, day, currency, category string, cents int64) data_models.InvoicingPayment {
	t.Helper()
	p := data_models.InvoicingPayment{
		OwnerUserID: owner, Source: "paypal", TransactionID: txn, Entry: data_models.PaymentEntryImport,
		Kind: data_models.PaymentKindIncoming, Category: category, PaidOn: mustParseDay(t, day),
		Currency: currency, GrossCents: cents, SenderName: "Mara Esempio",
	}
	if err := db.Create(&p).Error; err != nil {
		t.Fatalf("seed payment %s: %v", txn, err)
	}
	return p
}

func seedRows(t *testing.T, db *gorm.DB, rows ...data_models.InvoicingPayPalRow) {
	t.Helper()
	if err := data_models.InsertInvoicingPayPalRows(db, rows); err != nil {
		t.Fatalf("seed rows: %v", err)
	}
}

func row(owner uint, txn, ref, kind, day, currency string, cents int64) data_models.InvoicingPayPalRow {
	d, _ := time.Parse("2006-01-02", day)
	return data_models.InvoicingPayPalRow{OwnerUserID: owner, TransactionID: txn, ReferenceTxnID: ref, Kind: kind,
		PaidOn: d, Currency: currency, AmountCents: cents}
}

func csvFile(t *testing.T, r *gin.Engine, query string) [][]string {
	t.Helper()
	w := invoicingDo(r, "GET", "/invoicing/export/book-report.csv"+query, "")
	if w.Code != http.StatusOK {
		t.Fatalf("export%s: %d %s", query, w.Code, w.Body.String())
	}
	return readClientsCSV(t, w.Body.String())
}

// expectRows checks each labelled row, and that each label in absent has no
// row in the file.
func expectRows(t *testing.T, rows [][]string, want map[string][]string, absent ...string) {
	t.Helper()
	for label, cells := range want {
		got := rows[0]
		if label != "Kategorie" {
			got = readBookReportRow(rows, label)
		}
		if joinRow(got) != joinRow(append([]string{label}, cells...)) {
			t.Errorf("%s: got %q want %q", label, got, append([]string{label}, cells...))
		}
	}
	for _, label := range absent {
		if got := readBookReportRow(rows, label); got != nil {
			t.Errorf("%s should have no row, got %q", label, got)
		}
	}
}

// labelIndex is the row's position in the file, -1 when it has none.
func labelIndex(rows [][]string, label string) int {
	for i, r := range rows {
		if len(r) > 0 && r[0] == label {
			return i
		}
	}
	return -1
}

// expectCaseABook is case A's file: the payment in October, the refund in
// November (the epic's table of readers, "Book CSV, all months").
func expectCaseABook(t *testing.T, r *gin.Engine) {
	t.Helper()
	rows := csvFile(t, r, "")
	expectRows(t, rows, map[string][]string{
		"Kategorie":       {"Oktober 2026 (Monat)", "November 2026 (Monat)", "Gesamt"},
		"Einnahmen":       {"120,00", "0,00", "120,00"},
		rowsLabel:         {"0,00", "30,00", "30,00"},
		"Ausgaben gesamt": {"0,00", "30,00", "30,00"},
		"Ergebnis":        {"120,00", "-30,00", "90,00"},
	}, returnLabel)
	if i, j := labelIndex(rows, rowsLabel), labelIndex(rows, "Ausgaben gesamt"); i < 0 || j != i+1 {
		t.Errorf("%q is at %d, %q at %d: want it directly before", rowsLabel, i, "Ausgaben gesamt", j)
	}
}

// expectNoRowFigure is the file of a book whose payment does not count: no
// refund row, and nothing in November.
func expectNoRowFigure(t *testing.T, r *gin.Engine) {
	t.Helper()
	rows := csvFile(t, r, "")
	for _, cell := range rows[0] {
		if cell == "November 2026 (Monat)" {
			t.Errorf("November has a column: %q", rows[0])
		}
	}
	expectRows(t, rows, nil, rowsLabel, returnLabel)
}

// Every case of the spec's table (A to S and L, testdata/paypal_rows_cases.json,
// which the client runs too): the file's months are the table's, and each
// month's Einnahmen, refund row, return row, Ausgaben gesamt and Ergebnis are
// the table's In and Out.
func TestExportBookReport_TheSpecsMoneyCases(t *testing.T) {
	for _, c := range loadPayPalRowsCases(t) {
		t.Run(c.Case, func(t *testing.T) {
			db, r := setupBookRowsRouter(t, bookReportUser)
			category := data_models.PaymentCategoryPaidWork
			if !c.PaymentCounts {
				category = data_models.PaymentCategoryUncategorised
			}
			seedImportedPayment(t, db, bookReportUser, casePayment, c.Payment.PaidOn, "EUR", category, c.Payment.AmountCents)
			for _, cr := range c.Rows {
				seedRows(t, db, row(bookReportUser, cr.TransactionID, casePayment, cr.Kind, cr.PaidOn, "EUR", cr.AmountCents))
			}

			months := make([]string, 0, len(c.Months))
			for m := range c.Months {
				months = append(months, m)
			}
			sort.Strings(months)
			paymentMonth := c.Payment.PaidOn[:7]
			figures := func(f func(m string) int64) ([]string, bool) {
				cells := []string{}
				var total int64
				any := false
				for _, m := range months {
					n := f(m)
					any = any || n != 0
					total += n
					cells = append(cells, csvMoney(n))
				}
				return append(cells, csvMoney(total)), any
			}
			header := []string{}
			for _, m := range months {
				header = append(header, csvMonthHead(m))
			}
			want := map[string][]string{"Kategorie": append(header, "Gesamt")}
			want["Einnahmen"], _ = figures(func(m string) int64 { return c.Months[m].InCents })
			want["Ausgaben gesamt"], _ = figures(func(m string) int64 { return c.Months[m].OutCents })
			want["Ergebnis"], _ = figures(func(m string) int64 { return c.Months[m].InCents - c.Months[m].OutCents })
			absent := []string{}
			if cells, any := figures(func(m string) int64 { return c.Months[m].OutCents }); any {
				want[rowsLabel] = cells
			} else {
				absent = append(absent, rowsLabel)
			}
			returned := func(m string) int64 {
				n := c.Months[m].InCents
				if c.PaymentCounts && m == paymentMonth {
					n -= c.Payment.AmountCents
				}
				return n
			}
			if cells, any := figures(returned); any {
				want[returnLabel] = cells
			} else {
				absent = append(absent, returnLabel)
			}
			rows := csvFile(t, r, "")
			expectRows(t, rows, want, absent...)
			if labelIndex(rows, returnLabel) >= 0 && labelIndex(rows, returnLabel) != labelIndex(rows, "Einnahmen")+1 {
				t.Errorf("%q is not directly under Einnahmen: %q", returnLabel, rows)
			}
		})
	}
}

// Case A's month file: ?month=2026-11 holds the November refund of an
// October payment, and November holds only that row. Case H's return is in
// Einnahmen and in the row directly under it.
func TestExportBookReport_ARowInItsOwnMonth(t *testing.T) {
	db, r := setupBookRowsRouter(t, bookReportUser)
	seedImportedPayment(t, db, bookReportUser, casePayment, "2026-10-03", "EUR", data_models.PaymentCategoryPaidWork, 12000)
	seedRows(t, db, row(bookReportUser, "R1", casePayment, data_models.PayPalRowRefundPaid, "2026-11-12", "EUR", 3000))
	expectCaseABook(t, r)
	expectRows(t, csvFile(t, r, "?month=2026-11"), map[string][]string{
		"Kategorie":       {"November 2026 (Monat)", "Gesamt"},
		"Einnahmen":       {"0,00", "0,00"},
		rowsLabel:         {"30,00", "30,00"},
		"Ausgaben gesamt": {"30,00", "30,00"},
		"Ergebnis":        {"-30,00", "-30,00"},
	}, returnLabel)
	// October's file has no refund in it, so no refund row.
	expectRows(t, csvFile(t, r, "?month=2026-10"), map[string][]string{
		"Einnahmen": {"120,00", "120,00"}, "Ausgaben gesamt": {"0,00", "0,00"},
	}, rowsLabel, returnLabel)

	db2, r2 := setupBookRowsRouter(t, bookReportUser)
	seedImportedPayment(t, db2, bookReportUser, casePayment, "2026-10-03", "EUR", data_models.PaymentCategoryPaidWork, 12000)
	seedRows(t, db2,
		row(bookReportUser, "V1", casePayment, data_models.PayPalRowReversal, "2026-11-20", "EUR", 12000),
		row(bookReportUser, "W1", casePayment, data_models.PayPalRowReversalReturned, "2026-12-05", "EUR", 12000))
	rows := csvFile(t, r2, "")
	expectRows(t, rows, map[string][]string{
		"Kategorie":       {"Oktober 2026 (Monat)", "November 2026 (Monat)", "Dezember 2026 (Monat)", "Gesamt"},
		"Einnahmen":       {"120,00", "0,00", "120,00", "240,00"},
		returnLabel:       {"0,00", "0,00", "120,00", "120,00"},
		rowsLabel:         {"0,00", "120,00", "0,00", "120,00"},
		"Ausgaben gesamt": {"0,00", "120,00", "0,00", "120,00"},
		"Ergebnis":        {"120,00", "-120,00", "120,00", "120,00"},
	})
	if labelIndex(rows, returnLabel) != labelIndex(rows, "Einnahmen")+1 {
		t.Errorf("%q is not directly under Einnahmen", returnLabel)
	}
}

// Case B and the reader table's other columns: the refund of an
// Uncategorised or removed payment adds nothing; set to Paid work, it is case
// A.
func TestExportBookReport_ARowCountsOnlyWhileItsPaymentDoes(t *testing.T) {
	db, r := setupBookRowsRouter(t, bookReportUser)
	p := seedImportedPayment(t, db, bookReportUser, casePayment, "2026-10-03", "EUR", data_models.PaymentCategoryUncategorised, 12000)
	seedRows(t, db, row(bookReportUser, "R1", casePayment, data_models.PayPalRowRefundPaid, "2026-11-12", "EUR", 3000))
	expectNoRowFigure(t, r)
	setPaidWork(t, r, p.ID)
	expectCaseABook(t, r)
	if w := invoicingDo(r, "POST", "/invoicing/payments/"+jsonID(p.ID)+"/remove", ""); w.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", w.Code, w.Body.String())
	}
	expectNoRowFigure(t, r)
	if w := invoicingDo(r, "POST", "/invoicing/payments/"+jsonID(p.ID)+"/restore", ""); w.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", w.Code, w.Body.String())
	}
	expectCaseABook(t, r)
}

// With no row that counts, the file is what it was before rows existed: a
// row with no payment, a row of an uncounted payment and another owner's row
// change no byte of it.
func TestExportBookReport_NoRowThatCountsLeavesTheFileAsItWas(t *testing.T) {
	db, r := setupBookRowsRouter(t, bookReportUser)
	seedImportedPayment(t, db, bookReportUser, casePayment, "2026-10-03", "EUR", data_models.PaymentCategoryPaidWork, 12000)
	seedImportedPayment(t, db, bookReportUser, "PPGIFT00001", "2026-09-01", "EUR", "gift", 5000)
	seedExpense(t, db, bookReportUser, "E1", "2026-10-20", "travel", 1000)
	before := invoicingDo(r, "GET", "/invoicing/export/book-report.csv", "").Body.String()
	seedRows(t, db,
		row(bookReportUser, "R1", "PPNOPAY0001", data_models.PayPalRowRefundPaid, "2026-11-12", "EUR", 3000),
		row(bookReportUser, "R2", "PPGIFT00001", data_models.PayPalRowReversal, "2026-12-01", "EUR", 5000),
		row(bookReportUser+1, "R3", casePayment, data_models.PayPalRowRefundPaid, "2026-11-12", "EUR", 3000))
	if after := invoicingDo(r, "GET", "/invoicing/export/book-report.csv", "").Body.String(); after != before {
		t.Errorf("the file changed:\nbefore %q\nafter  %q", before, after)
	}
}

// Ruling 8 and #12258: a refund of a payment in another currency is in the
// file's not-counted line with its payment, one entry for each row that
// counts, in its own month.
func TestExportBookReport_ARowOfAPaymentNotInEuros(t *testing.T) {
	db, r := setupBookRowsRouter(t, bookReportUser)
	seedImportedPayment(t, db, bookReportUser, casePayment, "2026-10-03", "USD", data_models.PaymentCategoryPaidWork, 12000)
	seedRows(t, db, row(bookReportUser, "R1", casePayment, data_models.PayPalRowRefundPaid, "2026-11-12", "USD", 3000))
	rows := csvFile(t, r, "")
	if got := rows[len(rows)-1][0]; got != "Nicht enthalten: 2 Einträge in anderer Währung (USD)" {
		t.Errorf("last row %q", got)
	}
	expectRows(t, rows, map[string][]string{"Kategorie": {"Gesamt"}}, rowsLabel, returnLabel)
	month := csvFile(t, r, "?month=2026-11")
	if got := month[len(month)-1][0]; got != "Nicht enthalten: 1 Eintrag in anderer Währung (USD)" {
		t.Errorf("November's last row %q", got)
	}
}

// §3.178 Decision 3: when one of zir categories has the row's name, compared
// without capitals and end spaces, the app's row reads "(vorgegeben)".
func TestExportBookReport_ARowNamedLikeZirCategory(t *testing.T) {
	db, r := setupBookRowsRouter(t, bookReportUser)
	for _, name := range []string{" erstattungen und rückbuchungen ", "Davon zurückerhaltene Rückbuchungen"} {
		if err := db.Create(&data_models.InvoicingExpenseCategory{OwnerUserID: bookReportUser, Name: name, CountsAs: "other"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	seedImportedPayment(t, db, bookReportUser, casePayment, "2026-10-03", "EUR", data_models.PaymentCategoryPaidWork, 12000)
	seedRows(t, db,
		row(bookReportUser, "V1", casePayment, data_models.PayPalRowReversal, "2026-11-20", "EUR", 12000),
		row(bookReportUser, "W1", casePayment, data_models.PayPalRowReversalReturned, "2026-12-05", "EUR", 12000))
	rows := csvFile(t, r, "")
	expectRows(t, rows, map[string][]string{
		rowsLabel + " (vorgegeben)":   {"0,00", "120,00", "0,00", "120,00"},
		returnLabel + " (vorgegeben)": {"0,00", "0,00", "120,00", "120,00"},
		"Ausgaben gesamt":             {"0,00", "120,00", "0,00", "120,00"},
	}, rowsLabel, returnLabel)
}

// deleteEvents is the owner's payment delete events, decoded.
func deleteEvents(t *testing.T, db *gorm.DB) []map[string]json.RawMessage {
	t.Helper()
	var events []data_models.InvoicingAuditEvent
	db.Where("action = ? AND entity_type = ?", invoicingActionDelete, invoicingEntityPayment).Order("id asc").Find(&events)
	out := []map[string]json.RawMessage{}
	for _, e := range events {
		var d map[string]json.RawMessage
		if err := json.Unmarshal([]byte(e.Details), &d); err != nil {
			t.Fatalf("details %q: %v", e.Details, err)
		}
		out = append(out, d)
	}
	return out
}

func paypalRowIDs(t *testing.T, db *gorm.DB, owner uint) []string {
	t.Helper()
	var ids []string
	db.Model(&data_models.InvoicingPayPalRow{}).Where("owner_user_id = ?", owner).Order("transaction_id asc").Pluck("transaction_id", &ids)
	return ids
}

// Ruling 11 on case A, and sequence 4: Delete for good deletes the payment's
// rows, a return that names its reversal among them, and the audit event
// keeps them. Another owner's rows with the same ids stay. A payment with no
// row records the event it always did. The refund's file again meets the
// tombstone (line d); entered again by hand with PayPal's id, the next import
// stores the refund (line c) and the file is case A's.
func TestPurgePayment_TakesItsPayPalRowsAndTheEventKeepsThem(t *testing.T) {
	db, r := setupBookRowsRouter(t, 7)
	decodeImport(t, uploadCSV(t, r, reversalHeader+undoPayment+undoRefund+
		"20.11.2026,Mara Esempio,Payment Reversal,Completed,EUR,-90.00,PPUNDO00003,PPUNDO00001\n"+
		"05.12.2026,Mara Esempio,Chargeback Reversal,Completed,EUR,90.00,PPUNDO00004,PPUNDO00003\n", ""))
	paid := storedPayment(t, r, "PPUNDO00001")
	setPaidWork(t, r, paid.ID)
	seedImportedPayment(t, db, 7, "PPOTHER0001", "2026-10-05", "EUR", data_models.PaymentCategoryPaidWork, 5000)
	seedRows(t, db, row(8, "PPUNDO00002", "PPUNDO00001", data_models.PayPalRowRefundPaid, "2026-11-12", "EUR", 3000))
	if got := paypalRowIDs(t, db, 7); len(got) != 3 {
		t.Fatalf("rows before: %q", got)
	}

	other := storedPayment(t, r, "PPOTHER0001")
	for _, id := range []uint{paid.ID, other.ID} {
		if w := invoicingDo(r, "POST", "/invoicing/payments/"+jsonID(id)+"/remove", ""); w.Code != http.StatusOK {
			t.Fatalf("remove: %d %s", w.Code, w.Body.String())
		}
	}
	// Remove takes nothing away: the rows wait for a restore.
	if got := paypalRowIDs(t, db, 7); len(got) != 3 {
		t.Fatalf("rows after remove: %q", got)
	}
	if w := invoicingDo(r, "POST", "/invoicing/payments/purge", `{"ids":[`+jsonID(paid.ID)+`,`+jsonID(other.ID)+`]}`); w.Code != http.StatusOK {
		t.Fatalf("purge: %d %s", w.Code, w.Body.String())
	}
	if got := paypalRowIDs(t, db, 7); len(got) != 0 {
		t.Errorf("rows after the delete: %q", got)
	}
	if got := paypalRowIDs(t, db, 8); joinRow(got) != "PPUNDO00002" {
		t.Errorf("the other owner's rows: %q", got)
	}
	events := deleteEvents(t, db)
	if len(events) != 2 {
		t.Fatalf("%d delete events", len(events))
	}
	var kept []data_models.InvoicingPayPalRow
	if err := json.Unmarshal(events[0]["paypal_rows"], &kept); err != nil {
		t.Fatalf("paypal_rows %s: %v", events[0]["paypal_rows"], err)
	}
	got := []string{}
	for _, k := range kept {
		got = append(got, k.TransactionID+":"+k.Kind+":"+k.ReferenceTxnID)
	}
	sort.Strings(got)
	if want := "PPUNDO00002:refund_paid:PPUNDO00001|PPUNDO00003:reversal:PPUNDO00001|PPUNDO00004:reversal_returned:PPUNDO00003"; joinRow(got) != want {
		t.Errorf("the event keeps %q, want %q", joinRow(got), want)
	}
	if _, ok := events[1]["paypal_rows"]; ok {
		t.Errorf("a payment with no row records paypal_rows: %v", events[1])
	}
	if _, ok := events[0]["before"]; !ok {
		t.Errorf("the event lost the payment: %v", events[0])
	}
	expectNoRowFigure(t, r)

	d := decodeImport(t, uploadCSV(t, r, reversalHeader+undoRefund, ""))
	if s := d.Summary; s.DeletedEarlier != 1 || s.RefundsOrReversals != 0 {
		t.Fatalf("line d: %+v", s)
	}
	byHand := data_models.InvoicingPayment{OwnerUserID: 7, Source: data_models.PaymentSourceManual, TransactionID: "M-1",
		Entry: data_models.PaymentEntryManual, Method: "paypal", Reference: "PPUNDO00001", Kind: "incoming",
		PaidOn: mustParseDay(t, "2026-10-03"), Currency: "EUR", GrossCents: 12000, Category: data_models.PaymentCategoryPaidWork}
	if err := db.Create(&byHand).Error; err != nil {
		t.Fatal(err)
	}
	c := decodeImport(t, uploadCSV(t, r, reversalHeader+undoRefund, ""))
	if s := c.Summary; s.RefundsOrReversals != 1 {
		t.Fatalf("line c: %+v", s)
	}
	expectCaseABook(t, r)
}

// Ruling 11's last line: a hand-entered payment, never imported, leaves no
// tombstone under PayPal's id when it is deleted for good. Its row goes with
// it, and the next import stores the row again (line f), to wait for a
// payment.
func TestPurgePayment_AHandEnteredPaymentsRowComesBackToWait(t *testing.T) {
	db, r := setupBookRowsRouter(t, 7)
	byHand := data_models.InvoicingPayment{OwnerUserID: 7, Source: data_models.PaymentSourceManual, TransactionID: "M-1",
		Entry: data_models.PaymentEntryManual, Method: "paypal", Reference: "PPUNDO00001", Kind: "incoming",
		PaidOn: mustParseDay(t, "2026-10-03"), Currency: "EUR", GrossCents: 12000, Category: data_models.PaymentCategoryPaidWork}
	if err := db.Create(&byHand).Error; err != nil {
		t.Fatal(err)
	}
	decodeImport(t, uploadCSV(t, r, reversalHeader+undoRefund, ""))
	expectCaseABook(t, r)
	for _, step := range []string{"remove", "purge"} {
		if w := invoicingDo(r, "POST", "/invoicing/payments/"+jsonID(byHand.ID)+"/"+step, ""); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", step, w.Code, w.Body.String())
		}
	}
	if got := paypalRowIDs(t, db, 7); len(got) != 0 {
		t.Errorf("rows after the delete: %q", got)
	}
	again := decodeImport(t, uploadCSV(t, r, reversalHeader+undoRefund, ""))
	if s := again.Summary; s.RefundsOrReversals != 1 || s.DeletedEarlier != 0 {
		t.Fatalf("line f: %+v", s)
	}
	if rows := listedRows(t, r); rows["PPUNDO00002"].PaymentID != nil {
		t.Errorf("the row follows a payment: %+v", rows)
	}
	expectNoRowFigure(t, r)
}

// The spec's sequences, each ending in case A's file (sequence 7 in case
// H's). Sequence 4 is in TestPurgePayment_TakesItsPayPalRowsAndTheEventKeepsThem.
func TestExportBookReport_TheSpecsSequences(t *testing.T) {
	importFile := func(t *testing.T, r *gin.Engine, lines ...string) {
		t.Helper()
		w := uploadCSV(t, r, reversalHeader+strings.Join(lines, ""), "")
		if w.Code != http.StatusOK {
			t.Fatalf("import: %d %s", w.Code, w.Body.String())
		}
	}
	paidWork := func(t *testing.T, r *gin.Engine) uint {
		t.Helper()
		p := storedPayment(t, r, "PPUNDO00001")
		setPaidWork(t, r, p.ID)
		return p.ID
	}
	act := func(t *testing.T, r *gin.Engine, path string) {
		t.Helper()
		if w := invoicingDo(r, "POST", path, ""); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}

	t.Run("1 the refund's file before the payment's", func(t *testing.T) {
		_, r := setupBookRowsRouter(t, 7)
		importFile(t, r, undoRefund)
		importFile(t, r, undoPayment)
		paidWork(t, r)
		expectCaseABook(t, r)
	})
	t.Run("2 the payment removed when the refund arrives, then restored", func(t *testing.T) {
		_, r := setupBookRowsRouter(t, 7)
		importFile(t, r, undoPayment)
		id := paidWork(t, r)
		act(t, r, "/invoicing/payments/"+jsonID(id)+"/remove")
		importFile(t, r, undoRefund)
		expectNoRowFigure(t, r)
		act(t, r, "/invoicing/payments/"+jsonID(id)+"/restore")
		expectCaseABook(t, r)
	})
	t.Run("3 a hand-entered PayPal payment, never imported", func(t *testing.T) {
		db, r := setupBookRowsRouter(t, 7)
		byHand := data_models.InvoicingPayment{OwnerUserID: 7, Source: data_models.PaymentSourceManual, TransactionID: "M-1",
			Entry: data_models.PaymentEntryManual, Method: "paypal", Reference: "PPUNDO00001", Kind: "incoming",
			PaidOn: mustParseDay(t, "2026-10-03"), Currency: "EUR", GrossCents: 12000, Category: data_models.PaymentCategoryPaidWork}
		if err := db.Create(&byHand).Error; err != nil {
			t.Fatal(err)
		}
		importFile(t, r, undoRefund)
		expectCaseABook(t, r)
	})
	t.Run("5 a file that overlaps one already imported", func(t *testing.T) {
		_, r := setupBookRowsRouter(t, 7)
		importFile(t, r, undoPayment)
		paidWork(t, r)
		importFile(t, r, undoPayment, undoRefund)
		importFile(t, r, undoPayment, undoRefund)
		expectCaseABook(t, r)
	})
	t.Run("6 the refund confirmed as an expense before this build", func(t *testing.T) {
		db, r := setupBookRowsRouter(t, 7)
		importFile(t, r, undoPayment)
		paidWork(t, r)
		e := data_models.InvoicingExpense{OwnerUserID: 7, Source: "paypal", TransactionID: "PPUNDO00002", Entry: "import",
			PaidOn: mustParseDay(t, "2026-11-12"), Currency: "EUR", AmountCents: 3000, Category: "other"}
		if err := db.Create(&e).Error; err != nil {
			t.Fatal(err)
		}
		importFile(t, r, undoPayment, undoRefund)
		if got := paypalRowIDs(t, db, 7); len(got) != 0 {
			t.Fatalf("line b stores nothing: %q", got)
		}
		expectRows(t, csvFile(t, r, ""), nil, rowsLabel)
		act(t, r, "/invoicing/expenses/"+jsonID(e.ID)+"/remove")
		act(t, r, "/invoicing/expenses/"+jsonID(e.ID)+"/purge")
		importFile(t, r, undoPayment, undoRefund)
		expectCaseABook(t, r)
	})
	t.Run("7 case H, the return naming its reversal", func(t *testing.T) {
		_, r := setupBookRowsRouter(t, 7)
		importFile(t, r, undoPayment,
			"20.11.2026,Mara Esempio,Payment Reversal,Completed,EUR,-120.00,PPUNDO00003,PPUNDO00001\n",
			"05.12.2026,Mara Esempio,Chargeback Reversal,Completed,EUR,120.00,PPUNDO00004,PPUNDO00003\n")
		paidWork(t, r)
		expectRows(t, csvFile(t, r, ""), map[string][]string{
			"Kategorie":       {"Oktober 2026 (Monat)", "November 2026 (Monat)", "Dezember 2026 (Monat)", "Gesamt"},
			"Einnahmen":       {"120,00", "0,00", "120,00", "240,00"},
			returnLabel:       {"0,00", "0,00", "120,00", "120,00"},
			rowsLabel:         {"0,00", "120,00", "0,00", "120,00"},
			"Ausgaben gesamt": {"0,00", "120,00", "0,00", "120,00"},
			"Ergebnis":        {"120,00", "-120,00", "120,00", "120,00"},
		})
	})
}
