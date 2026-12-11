package handlers

import (
	"strings"
	"unicode"

	"aspirant-online/server/data_models"

	"github.com/jinzhu/gorm"
	"golang.org/x/text/unicode/norm"
)

// Payer names and the client book (system_3 #10539, design §3.142 Decision
// 4). One normaliser decides when a typed or imported payer name is "the
// same" as a client already in the book, so the hand-entry create and the
// payers dialog (#10539-A2) never disagree about it.

// The words form of a name (system_3 #12360, ruling 1, amending §3.142
// Decision 4): the one form both sides compare, so "the same" here is "the
// same" in the client's payerMatch.js. In this order: NFD; the combining
// marks U+0300 to U+036F taken out, and no other mark (category Mn also holds
// marks that are letters in other scripts, which made "タカダ" and "タカタ"
// the same); lower case; the apostrophes taken out; a full stop, a comma and
// each hyphen read as a space; runs of white space as one space; the ends
// trimmed. "Anna-Lena Schmidt" gives "anna lena schmidt", "O'Neil" gives
// "oneil", "A.B. Co" gives "a b co".

// payerNameApostrophes: ' ’ ‘ ´ ` ʼ ′ (U+0027, U+2019, U+2018, U+00B4,
// U+0060, U+02BC, U+2032).
const payerNameApostrophes = "\u0027\u2019\u2018\u00b4\u0060\u02bc\u2032"

// payerNameSpacers: the full stop, the comma, and the hyphens - ‐ ‑ – —
// (U+002D, U+2010, U+2011, U+2013, U+2014).
const payerNameSpacers = ".," + payerNameHyphens

// payerNameHyphens: the five hyphens of payerNameSpacers.
const payerNameHyphens = "\u002d\u2010\u2011\u2013\u2014"

// normalisePayerName is a name's words form. It is never shown or stored;
// the name as typed is what is saved.
func normalisePayerName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(stripCombiningMarks(norm.NFD.String(s))) {
		switch {
		case strings.ContainsRune(payerNameApostrophes, r):
		case strings.ContainsRune(payerNameSpacers, r):
			b.WriteRune(' ')
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// stripCombiningMarks takes out U+0300 to U+036F, the marks NFD splits an
// accented Latin, Greek or Cyrillic letter into.
func stripCombiningMarks(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 0x0300 && r <= 0x036f {
			return -1
		}
		return r
	}, s)
}

// readAlikeForm is a name as it reads (system_3 #12393, "Read alike",
// amending #12360 ruling 5, step 1), in this order:
//   - each hidden character (categories Cc and Cf, such as a zero-width
//     space) is taken out, except that a tab, a line feed, a vertical tab, a
//     form feed and a carriage return count as a space. U+0085 (Cc) and
//     U+FEFF (Cf) are taken out too: Go's white space holds the first and
//     JavaScript's \s the second, so both sides drop both (T2);
//   - NFC, the ends trimmed, and runs of white space as one space;
//   - each of payerNameApostrophes reads as ', and each hyphen of
//     payerNameSpacers as -.
//
// Capitals count: "O'Neil" and "O’Neil" read alike, "Mara Esempio" and
// "mara esempio" do not. aspirant-client compares names by the same list.
func readAlikeForm(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t' || r == '\n' || r == '\v' || r == '\f' || r == '\r':
			b.WriteRune(' ')
		case unicode.In(r, unicode.Cc, unicode.Cf):
		default:
			b.WriteRune(r)
		}
	}
	spaced := strings.Join(strings.Fields(norm.NFC.String(b.String())), " ")
	return strings.Map(func(r rune) rune {
		switch {
		case strings.ContainsRune(payerNameApostrophes, r):
			return '\''
		case strings.ContainsRune(payerNameHyphens, r):
			return '-'
		}
		return r
	}, spaced)
}

// readAlike reports whether two names read alike: their readAlikeForms are
// equal and not empty.
func readAlike(a, b string) bool {
	ra := readAlikeForm(a)
	return ra != "" && ra == readAlikeForm(b)
}

// sameClientName reports whether two names are the same payer under
// Decision 4: their words forms are equal and not empty.
func sameClientName(a, b string) bool {
	na := normalisePayerName(a)
	return na != "" && na == normalisePayerName(b)
}

// findSameClient returns the owner's client whose name is the same as name
// under Decision 4, or nil. A client book is small, so the comparison runs
// in Go over the owner's clients rather than in SQL.
func findSameClient(db *gorm.DB, owner uint, name string) (*data_models.InvoicingClient, error) {
	clients, err := data_models.ListInvoicingClients(db, owner)
	if err != nil {
		return nil, err
	}
	for i := range clients {
		if sameClientName(clients[i].Name, name) {
			return &clients[i], nil
		}
	}
	return nil, nil
}

// validClientName refuses a client name with nothing left once normalised —
// one made only of the folded punctuation, such as "..." or " - ". Such a
// name could never be "the same" as anything, so it would be added again and
// again (security review of PR 185, c65409 on #10547).
func validClientName(name string) bool {
	return normalisePayerName(name) != ""
}
