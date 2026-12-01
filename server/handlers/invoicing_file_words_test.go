package handlers

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"aspirant-online/server/data_models"
	"aspirant-online/server/invoicing_pdf"
)

// system_3 #12414 (design conventions §3.178, operator c76636 on #11498):
// German for every exported file; the screens stay English.

// Acceptance 1: the glossary, word for word.
func TestFileWords_GlossaryWordForWord(t *testing.T) {
	want := map[string]string{
		"materials and supplies": "Material und Zubehör",
		"studio rent and energy": "Studiomiete und Energie",
		"insurance and fees":     "Versicherungen und Beiträge",
		"advertising":            "Werbung",
		"travel":                 "Reisekosten",
		"office and postage":     "Bürobedarf und Porto",
		"phone and internet":     "Telefon und Internet",
		"advice":                 "Beratung",
		"training":               "Fortbildung",
		"other":                  "Sonstige Ausgaben",
	}
	if len(starterCategoryFileWords) != len(want) {
		t.Errorf("starter words: %d, want %d", len(starterCategoryFileWords), len(want))
	}
	for stored, word := range want {
		if got := starterCategoryFileWords[stored]; got != word {
			t.Errorf("%q prints %q, want %q", stored, got, word)
		}
	}
	// Every starter has a word: a new starter cannot reach a file in English.
	for _, starter := range data_models.DefaultExpenseCategories {
		if _, ok := starterCategoryFileWords[starter]; !ok {
			t.Errorf("starter %q has no German word", starter)
		}
	}
	statuses := map[string]string{"issued": "ausgestellt", "cancelled": "storniert"}
	if len(invoiceStatusFileWords) != len(statuses) {
		t.Errorf("status words: %d, want %d", len(invoiceStatusFileWords), len(statuses))
	}
	for stored, word := range statuses {
		if got := invoiceStatusFileWord(stored); got != word {
			t.Errorf("status %q prints %q, want %q", stored, got, word)
		}
	}
}

// Acceptance 3: a status with no German word fails here, never the export.
// The status constants are read from their source file, so a new one is
// walked without anyone listing it. A draft has no number and never reaches
// the invoice list CSV, which reads numbered invoices only.
func TestFileWords_EveryInvoiceStatusHasAWord(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "../data_models/invoicing_invoices.go", nil, 0)
	if err != nil {
		t.Fatalf("parse the status constants: %v", err)
	}
	walked := 0
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if !strings.HasPrefix(name.Name, "InvoiceStatus") || i >= len(spec.Values) {
				continue
			}
			lit, ok := spec.Values[i].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				continue
			}
			value, _ := strconv.Unquote(lit.Value)
			walked++
			if value == data_models.InvoiceStatusDraft {
				continue
			}
			if _, ok := invoiceStatusFileWords[value]; !ok {
				t.Errorf("%s (%q) has no German word for the invoice list CSV", name.Name, value)
			}
		}
		return true
	})
	if walked < 3 {
		t.Fatalf("walked %d status constants; the source moved", walked)
	}
	// The export never fails on a status with no word: it prints the stored value.
	if got := invoiceStatusFileWord("someday"); got != "someday" {
		t.Errorf("unknown status: %q", got)
	}
}

// filesFixture is one owner's book holding every case the negative test reads.
type filesFixture struct {
	*invoiceFixture
	pdfText string
}

func newFilesFixture(t *testing.T) *filesFixture {
	t.Helper()
	f := newInvoiceFixture(t)
	f.db.AutoMigrate(&data_models.InvoicingExpense{}, &data_models.InvoicingExpenseCategory{},
		&data_models.InvoicingBookSelection{}, &data_models.InvoicingBookPreset{})
	f.r.GET("/invoicing/export/clients.csv", ExportClientsCSVHandler)
	f.r.GET("/invoicing/export/book-report.csv", ExportBookReportHandler)
	owner := invoiceFixtureUser

	// Both statuses: 2026-001 issued, 2026-002 cancelled.
	for _, i := range []int{0, 1} {
		if code, _, body := f.issue(f.draft(t, i)); code != http.StatusOK {
			t.Fatalf("issue %d: %d %s", i, code, body)
		}
	}
	var second data_models.InvoicingInvoice
	f.db.Where("owner_user_id = ? AND invoice_number = ?", owner, "2026-002").First(&second)
	if w := invoicingDo(f.r, "POST", fmt.Sprintf("/invoicing/invoices/%d/cancel", second.ID), `{"reason":"Storno"}`); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body.String())
	}

	// Every payment method, with and without a reference, on one invoice.
	first := len(f.payments)
	n := 0
	for _, method := range data_models.PaymentMethods {
		for _, ref := range []string{"REF-" + method, ""} {
			n++
			cid := f.clientID
			p := data_models.InvoicingPayment{
				OwnerUserID: owner, Source: data_models.PaymentSourceManual, Entry: data_models.PaymentEntryManual,
				TransactionID: fmt.Sprintf("M-%016d", n), Method: method, Reference: ref, Kind: "incoming",
				Category: data_models.PaymentCategoryPaidWork, PaidOn: time.Date(2026, 8, n, 0, 0, 0, 0, time.UTC),
				Currency: "EUR", GrossCents: 1000, Note: fmt.Sprintf("Work %s", method), ClientID: &cid,
			}
			if err := f.db.Create(&p).Error; err != nil {
				t.Fatalf("seed manual payment: %v", err)
			}
			f.payments = append(f.payments, p)
		}
	}
	idx := make([]int, 0, n)
	for i := first; i < len(f.payments); i++ {
		idx = append(idx, i)
	}
	id := f.draft(t, idx...)
	if code, _, body := f.issue(id); code != http.StatusOK {
		t.Fatalf("issue the every-method invoice: %d %s", code, body)
	}
	var stored data_models.InvoicingInvoicePDF
	if err := f.db.Where("invoice_id = ?", id).First(&stored).Error; err != nil {
		t.Fatalf("stored PDF: %v", err)
	}

	// Every starter, in July; zir own categories, one of them removed.
	if err := data_models.EnsureDefaultExpenseCategories(f.db, owner); err != nil {
		t.Fatalf("seed starters: %v", err)
	}
	for i, starter := range data_models.DefaultExpenseCategories {
		seedExpense(t, f.db, owner, fmt.Sprintf("E-%d", i), "2026-07-20", starter, int64(100*(i+1)))
	}
	removed := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []data_models.InvoicingExpenseCategory{
		{OwnerUserID: owner, Name: "Reisekosten", CountsAs: "travel"},
		{OwnerUserID: owner, Name: "Ergebnis", CountsAs: "other"},
		{OwnerUserID: owner, Name: "Fees for the gallery", CountsAs: "other"},
		// Capitals and end spaces do not count, and a removed one does.
		{OwnerUserID: owner, Name: " einnahmen ", CountsAs: "other", RemovedAt: &removed},
	} {
		c := c
		if err := f.db.Create(&c).Error; err != nil {
			t.Fatalf("seed category %q: %v", c.Name, err)
		}
	}
	seedExpense(t, f.db, owner, "E-own-1", "2026-07-21", "Reisekosten", 777)
	seedExpense(t, f.db, owner, "E-own-2", "2026-07-22", "Ergebnis", 888)
	seedExpense(t, f.db, owner, "E-own-3", "2026-07-23", "Fees for the gallery", 999)

	// Two rows in two other currencies.
	usd := data_models.InvoicingPayment{
		OwnerUserID: owner, Source: "paypal", Entry: "import", TransactionID: "PP-USD", Kind: "incoming",
		Category: data_models.PaymentCategoryPaidWork, PaidOn: time.Date(2026, 7, 16, 0, 0, 0, 0, time.UTC), Currency: "USD", GrossCents: 10000,
	}
	gbp := data_models.InvoicingExpense{
		OwnerUserID: owner, Source: "paypal", Entry: "import", TransactionID: "PP-GBP", PaidOn: time.Date(2026, 7, 17, 0, 0, 0, 0, time.UTC),
		Currency: "GBP", AmountCents: 2500, Category: "travel",
	}
	for _, row := range []interface{}{&usd, &gbp} {
		if err := f.db.Create(row).Error; err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	withInvoicingClock(t, exportClock)
	return &filesFixture{invoiceFixture: f, pdfText: rawPDFText(t, stored.Content)}
}

func (f *filesFixture) get(t *testing.T, path string) ([][]string, string) {
	t.Helper()
	w := invoicingDo(f.r, "GET", path, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
	}
	cd := w.Header().Get("Content-Disposition")
	name := strings.TrimSuffix(strings.TrimPrefix(cd, `attachment; filename="`), `"`)
	return readClientsCSV(t, w.Body.String()), name
}

var (
	isoDay        = regexp.MustCompile(`\d{4}-\d{2}-\d{2}`)
	fileNameStamp = regexp.MustCompile(`-\d{4}-\d{2}-\d{2}-\d{4}\.`)
)

// appCellFault names what is wrong with a cell the app wrote, or "".
func appCellFault(cell string) string {
	folded := fileWordKey(cell)
	for _, starter := range data_models.DefaultExpenseCategories {
		if folded == starter {
			return "a stored starter name"
		}
	}
	switch {
	case folded == data_models.InvoiceStatusIssued || folded == data_models.InvoiceStatusCancelled:
		return "a stored status"
	case strings.Contains(cell, "per Bar") || strings.Contains(cell, "per Sonstige"):
		return "an English-built method"
	case isoDay.MatchString(cell):
		return "an ISO day"
	}
	return ""
}

func fileNameFault(name string) string {
	if isoDay.MatchString(fileNameStamp.ReplaceAllString(name, ".")) {
		return "an ISO day"
	}
	return ""
}

// Acceptance 2: no cell or line the app writes holds a stored word, an
// English method or an ISO day; every German word is found; the collision
// rule names the app's rows; zir own words come out as ze typed them.
func TestFileWords_NoStoredOrEnglishWordInAnyFile(t *testing.T) {
	f := newFilesFixture(t)
	typedCategories := map[string]bool{"Reisekosten": true, "Ergebnis": true, "Fees for the gallery": true, " einnahmen ": true}
	found := map[string]bool{}

	check := func(file string, rows [][]string, appColumns func(row int, col int) bool) {
		t.Helper()
		for i, row := range rows {
			for j, cell := range row {
				found[cell] = true
				if !appColumns(i, j) {
					continue
				}
				if fault := appCellFault(cell); fault != "" {
					t.Errorf("%s row %d column %d holds %s: %q", file, i, j, fault, cell)
				}
			}
		}
	}

	// The invoice list: number, status, the four dates and the money are the
	// app's; the client's name and address, the ids and the reason are typed.
	invoices, name := f.get(t, "/invoicing/export/invoices.csv")
	typedInvoiceColumn := map[int]bool{5: true, 6: true, 11: true, 13: true}
	check("invoices.csv", invoices, func(_, col int) bool { return !typedInvoiceColumn[col] })
	if fault := fileNameFault(name); fault != "" || !strings.HasPrefix(name, "Rechnungen-") {
		t.Errorf("invoice list file name %q: %s", name, fault)
	}
	if len(invoices) != 4 || invoices[1][1] != "ausgestellt" || invoices[2][1] != "storniert" || invoices[2][12] != "21.10.2026" {
		t.Errorf("invoice list rows: %q", invoices)
	}

	// The client list: the header and the two stamps are the app's.
	clients, name := f.get(t, "/invoicing/export/clients.csv")
	check("clients.csv", clients, func(row, col int) bool { return row == 0 || col >= 7 })
	if fault := fileNameFault(name); fault != "" || !strings.HasPrefix(name, "Kunden-") {
		t.Errorf("client list file name %q: %s", name, fault)
	}

	// The bookkeeping report: every cell but zir own categories' names.
	report, name := f.get(t, "/invoicing/export/book-report.csv")
	check("book-report.csv", report, func(row, col int) bool {
		return !(col == 0 && typedCategories[report[row][0]])
	})
	if fault := fileNameFault(name); fault != "" || !strings.HasPrefix(name, "Auswertung-nur-arbeit-") {
		t.Errorf("report file name %q: %s", name, fault)
	}
	if got := strings.Join(report[0], "|"); got != "Kategorie|Juli 2026 (Monat)|August 2026 (Monat)|Gesamt" {
		t.Errorf("report header: %s", got)
	}
	gesamt := func(label string) string {
		row := readBookReportRow(report, label)
		if row == nil {
			t.Errorf("no row %q in %q", label, report)
			return ""
		}
		return row[len(row)-1]
	}
	// The starter travel is the 5th starter, 5,00; zirs is 7,77.
	for label, want := range map[string]string{
		"Reisekosten (vorgegeben)": "5,00",
		"Reisekosten":              "7,77",
		"Ergebnis":                 "8,88",
		"Fees for the gallery":     "9,99",
	} {
		if got := gesamt(label); got != want {
			t.Errorf("%q totals %s, want %s", label, got, want)
		}
	}
	// The app's rows are marked: zir categories are named Ergebnis and, though
	// removed, " einnahmen ". "Ausgaben gesamt" has no namesake and stays.
	for _, app := range []string{"Einnahmen (vorgegeben)", "Ausgaben gesamt", "Ergebnis (vorgegeben)"} {
		if readBookReportRow(report, app) == nil {
			t.Errorf("no app row %q in %q", app, report)
		}
	}
	for _, unmarked := range []string{"Einnahmen", "Ausgaben gesamt (vorgegeben)"} {
		if readBookReportRow(report, unmarked) != nil {
			t.Errorf("row %q should not be there", unmarked)
		}
	}
	cents := func(label string) int64 {
		v, _ := strconv.ParseInt(strings.ReplaceAll(gesamt(label), ",", ""), 10, 64)
		return v
	}
	if got, want := cents("Ergebnis (vorgegeben)"), cents("Einnahmen (vorgegeben)")-cents("Ausgaben gesamt"); got != want || want == 0 {
		t.Errorf("Ergebnis (vorgegeben) = %d, want income less expenses %d", got, want)
	}
	if got := report[len(report)-1][0]; got != "Nicht enthalten: 2 Einträge in anderen Währungen (GBP, USD)" {
		t.Errorf("not-counted line: %q", got)
	}

	// The receipt's name.
	for ct, want := range map[string]string{"image/png": "Beleg-5.png", "application/pdf": "Beleg-5.pdf"} {
		if got := receiptDownloadFilename(5, ct); got != want {
			t.Errorf("receipt name for %s: %q, want %q", ct, got, want)
		}
	}

	// The invoice PDF's notes (pdftotext -raw, spaces taken out).
	for _, bad := range []string{"perBar", "perSonstige"} {
		if strings.Contains(f.pdfText, bad) {
			t.Errorf("the PDF prints %q: %s", bad, f.pdfText)
		}
	}
	for _, want := range []string{
		"Zahlungerhaltenam07.08.2026inbar(Transaktions-ID:REF-cash)",
		"Zahlungerhaltenam08.08.2026inbar",
		"Zahlungerhaltenam09.08.2026(Transaktions-ID:REF-other)",
		"Zahlungerhaltenam01.08.2026perBanküberweisung(Transaktions-ID:REF-bank_transfer)",
	} {
		if !strings.Contains(f.pdfText, want) {
			t.Errorf("the PDF lacks %q: %s", want, f.pdfText)
		}
	}
	if !strings.Contains(f.pdfText, "Zahlungerhaltenam10.08.2026") || strings.Contains(f.pdfText, "Zahlungerhaltenam10.08.2026per") {
		t.Errorf("Other without a reference is not the bare date line: %s", f.pdfText)
	}

	// Positive controls: every German word of the glossary is found.
	for _, word := range starterCategoryFileWords {
		if !found[word] && !found[word+" (vorgegeben)"] {
			t.Errorf("the report has no row %q", word)
		}
	}
	for _, word := range invoiceStatusFileWords {
		if !found[word] {
			t.Errorf("the invoice list has no status %q", word)
		}
	}
}

// Acceptance 4: the report's file name for each selection.
func TestFileWords_ReportFileNames(t *testing.T) {
	db := setupBookReportDB(t)
	r := bookReportRouter(db)
	withInvoicingClock(t, exportClock)
	name := func(query string) string {
		t.Helper()
		w := invoicingDo(r, "GET", "/invoicing/export/book-report.csv"+query, "")
		if w.Code != http.StatusOK {
			t.Fatalf("export: %d %s", w.Code, w.Body.String())
		}
		return strings.TrimSuffix(strings.TrimPrefix(w.Header().Get("Content-Disposition"), `attachment; filename="`), `"`)
	}
	const stamp = "-2026-11-06-1049.csv"
	expect := func(what, query, want string) {
		t.Helper()
		if got := name(query); got != want+stamp {
			t.Errorf("%s: %q, want %q", what, got, want+stamp)
		}
	}
	expect("Work only", "", "Auswertung-nur-arbeit")
	expect("one month", "?month=2026-03", "Auswertung-nur-arbeit-monat-2026-03")

	// Zir preset named "Nur Arbeit" keeps "nur-arbeit"; the built-in steps aside.
	own := createBookPreset(t, r, `{"name":"Nur Arbeit","income":["paid_work","gift"],"expense_all":false,"expense":["travel"]}`)
	putBookSelection(t, r, `{"income":["paid_work","gift"],"expense_all":false,"expense":["travel"],"preset":"`+own+`"}`)
	expect("zir Nur Arbeit", "", "Auswertung-nur-arbeit")
	putBookSelection(t, r, `{"income":["paid_work"],"expense_all":true,"expense":[],"preset":"work_only"}`)
	expect("Work only beside zir Nur Arbeit", "", "Auswertung-nur-arbeit-vorgegeben")
	putBookSelection(t, r, `{"income":["paid_work","gift"],"expense_all":false,"expense":[],"preset":"work_only"}`)
	expect("Work only changed beside zir Nur Arbeit", "", "Auswertung-nur-arbeit-vorgegeben-geaendert")

	// Zir preset named "Eigene Auswahl": no preset reads eigene-auswahl-vorgegeben.
	createBookPreset(t, r, `{"name":"Eigene Auswahl","income":["paid_work"],"expense_all":false,"expense":["advice"]}`)
	putBookSelection(t, r, `{"income":["paid_work"],"expense_all":false,"expense":["training"],"preset":""}`)
	expect("no preset beside zir Eigene Auswahl", "", "Auswertung-eigene-auswahl-vorgegeben")
	// A category word is never compared with a preset name.
	putBookSelection(t, r, `{"income":["paid_work","gift"],"expense_all":false,"expense":["travel"],"preset":"`+own+`"}`)
	expect("zir Nur Arbeit, one month", "?month=2026-03", "Auswertung-nur-arbeit-monat-2026-03")
}

// Acceptance 5: no stored invoice PDF is drawn again. A fixture PDF stored as
// an issued invoice's PDF is served byte for byte by the single download and
// in the ZIP; the merged route rebuilds the container, so its page reads as
// the fixture's does.
func TestFileWords_StoredPDFIsServedUnchanged(t *testing.T) {
	f := newInvoiceFixture(t)
	f.r.GET("/invoicing/export/invoices.zip", ExportInvoicesZipHandler)
	setupMergeRouter(f)
	id := f.draft(t, 0)
	if code, _, body := f.issue(id); code != http.StatusOK {
		t.Fatalf("issue: %d %s", code, body)
	}
	// An invoice issued before this build: its PDF says "per Bar".
	fixture, err := invoicing_pdf.Render(invoicing_pdf.Document{
		Title: "Rechnung", Notes: []string{"Zahlung erhalten am 20.07.2026 per Bar"},
	})
	if err != nil {
		t.Fatalf("render the fixture: %v", err)
	}
	sum := sha256.Sum256(fixture)
	digest := hex.EncodeToString(sum[:])
	if err := f.db.Model(&data_models.InvoicingInvoicePDF{}).Where("invoice_id = ?", id).
		UpdateColumns(map[string]interface{}{"content": fixture, "sha256": digest}).Error; err != nil {
		t.Fatalf("store the fixture: %v", err)
	}
	withInvoicingClock(t, exportClock)

	shaOf := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	single := invoicingDo(f.r, "GET", fmt.Sprintf("/invoicing/invoices/%d/pdf", id), "")
	if single.Code != http.StatusOK || shaOf(single.Body.Bytes()) != digest {
		t.Errorf("the single download is not the stored bytes: %d", single.Code)
	}

	z := invoicingDo(f.r, "GET", "/invoicing/export/invoices.zip", "")
	if z.Code != http.StatusOK {
		t.Fatalf("zip: %d %s", z.Code, z.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(z.Body.Bytes()), int64(z.Body.Len()))
	if err != nil {
		t.Fatalf("not a zip: %v", err)
	}
	pdfs := 0
	for _, entry := range zr.File {
		if !strings.HasSuffix(entry.Name, ".pdf") {
			continue
		}
		pdfs++
		rc, _ := entry.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		if shaOf(b) != digest {
			t.Errorf("the ZIP's %s is not the stored bytes", entry.Name)
		}
	}
	if pdfs != 1 {
		t.Errorf("the ZIP holds %d PDFs, want 1", pdfs)
	}

	merged := invoicingDo(f.r, "GET", fmt.Sprintf("/invoicing/export/invoices-merged.pdf?ids=%d", id), "")
	if merged.Code != http.StatusOK {
		t.Fatalf("merged: %d %s", merged.Code, merged.Body.String())
	}
	if got, want := rawPDFText(t, merged.Body.Bytes()), rawPDFText(t, fixture); got != want {
		t.Errorf("the merged page is not the fixture's:\n got %q\nwant %q", got, want)
	}
	if !strings.Contains(rawPDFText(t, merged.Body.Bytes()), "perBar") {
		t.Errorf("the stored wording was redrawn")
	}
}

// Acceptance 6: a cancel at 23:30 Berlin prints that day in Storniert am.
func TestFileWords_CancelLateInTheBerlinDay(t *testing.T) {
	f := newInvoiceFixture(t)
	id := f.draft(t, 0)
	if code, _, body := f.issue(id); code != http.StatusOK {
		t.Fatalf("issue: %d %s", code, body)
	}
	// 23:30 in Berlin on 21 October (summer time) is 21:30 UTC.
	withInvoicingClock(t, time.Date(2026, 10, 21, 21, 30, 0, 0, time.UTC))
	if w := invoicingDo(f.r, "POST", fmt.Sprintf("/invoicing/invoices/%d/cancel", id), `{"reason":"late"}`); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body.String())
	}
	rows := readClientsCSV(t, invoicingDo(f.r, "GET", "/invoicing/export/invoices.csv", "").Body.String())
	if len(rows) != 2 || rows[1][12] != "21.10.2026" {
		t.Errorf("Storniert am: %q", rows)
	}
}

// The bookkeeping CSV's month heads read "Juli 2026 (Monat)": the bare
// "Juli 2026" turns into a date in German Calc (design ack c82203 on system_3
// #12414). A key that does not parse is printed as given.
func TestFileWords_CSVMonthHead(t *testing.T) {
	for key, want := range map[string]string{
		"2026-07": "Juli 2026 (Monat)",
		"2026-03": "März 2026 (Monat)",
		"2026-12": "Dezember 2026 (Monat)",
		"bad":     "bad",
	} {
		if got := csvMonthHead(key); got != want {
			t.Errorf("csvMonthHead(%q) = %q, want %q", key, got, want)
		}
	}
}
