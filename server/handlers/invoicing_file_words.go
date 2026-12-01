package handlers

import (
	"strings"
	"time"

	"aspirant-online/server/data_models"
)

// German for every exported file (system_3 #12414; design conventions
// §3.178, operator c76636 on #11498: "German for every exported file; the
// screens stay English"). A stored value keeps its stored spelling: the word
// is applied only when a file is written, so no row changes.

// starterCategoryFileWords is the German word a file prints for each of the
// ten starter expense categories (§3.178 Decision 2). A category the owner
// added prints as ze typed it. Private never reaches a file (§3.143
// Decision 8), so it has no word.
var starterCategoryFileWords = map[string]string{
	"materials and supplies":         "Material und Zubehör",
	"studio rent and energy":         "Studiomiete und Energie",
	"insurance and fees":             "Versicherungen und Beiträge",
	"advertising":                    "Werbung",
	"travel":                         "Reisekosten",
	"office and postage":             "Bürobedarf und Porto",
	"phone and internet":             "Telefon und Internet",
	"advice":                         "Beratung",
	"training":                       "Fortbildung",
	data_models.ExpenseCategoryOther: "Sonstige Ausgaben",
}

// invoiceStatusFileWords is the German word the invoice list CSV prints for
// a numbered invoice's status. A draft has no number, so it never reaches
// the file.
var invoiceStatusFileWords = map[string]string{
	data_models.InvoiceStatusIssued:    "ausgestellt",
	data_models.InvoiceStatusCancelled: "storniert",
}

// invoiceStatusFileWord prints a status in German. A status with no word is
// written as stored rather than failing the export; a test walks the status
// constants so that a new one cannot ship without a word.
func invoiceStatusFileWord(status string) string {
	if w, ok := invoiceStatusFileWords[status]; ok {
		return w
	}
	return status
}

// expenseCategoryFileWord prints a category the way a file names it: a
// starter's German word, or the owner's own name as typed.
func expenseCategoryFileWord(name string) string {
	if w, ok := starterCategoryFileWords[name]; ok {
		return w
	}
	return name
}

// fileWordKey is how two names are compared for a collision (§3.178
// Decision 3): capitals and spaces at the ends do not count.
func fileWordKey(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// appWordsInFile answers "<word> (vorgegeben)" for one of the app's own row
// names when one of the owner's categories has that name, and the word
// unchanged otherwise (§3.178 Decision 3). The owner's row keeps zir name.
type appWordsInFile map[string]bool

// newAppWordsInFile collects the names of the owner's own categories, the
// removed ones and the ones the selection does not count included: a name
// ze has used is one ze may recognise in the file.
func newAppWordsInFile(categories []data_models.InvoicingExpenseCategory) appWordsInFile {
	own := appWordsInFile{}
	for _, c := range categories {
		if data_models.IsBuiltinExpenseCategory(c.Name) {
			continue
		}
		own[fileWordKey(c.Name)] = true
	}
	return own
}

func (own appWordsInFile) label(word string) string {
	if own[fileWordKey(word)] {
		return word + " (vorgegeben)"
	}
	return word
}

// germanMonthNames are the month names a file prints, January first.
var germanMonthNames = [12]string{
	"Januar", "Februar", "März", "April", "Mai", "Juni",
	"Juli", "August", "September", "Oktober", "November", "Dezember",
}

// germanMonth prints a "2006-01" month key as "Juli 2026". A key that does
// not parse is printed as given.
func germanMonth(key string) string {
	t, err := time.Parse("2006-01", key)
	if err != nil {
		return key
	}
	return germanMonthNames[t.Month()-1] + " " + t.Format("2006")
}

// csvMonthHead prints a month column's head in the bookkeeping CSV as
// "Juli 2026 (Monat)". A bare "Juli 2026" turns into a date in German Calc
// when "Detect special numbers" is on; this form stays text under both
// settings (measured on system_3 #12414, design ack c82203). A key that does
// not parse is printed as given.
func csvMonthHead(key string) string {
	if _, err := time.Parse("2006-01", key); err != nil {
		return key
	}
	return germanMonth(key) + " (Monat)"
}
