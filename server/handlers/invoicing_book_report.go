package handlers

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"aspirant-online/server/data_models"

	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
)

// ExportBookReportHandler exports the Book tab's income and expenses as a
// standard bookkeeping grid (system_3 #10414-E; design_agent ruling, report
// 886 §2: "a grid with categories down the side, months across the top,
// totals, and the result"; operator c63757: treat it as standard bookkeeping,
// not a Jobcenter-specific form). Rows: one Income row, one row per counted
// expense category (including any the owner added), a total-expenses row, and
// a result row. Columns: one per calendar month that actually has a counted
// entry, oldest first, plus a Total column. No validation gate
// (ExportClientsCSVHandler's own precedent): a bookkeeping report has no
// invoice-numbering integrity to check.
//
// It counts the same rows as the Book, under zir current selection (system_3
// #10555-B2, design §3.143 Decision 7, operator c65431): an incoming payment
// counts when its category is in the selection's money in, an expense when
// its category is in its money out, and Private never. Removed rows never
// count (the list reads leave them out). So under Work only, income no longer
// includes payments marked Gift, Loan, Refund, Other or Uncategorised: a
// stated change to the report (c65404). The file is named after the
// selection, e.g. Auswertung-nur-arbeit-2026-11-11-1430.csv (system_3 #12414,
// §3.178: German for every exported file).
//
// One month alone (system_3 #11634, #11497 item 12; operator c70883 on
// #10985): with ?month=YYYY-MM only the entries paid in that month are
// counted. The rows are the same; the columns are that month and Gesamt, and
// the month's column is there even when nothing was counted in it, so the
// file always says which month it is for. The file is then named
// Auswertung-<selection>-monat-YYYY-MM-<stamp>.csv. Without the parameter
// nothing changes. A month that is not a calendar month written YYYY-MM is
// refused before anything is read, and no export is recorded.
//
// PayPal refund and reversal rows (system_3 #12350, rulings 3 and 9): a row
// counts while its payment counts, for what it changes in what is taken back
// of that payment, on its own day. What Refunds paid and Reversals take is
// the row "Erstattungen und Rückbuchungen", before "Ausgaben gesamt" and
// inside it; what a Reversal returned gives back is in "Einnahmen" and in
// "davon zurückerhaltene Rückbuchungen" directly under it. Each is there only
// when it has a figure in a month of the file, and a month that holds only a
// row has its column. A book with no row that counts gets the file it got
// before rows existed.
//
// The fees taken from payments (system_3 #12411, rulings 1, 2 and 8): each
// counted payment whose source is PayPal or N26 adds its stored fee, as a
// positive amount, to "PayPal-Gebühren" or "N26-Gebühren" in its own month.
// The rows stand after "Erstattungen und Rückbuchungen" and inside "Ausgaben
// gesamt", so "Ergebnis" is what was left after the fees, as on the Book. A
// fee counts whatever expense categories the selection counts, and only while
// its payment counts. Each row is there only when it has a figure in a month
// of the file. A book with no fee gets the file it got before.
func ExportBookReportHandler(c *gin.Context) {
	db := c.MustGet("db").(*gorm.DB)
	owner := invoicingUserID(c)

	month := strings.TrimSpace(c.Query("month"))
	if month != "" {
		if _, err := time.Parse("2006-01", month); err != nil {
			RespondWithError(c, http.StatusBadRequest, "month must be a calendar month written YYYY-MM, for example 2026-07")
			return
		}
	}

	selection, presets, err := readBookSelection(db, owner)
	if err != nil {
		respondInvoicingInternal(c, nil, "exporting the book report", err)
		return
	}
	counting := selection.BookCounting

	allPayments, err := data_models.ListInvoicingPayments(db, owner, "incoming", "")
	if err != nil {
		respondInvoicingInternal(c, nil, "exporting the book report", err)
		return
	}
	payments := make([]data_models.InvoicingPayment, 0, len(allPayments))
	for _, p := range allPayments {
		if bookCountsIncome(counting, p.Category) {
			payments = append(payments, p)
		}
	}
	allExpenses, err := data_models.ListInvoicingExpenses(db, owner, "")
	if err != nil {
		respondInvoicingInternal(c, nil, "exporting the book report", err)
		return
	}
	expenses := make([]data_models.InvoicingExpense, 0, len(allExpenses))
	for _, e := range allExpenses {
		if bookCountsExpense(counting, e.Category) {
			expenses = append(expenses, e)
		}
	}
	categories, err := data_models.ListInvoicingExpenseCategories(db, owner)
	if err != nil {
		respondInvoicingInternal(c, nil, "exporting the book report", err)
		return
	}

	// A refund or reversal row counts only while its payment counts
	// (system_3 #12350, ruling 3), so its moves are read from the counted
	// payments alone. The Book's screen counts the same rows (#13055).
	moves, err := bookRowMoves(db, owner, payments)
	if err != nil {
		respondInvoicingInternal(c, nil, "exporting the book report", err)
		return
	}

	// The Book counts euros (system_3 #12258): a counted row in another
	// currency is left out of every sum, and the file says so in its last row.
	// A refund or reversal of such a payment is in that count too, one for
	// each row that counts (ruling 8).
	payments, expenses, leftOut := euroRowsOnly(payments, expenses, month)
	moves = euroMovesOnly(moves, month, leftOut)

	// A row is placed by its own day, and a month that holds only a row gets
	// its column (ruling 9).
	months := bookReportMonths(payments, expenses, moves)
	if month != "" {
		payments = paymentsPaidIn(payments, month)
		expenses = expensesPaidIn(expenses, month)
		moves = movesIn(moves, month)
		months = []string{month}
	}

	incomeByMonth := map[string]int64{}
	for _, p := range payments {
		incomeByMonth[p.PaidOn.Format("2006-01")] += p.GrossCents
	}
	// "Einnahmen" includes what a Reversal returned counts, and
	// "davon zurückerhaltene Rückbuchungen" shows that part; what a Refund
	// paid or a Reversal counts is "Erstattungen und Rückbuchungen", inside
	// "Ausgaben gesamt" (ruling 9, §3.174 Decision 7).
	returnedByMonth := map[string]int64{}
	takenBackByMonth := map[string]int64{}
	for _, m := range moves {
		incomeByMonth[m.Month] += m.InCents
		returnedByMonth[m.Month] += m.InCents
		takenBackByMonth[m.Month] += m.OutCents
	}
	expenseByCategoryMonth := map[string]map[string]int64{}
	for _, e := range expenses {
		m := e.PaidOn.Format("2006-01")
		if expenseByCategoryMonth[e.Category] == nil {
			expenseByCategoryMonth[e.Category] = map[string]int64{}
		}
		expenseByCategoryMonth[e.Category][m] += e.AmountCents
	}

	// The months print in German as "Juli 2026 (Monat)", which stays text
	// in Calc (system_3 #12414, §3.178); the sums stay keyed by "2006-01".
	header := []string{"Kategorie"}
	for _, m := range months {
		header = append(header, csvMonthHead(m))
	}
	header = append(header, "Gesamt")

	// A row the app names reads "<word> (vorgegeben)" when one of zir own
	// categories has that name (§3.178 Decision 3).
	appWords := newAppWordsInFile(categories)

	rows := [][]string{bookReportRow(appWords.label("Einnahmen"), months, incomeByMonth)}
	// Each new row is there only when it has a figure in a month of this
	// file. Its label takes " (vorgegeben)" when one of zir categories has
	// its name (§3.178 Decision 3, which lists "Erstattungen und
	// Rückbuchungen" and came after #12350's " (PayPal)").
	if hasFigure(months, returnedByMonth) {
		rows = append(rows, bookReportRow(appWords.label("davon zurückerhaltene Rückbuchungen"), months, returnedByMonth))
	}

	totalExpenseByMonth := map[string]int64{}
	for _, cat := range categories {
		if !bookCountsExpense(counting, cat.Name) {
			continue
		}
		byMonth := expenseByCategoryMonth[cat.Name]
		label := cat.Name
		if data_models.IsStarterExpenseCategory(cat.Name) {
			label = appWords.label(expenseCategoryFileWord(cat.Name))
		}
		rows = append(rows, bookReportRow(label, months, byMonth))
		for _, m := range months {
			totalExpenseByMonth[m] += byMonth[m]
		}
	}
	if hasFigure(months, takenBackByMonth) {
		rows = append(rows, bookReportRow(appWords.label("Erstattungen und Rückbuchungen"), months, takenBackByMonth))
		for _, m := range months {
			totalExpenseByMonth[m] += takenBackByMonth[m]
		}
	}
	// payments is the counted euro payments of the file's months, so a fee
	// is read only where its payment counts (ruling 2), and a month that holds
	// a fee already has its column.
	for _, provider := range bookFeeProviders {
		feeByMonth := bookFeesByMonth(payments, provider.source)
		if !hasFigure(months, feeByMonth) {
			continue
		}
		rows = append(rows, bookReportRow(appWords.feeLabel(provider.fileWord), months, feeByMonth))
		for _, m := range months {
			totalExpenseByMonth[m] += feeByMonth[m]
		}
	}
	rows = append(rows, bookReportRow(appWords.label("Ausgaben gesamt"), months, totalExpenseByMonth))

	resultByMonth := map[string]int64{}
	for _, m := range months {
		resultByMonth[m] = incomeByMonth[m] - totalExpenseByMonth[m]
	}
	rows = append(rows, bookReportRow(appWords.label("Ergebnis"), months, resultByMonth))
	if line := notCountedLine(leftOut); line != "" {
		row := make([]string, len(header))
		row[0] = line
		rows = append(rows, row)
	}

	content, err := writeCSV(header, rows)
	if err != nil {
		respondInvoicingInternal(c, nil, "exporting the book report", err)
		return
	}
	name := bookSelectionFileName(selection, presets)
	fileName := "Auswertung-" + name
	details := gin.H{"kind": "book_report_csv", "months": len(months), "selection": name}
	if month != "" {
		fileName += "-monat-" + month
		details["month"] = month
	}
	serveCSV(c, db, exportFilename(fileName, "csv"), content, details)
}

// bookFeeProviders are the sources whose fees the Book counts, in the order
// their rows stand (system_3 #12411, rulings 1 and 5): PayPal, then N26. A
// payment of any other source adds no fee, whatever it stores, and so does
// one entered by hand ("manual"), also when its method is PayPal.
var bookFeeProviders = []struct{ source, fileWord string }{
	{"paypal", "PayPal-Gebühren"},
	{data_models.PaymentSourceN26, "N26-Gebühren"},
}

// paymentFeeCents is what the provider took from a payment, as a positive
// amount: PayPal rows store the fee negative and N26 rows positive (system_3
// #12273 item 2), so the absolute value reads both as one. The stored net is
// never read, so a fee larger than its payment counts in full (case Q).
func paymentFeeCents(p data_models.InvoicingPayment) int64 {
	if p.FeeCents < 0 {
		return -p.FeeCents
	}
	return p.FeeCents
}

// bookFeesByMonth sums, by the month of each payment's day, the fees of the
// payments from source.
func bookFeesByMonth(payments []data_models.InvoicingPayment, source string) map[string]int64 {
	byMonth := map[string]int64{}
	for _, p := range payments {
		if p.Source == source {
			byMonth[p.PaidOn.Format("2006-01")] += paymentFeeCents(p)
		}
	}
	return byMonth
}

// feeLabel names a fee row. When one of the owner's own categories has its
// name, it reads "<word> (aus Zahlungen)" (system_3 #12411 ruling 8, kept by
// c77047): the fee row is not that category, and says where it comes from.
func (own appWordsInFile) feeLabel(word string) string {
	if own[fileWordKey(word)] {
		return word + " (aus Zahlungen)"
	}
	return word
}

// paymentsPaidIn keeps the payments paid in the given YYYY-MM month.
func paymentsPaidIn(payments []data_models.InvoicingPayment, month string) []data_models.InvoicingPayment {
	out := make([]data_models.InvoicingPayment, 0, len(payments))
	for _, p := range payments {
		if p.PaidOn.Format("2006-01") == month {
			out = append(out, p)
		}
	}
	return out
}

// expensesPaidIn keeps the expenses paid in the given YYYY-MM month.
func expensesPaidIn(expenses []data_models.InvoicingExpense, month string) []data_models.InvoicingExpense {
	out := make([]data_models.InvoicingExpense, 0, len(expenses))
	for _, e := range expenses {
		if e.PaidOn.Format("2006-01") == month {
			out = append(out, e)
		}
	}
	return out
}

// bookCountsIncome reports whether an incoming payment of this category
// counts under the selection.
func bookCountsIncome(b data_models.BookCounting, category string) bool {
	for _, c := range b.Income {
		if c == category {
			return true
		}
	}
	return false
}

// bookCountsExpense reports whether an expense of this category counts under
// the selection. Private never counts, whatever the selection says.
func bookCountsExpense(b data_models.BookCounting, category string) bool {
	if strings.EqualFold(category, data_models.ExpenseCategoryPrivate) {
		return false
	}
	if b.ExpenseAll {
		return true
	}
	for _, c := range b.Expense {
		if c == category {
			return true
		}
	}
	return false
}

// bookSelectionFileName names the selection for the report's file name
// (§3.143 Decisions 7 and 8; in German since system_3 #12414, §3.178):
//   - the built-in Work only, found by its id, never its name: "nur-arbeit";
//   - zir preset: the slug of zir name ("jobcenter"), or "auswahl-<id>" when
//     the name leaves no slug;
//   - either one with "-geaendert" when the ticks differ from it;
//   - no preset (ze deleted the one it came from): "eigene-auswahl".
//
// When one of zir presets has the slug "nur-arbeit" or "eigene-auswahl", the
// built-in's name reads "nur-arbeit-vorgegeben" or "eigene-auswahl-vorgegeben"
// ("-vorgegeben" before "-geaendert"), so the two never share a name. A preset
// is compared with these two names only. The result is lowercase ASCII
// letters, digits and '-' only, so it is safe inside the Content-Disposition
// header's quotes.
func bookSelectionFileName(s bookSelectionView, presets []bookPresetView) string {
	const workOnly, custom, builtinMark = "nur-arbeit", "eigene-auswahl", "-vorgegeben"
	ownSlugs := map[string]bool{}
	for _, p := range presets {
		if !p.Builtin {
			ownSlugs[fileNameSlug(p.Name)] = true
		}
	}
	name := ""
	if s.Preset == data_models.BookPresetWorkOnly {
		name = workOnly
		if ownSlugs[workOnly] {
			name += builtinMark
		}
	} else {
		for _, p := range presets {
			if p.Builtin || p.ID != s.Preset {
				continue
			}
			name = fileNameSlug(p.Name)
			if name == "" {
				name = "auswahl-" + p.ID
			}
		}
	}
	if name == "" {
		if ownSlugs[custom] {
			return custom + builtinMark
		}
		return custom
	}
	if s.Changed {
		name += "-geaendert"
	}
	return name
}

var fileNameTransliterations = strings.NewReplacer("ä", "ae", "ö", "oe", "ü", "ue", "ß", "ss")

// fileNameSlug lowercases name, spells out German umlauts and ß, and turns
// every run of anything else that is not an ASCII letter or digit into one
// '-', trimmed at both ends. It returns "" when nothing is left.
func fileNameSlug(name string) string {
	s := fileNameTransliterations.Replace(strings.ToLower(name))
	var b strings.Builder
	dash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
			continue
		}
		dash = true
	}
	return b.String()
}

// bookReportMonths is every calendar month ("2006-01") that has an incoming
// payment, an expense or a refund or reversal row that counts, oldest first — the same set of months the Book
// tab's own grouping shows (BookPanel.vue's months computed), not a
// continuous zero-filled range: a month with nothing in it is left out
// rather than printed as a column of zeroes.
func bookReportMonths(payments []data_models.InvoicingPayment, expenses []data_models.InvoicingExpense, moves []bookRowMove) []string {
	seen := map[string]bool{}
	for _, m := range moves {
		seen[m.Month] = true
	}
	for _, p := range payments {
		seen[p.PaidOn.Format("2006-01")] = true
	}
	for _, e := range expenses {
		seen[e.PaidOn.Format("2006-01")] = true
	}
	months := make([]string, 0, len(seen))
	for m := range seen {
		months = append(months, m)
	}
	sort.Strings(months)
	return months
}

func bookReportRow(label string, months []string, byMonth map[string]int64) []string {
	row := make([]string, 0, len(months)+2)
	row = append(row, spreadsheetSafe(label))
	var total int64
	for _, m := range months {
		cents := byMonth[m]
		total += cents
		row = append(row, csvMoney(cents))
	}
	row = append(row, csvMoney(total))
	return row
}

// euroRowsOnly splits off the counted rows in a currency other than euros
// (system_3 #12258) and counts them per currency: those paid in month when
// one is asked for, else all. The rest are returned to be summed.
func euroRowsOnly(payments []data_models.InvoicingPayment, expenses []data_models.InvoicingExpense, month string) ([]data_models.InvoicingPayment, []data_models.InvoicingExpense, map[string]int) {
	leftOut := map[string]int{}
	inMonth := func(t time.Time) bool { return month == "" || t.Format("2006-01") == month }
	euroPayments := make([]data_models.InvoicingPayment, 0, len(payments))
	for _, p := range payments {
		if p.Currency == "EUR" {
			euroPayments = append(euroPayments, p)
		} else if inMonth(p.PaidOn) {
			leftOut[p.Currency]++
		}
	}
	euroExpenses := make([]data_models.InvoicingExpense, 0, len(expenses))
	for _, e := range expenses {
		if e.Currency == "EUR" {
			euroExpenses = append(euroExpenses, e)
		} else if inMonth(e.PaidOn) {
			leftOut[e.Currency]++
		}
	}
	return euroPayments, euroExpenses, leftOut
}

// euroMovesOnly keeps the moves of euro payments. Each move of a payment in
// another currency is counted in leftOut instead, when it falls in month or
// no month is asked for: it is in the same count as its payment.
func euroMovesOnly(moves []bookRowMove, month string, leftOut map[string]int) []bookRowMove {
	out := make([]bookRowMove, 0, len(moves))
	for _, m := range moves {
		if m.Currency == "EUR" {
			out = append(out, m)
		} else if month == "" || m.Month == month {
			leftOut[m.Currency]++
		}
	}
	return out
}

// movesIn keeps the moves on a day of the given YYYY-MM month.
func movesIn(moves []bookRowMove, month string) []bookRowMove {
	out := make([]bookRowMove, 0, len(moves))
	for _, m := range moves {
		if m.Month == month {
			out = append(out, m)
		}
	}
	return out
}

// hasFigure reports whether byMonth holds a figure in one of months.
func hasFigure(months []string, byMonth map[string]int64) bool {
	for _, m := range months {
		if byMonth[m] != 0 {
			return true
		}
	}
	return false
}

// notCountedLine is the report's last row when rows were left out, e.g.
// "Nicht enthalten: 2 Einträge in anderer Währung (USD)" (design ruling on
// #12258), or with two or more currencies "Nicht enthalten: 3 Einträge in
// anderen Währungen (GBP, USD)" (system_3 #12414, §3.178); "" when none were.
func notCountedLine(leftOut map[string]int) string {
	n := 0
	codes := make([]string, 0, len(leftOut))
	for code, k := range leftOut {
		n += k
		codes = append(codes, code)
	}
	if n == 0 {
		return ""
	}
	sort.Strings(codes)
	entries := "Einträge"
	if n == 1 {
		entries = "Eintrag"
	}
	currencies := "anderer Währung"
	if len(codes) > 1 {
		currencies = "anderen Währungen"
	}
	return fmt.Sprintf("Nicht enthalten: %d %s in %s (%s)", n, entries, currencies, strings.Join(codes, ", "))
}
