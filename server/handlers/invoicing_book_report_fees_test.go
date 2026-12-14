package handlers

import (
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"aspirant-online/server/data_models"

	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
)

// system_3 #12411-A1 (#14377): the bookkeeping CSV counts the fees taken from
// the counted PayPal and N26 payments, as "PayPal-Gebühren" and
// "N26-Gebühren" (rulings 1, 2 and 8). The names and ids are invented.

const (
	paypalFeesLabel = "PayPal-Gebühren"
	n26FeesLabel    = "N26-Gebühren"
)

var feeFileLabels = map[string]string{"paypal": paypalFeesLabel, "n26": n26FeesLabel}

// bookFeeCase is one money case of the epic's table, as
// testdata/book_fee_cases.json holds it. The client's Book spec runs a copy
// of the same file.
type bookFeeCase struct {
	Case      string                   `json:"case"`
	Name      string                   `json:"name"`
	Selection data_models.BookCounting `json:"selection"`
	Payments  []struct {
		Source     string  `json:"source"`
		Entry      string  `json:"entry"`
		Kind       string  `json:"kind"`
		Category   string  `json:"category"`
		Currency   string  `json:"currency"`
		PaidOn     string  `json:"paid_on"`
		GrossCents int64   `json:"gross_cents"`
		FeeCents   int64   `json:"fee_cents"`
		NetCents   int64   `json:"net_cents"`
		RemovedAt  *string `json:"removed_at"`
	} `json:"payments"`
	Expenses []struct {
		Category    string `json:"category"`
		Currency    string `json:"currency"`
		PaidOn      string `json:"paid_on"`
		AmountCents int64  `json:"amount_cents"`
	} `json:"expenses"`
	Rows []struct {
		TransactionID string `json:"transaction_id"`
		Kind          string `json:"kind"`
		PaidOn        string `json:"paid_on"`
		AmountCents   int64  `json:"amount_cents"`
	} `json:"rows"`
	Months map[string]struct {
		InCents  int64 `json:"in_cents"`
		OutCents int64 `json:"out_cents"`
		FeeRows  []struct {
			Source string `json:"source"`
			Cents  int64  `json:"cents"`
		} `json:"fee_rows"`
	} `json:"months"`
}

func loadBookFeeCases(t *testing.T) map[string]bookFeeCase {
	t.Helper()
	raw, err := os.ReadFile("testdata/book_fee_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []bookFeeCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	out := map[string]bookFeeCase{}
	for _, c := range file.Cases {
		out[c.Case] = c
	}
	if len(out) != 20 {
		t.Fatalf("the table holds %d cases, want A to T (20)", len(out))
	}
	return out
}

// setupBookFeesRouter is the Book CSV's router with the stored PayPal rows
// and the selection beside it.
func setupBookFeesRouter(t *testing.T) (*gorm.DB, *gin.Engine) {
	t.Helper()
	db, r := setupBookRowsRouter(t, bookReportUser)
	db.AutoMigrate(&data_models.InvoicingBookSelection{}, &data_models.InvoicingBookPreset{})
	addBookSelectionRoutes(r)
	return db, r
}

// seedFeeCase stores a case's book under its selection. The payments are
// FP1, FP2, …, and a case's rows follow FP1, the only payment of the cases
// that have rows. prefix keeps two cases apart in one book.
func seedFeeCase(t *testing.T, db *gorm.DB, c bookFeeCase, prefix string) {
	t.Helper()
	// Stored as it is, not through PUT: case G counts gifts beside every
	// expense category, which only the store can hold (PUT allows "every
	// expense" under Work only alone).
	income, _ := json.Marshal(c.Selection.Income)
	expense, _ := json.Marshal(append([]string{}, c.Selection.Expense...))
	sel := data_models.InvoicingBookSelection{OwnerUserID: bookReportUser, BookCountingColumns: data_models.BookCountingColumns{
		IncomeCategories: string(income), ExpenseAll: c.Selection.ExpenseAll, ExpenseCategories: string(expense)}}
	if err := db.Where("owner_user_id = ?", bookReportUser).Delete(&data_models.InvoicingBookSelection{}).Create(&sel).Error; err != nil {
		t.Fatalf("seed selection: %v", err)
	}
	for i, cp := range c.Payments {
		p := data_models.InvoicingPayment{
			OwnerUserID: bookReportUser, Source: cp.Source, Entry: cp.Entry, Kind: cp.Kind, Category: cp.Category,
			TransactionID: prefix + "FP" + string(rune('1'+i)), PaidOn: mustParseDay(t, cp.PaidOn), Currency: cp.Currency,
			GrossCents: cp.GrossCents, FeeCents: cp.FeeCents, NetCents: cp.NetCents, SenderName: "Mara Esempio",
		}
		if cp.RemovedAt != nil {
			at, err := time.Parse(time.RFC3339, *cp.RemovedAt)
			if err != nil {
				t.Fatal(err)
			}
			p.RemovedAt = &at
		}
		if err := db.Create(&p).Error; err != nil {
			t.Fatalf("seed payment: %v", err)
		}
	}
	for i, e := range c.Expenses {
		seedExpense(t, db, bookReportUser, prefix+"FE"+string(rune('1'+i)), e.PaidOn, e.Category, e.AmountCents)
	}
	for _, cr := range c.Rows {
		seedRows(t, db, row(bookReportUser, prefix+cr.TransactionID, prefix+"FP1", cr.Kind, cr.PaidOn, "EUR", cr.AmountCents))
	}
}

// Every case of the table (A to T): the file's months are the table's, each
// month's Einnahmen, Ausgaben gesamt and Ergebnis are the table's In, Out and
// Result, and each provider's fee row holds the table's fee rows, standing
// last before "Ausgaben gesamt", PayPal before N26, and absent when the case
// has none.
func TestExportBookReport_TheFeeCases(t *testing.T) {
	for _, c := range loadBookFeeCases(t) {
		c := c
		t.Run(c.Case, func(t *testing.T) {
			db, r := setupBookFeesRouter(t)
			seedFeeCase(t, db, c, "")

			months := make([]string, 0, len(c.Months))
			for m := range c.Months {
				months = append(months, m)
			}
			sort.Strings(months)
			cells := func(f func(m string) int64) ([]string, bool) {
				out := []string{}
				var total int64
				for _, m := range months {
					total += f(m)
					out = append(out, csvMoney(f(m)))
				}
				return append(out, csvMoney(total)), total != 0
			}
			header := []string{}
			for _, m := range months {
				header = append(header, csvMonthHead(m))
			}
			want := map[string][]string{"Kategorie": append(header, "Gesamt")}
			want["Einnahmen"], _ = cells(func(m string) int64 { return c.Months[m].InCents })
			want["Ausgaben gesamt"], _ = cells(func(m string) int64 { return c.Months[m].OutCents })
			want["Ergebnis"], _ = cells(func(m string) int64 { return c.Months[m].InCents - c.Months[m].OutCents })
			absent := []string{}
			for _, source := range []string{"paypal", "n26"} {
				fees, any := cells(func(m string) int64 {
					var n int64
					for _, f := range c.Months[m].FeeRows {
						if f.Source == source {
							n += f.Cents
						}
					}
					return n
				})
				if any {
					want[feeFileLabels[source]] = fees
				} else {
					absent = append(absent, feeFileLabels[source])
				}
			}
			rows := csvFile(t, r, "")
			expectRows(t, rows, want, absent...)
			expectFeeRowsLast(t, rows)
		})
	}
}

// expectFeeRowsLast checks that the fee rows a file has stand directly before
// "Ausgaben gesamt", PayPal's before N26's, and after the refund row.
func expectFeeRowsLast(t *testing.T, rows [][]string) {
	t.Helper()
	total := labelIndex(rows, "Ausgaben gesamt")
	at := total
	for _, label := range []string{n26FeesLabel, paypalFeesLabel} {
		if i := labelIndex(rows, label); i >= 0 {
			if i != at-1 {
				t.Errorf("%q is at %d, want %d (fee rows last, PayPal before N26, then Ausgaben gesamt at %d)", label, i, at-1, total)
			}
			at = i
		}
	}
	if i := labelIndex(rows, rowsLabel); i >= 0 && i != at-1 {
		t.Errorf("%q is at %d, want it directly before the fee rows at %d", rowsLabel, i, at)
	}
}

// Case D, spelled out (Acceptance): "PayPal-Gebühren" 4,69 in October,
// "Ausgaben gesamt" 34,69 and "Ergebnis" 135,31.
func TestExportBookReport_FeesOfCaseD(t *testing.T) {
	db, r := setupBookFeesRouter(t)
	seedFeeCase(t, db, loadBookFeeCases(t)["D"], "")
	expectRows(t, csvFile(t, r, ""), map[string][]string{
		"Kategorie":       {"Oktober 2026 (Monat)", "Gesamt"},
		"Einnahmen":       {"170,00", "170,00"},
		paypalFeesLabel:   {"4,69", "4,69"},
		"Ausgaben gesamt": {"34,69", "34,69"},
		"Ergebnis":        {"135,31", "135,31"},
	}, n26FeesLabel)
}

// Case E with a stored refund of the PayPal payment: the rows run
// "Erstattungen und Rückbuchungen", "PayPal-Gebühren", "N26-Gebühren",
// "Ausgaben gesamt" (ruling 8).
func TestExportBookReport_FeeRowsFollowTheRefundRow(t *testing.T) {
	db, r := setupBookFeesRouter(t)
	seedFeeCase(t, db, loadBookFeeCases(t)["E"], "")
	seedRows(t, db, row(bookReportUser, "FR1", "FP1", data_models.PayPalRowRefundPaid, "2026-10-12", "EUR", 3000))
	rows := csvFile(t, r, "")
	expectRows(t, rows, map[string][]string{
		rowsLabel:         {"30,00", "30,00"},
		paypalFeesLabel:   {"3,49", "3,49"},
		n26FeesLabel:      {"1,50", "1,50"},
		"Ausgaben gesamt": {"34,99", "34,99"},
		"Ergebnis":        {"285,01", "285,01"},
	})
	want := []string{rowsLabel, paypalFeesLabel, n26FeesLabel, "Ausgaben gesamt"}
	for i := 1; i < len(want); i++ {
		if labelIndex(rows, want[i]) != labelIndex(rows, want[i-1])+1 {
			t.Fatalf("rows out of order, want %q in a run: %q", want, rows)
		}
	}
}

// Case K's October file holds October's fee, 3,49, and not November's 2,41.
func TestExportBookReport_AMonthsFileHoldsItsOwnFees(t *testing.T) {
	db, r := setupBookFeesRouter(t)
	seedFeeCase(t, db, loadBookFeeCases(t)["K"], "")
	expectRows(t, csvFile(t, r, "?month=2026-10"), map[string][]string{
		"Kategorie":       {"Oktober 2026 (Monat)", "Gesamt"},
		paypalFeesLabel:   {"3,49", "3,49"},
		"Ausgaben gesamt": {"3,49", "3,49"},
	})
}

// Cases J (dollars), P (a withdrawal) and R (a stripe payment and a hand
// entry that store a fee), each beside case A's payment in the same month:
// "PayPal-Gebühren" holds case A's 3,49 and nothing of theirs.
func TestExportBookReport_AFeeThatDoesNotCountBesideOneThatDoes(t *testing.T) {
	cases := loadBookFeeCases(t)
	for _, name := range []string{"J", "P", "R"} {
		t.Run(name, func(t *testing.T) {
			db, r := setupBookFeesRouter(t)
			seedFeeCase(t, db, cases[name], "x")
			seedFeeCase(t, db, cases["A"], "a")
			expectRows(t, csvFile(t, r, ""), map[string][]string{
				paypalFeesLabel: {"3,49", "3,49"},
			}, n26FeesLabel)
		})
	}
}

// Case T: under a selection that counts paid work and no expenses, the fee
// counts and the €30.00 expense does not.
func TestExportBookReport_AFeeCountsWhenNoExpenseDoes(t *testing.T) {
	db, r := setupBookFeesRouter(t)
	seedFeeCase(t, db, loadBookFeeCases(t)["T"], "")
	rows := csvFile(t, r, "")
	expectRows(t, rows, map[string][]string{
		paypalFeesLabel:   {"3,49", "3,49"},
		"Ausgaben gesamt": {"3,49", "3,49"},
		"Ergebnis":        {"116,51", "116,51"},
	})
	for _, row := range rows {
		for _, cell := range row[1:] {
			if cell == "30,00" {
				t.Errorf("the expense is counted: %q", row)
			}
		}
	}
}

// A removed category of zirs named "paypal-gebühren " gives the fee row its
// suffix (ruling 8): the file never holds two rows of one name.
func TestExportBookReport_AFeeRowNamedLikeZirCategory(t *testing.T) {
	db, r := setupBookFeesRouter(t)
	removed := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	if err := db.Create(&data_models.InvoicingExpenseCategory{OwnerUserID: bookReportUser, Name: "paypal-gebühren ", CountsAs: "other", RemovedAt: &removed}).Error; err != nil {
		t.Fatal(err)
	}
	seedFeeCase(t, db, loadBookFeeCases(t)["A"], "")
	expectRows(t, csvFile(t, r, ""), map[string][]string{
		paypalFeesLabel + " (aus Zahlungen)": {"3,49", "3,49"},
		"Ausgaben gesamt":                    {"3,49", "3,49"},
	}, paypalFeesLabel)
}

// A guard that passed before the build: a book whose payments carry no fee
// gets the file it got before, byte for byte.
func TestExportBookReport_ABookWithNoFeeKeepsItsFile(t *testing.T) {
	db, r := setupBookFeesRouter(t)
	c := loadBookFeeCases(t)["D"]
	for i := range c.Payments {
		c.Payments[i].FeeCents = 0
	}
	seedFeeCase(t, db, c, "")
	w := invoicingDo(r, "GET", "/invoicing/export/book-report.csv", "")
	want := strings.Join([]string{
		"\ufeffKategorie;Oktober 2026 (Monat);Gesamt",
		"Einnahmen;170,00;170,00",
		"Material und Zubehör;30,00;30,00",
		"Studiomiete und Energie;0,00;0,00",
		"Versicherungen und Beiträge;0,00;0,00",
		"Werbung;0,00;0,00",
		"Reisekosten;0,00;0,00",
		"Bürobedarf und Porto;0,00;0,00",
		"Telefon und Internet;0,00;0,00",
		"Beratung;0,00;0,00",
		"Fortbildung;0,00;0,00",
		"Sonstige Ausgaben;0,00;0,00",
		"Ausgaben gesamt;30,00;30,00",
		"Ergebnis;140,00;140,00",
	}, "\n") + "\n"
	if got := w.Body.String(); got != want {
		t.Errorf("file changed:\n got %q\nwant %q", got, want)
	}
}
