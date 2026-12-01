package handlers

import (
	"aspirant-online/server/data_models"

	"github.com/jinzhu/gorm"
)

// paypalUndonePayment is the stored payment a PayPal row belongs to, as the
// import's answer names it: enough for the line "€120.00 from Mara Esempio,
// 2026-10-03" and for the row door that opens its Edit dialog. Removed is
// set when the payment is removed: its line then has no door.
type paypalUndonePayment struct {
	ID            uint   `json:"id"`
	TransactionID string `json:"transaction_id"`
	PaidOn        string `json:"paid_on"`
	SenderName    string `json:"sender_name"`
	GrossCents    int64  `json:"gross_cents"`
	Currency      string `json:"currency"`
	Removed       bool   `json:"removed,omitempty"`
}

// paypalUndoneInvoice is the issued invoice that covers such a payment.
type paypalUndoneInvoice struct {
	ID            uint   `json:"id"`
	InvoiceNumber string `json:"invoice_number"`
}

// paypalUndone is a refund or reversal of a payment in the book, in the shape
// #12259 built it (system_3 #12259, ruling item 1). The served client reads
// it until it reads paypalRowLine (system_3 #13053, #12350-B1). It lists
// only the Refunds paid and Reversals for no more than their payment's
// amount whose payment is live, as it did before.
type paypalUndone struct {
	Kind          string               `json:"kind"`
	TransactionID string               `json:"transaction_id"`
	PaidOn        string               `json:"paid_on"`
	AmountCents   int64                `json:"amount_cents"`
	Full          bool                 `json:"full"`
	Payment       paypalUndonePayment  `json:"payment"`
	Invoice       *paypalUndoneInvoice `json:"invoice,omitempty"`
}

// What the Book does with a row now (system_3 #12350, ruling 5's second
// sentence). The client words each one.
const (
	paypalRowBookRemoved    = "payment_removed"
	paypalRowBookNotCounted = "payment_not_counted"
	paypalRowBookFull       = "full"
	paypalRowBookPart       = "part"
	paypalRowBookNone       = "none"
)

// paypalRowBook is what the Book counts of one row: its state, the amount it
// counts (positive, in the row's direction), and for a return whether the
// refunds and reversals before it came to more than the payment.
type paypalRowBook struct {
	State        string `json:"state"`
	CountedCents int64  `json:"counted_cents"`
	OverBefore   bool   `json:"over_before,omitempty"`
}

// paypalRowLine is one line of ruling 5: a row whose payment is in the book,
// that this import stored, or that an earlier import stored and a payment or
// row stored by this import now answers.
type paypalRowLine struct {
	Kind          string               `json:"kind"`
	TransactionID string               `json:"transaction_id"`
	PaidOn        string               `json:"paid_on"`
	AmountCents   int64                `json:"amount_cents"`
	Currency      string               `json:"currency"`
	Payment       paypalUndonePayment  `json:"payment"`
	Invoice       *paypalUndoneInvoice `json:"invoice,omitempty"`
	Book          paypalRowBook        `json:"book"`
}

// paypalRowsAnswer is what the import says about the file's rows: the lines,
// the rows stored that found no payment (line f), and the rows already in the
// book as an expense (line b).
type paypalRowsAnswer struct {
	Lines     []paypalRowLine `json:"lines"`
	Unmatched int             `json:"unmatched"`
	AsExpense int             `json:"as_expense"`
}

// What ruling 4 decides for a row of the file. The first line that fits
// wins.
const (
	paypalRowLineStored    = "a" // its own id is already stored as a row
	paypalRowLineExpense   = "b" // its own id is an expense, live or removed
	paypalRowLineMatched   = "c" // a payment answers ruling 1's look-up
	paypalRowLineDeleted   = "d" // it names a payment deleted for good
	paypalRowLineOutgoing  = "e" // it names a withdrawal or outgoing payment
	paypalRowLineUnmatched = "f" // anything else
)

// paypalRowsImport is ruling 4 applied to a file's rows: the line each row
// got, and the rows to store.
type paypalRowsImport struct {
	lines   map[string]string // a row's own id -> its line
	reasons map[string]string // a row's own id -> the parser's skip reason
	toStore []data_models.InvoicingPayPalRow
	// dupes are rows that repeat an own id earlier in the same file.
	dupes []paypalRefundRow
}

// decidePayPalRows applies ruling 4 to the file's rows. It runs after the
// file's payments are stored, so a row in the same file as its payment finds
// it, and it decides every row before it stores any, so a return listed
// before its reversal (PayPal lists newest first) finds the reversal.
func decidePayPalRows(tx *gorm.DB, owner uint, parsed *paypalParseResult) (*paypalRowsImport, error) {
	out := &paypalRowsImport{lines: map[string]string{}, reasons: map[string]string{}}
	var rows []paypalRefundRow
	seen := map[string]bool{}
	for _, r := range parsed.RefundRows {
		if seen[r.TransactionID] {
			out.dupes = append(out.dupes, r)
			continue
		}
		seen[r.TransactionID] = true
		rows = append(rows, r)
		out.reasons[r.TransactionID] = r.SkipReason
	}
	if len(rows) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.TransactionID)
	}
	stored, err := data_models.StoredPayPalRowIDs(tx, owner, ids)
	if err != nil {
		return nil, err
	}
	asExpense, err := data_models.PayPalExpenseIDs(tx, owner, ids)
	if err != nil {
		return nil, err
	}
	var pending []data_models.InvoicingPayPalRow
	for _, r := range rows {
		switch {
		case stored[r.TransactionID]:
			out.lines[r.TransactionID] = paypalRowLineStored
		case asExpense[r.TransactionID]:
			out.lines[r.TransactionID] = paypalRowLineExpense
		default:
			pending = append(pending, data_models.InvoicingPayPalRow{
				OwnerUserID: owner, TransactionID: r.TransactionID, ReferenceTxnID: r.ReferenceTxnID,
				Kind: r.Kind, PaidOn: r.PaidOn, Currency: r.Currency, AmountCents: r.AmountCents, FeeCents: r.FeeCents,
			})
		}
	}
	if len(pending) == 0 {
		return out, nil
	}
	// The look-up reads the rows already stored and the file's new ones
	// together, so a return can name a reversal of the same file.
	existing, err := data_models.ListInvoicingPayPalRows(tx, owner)
	if err != nil {
		return nil, err
	}
	all := append(append([]data_models.InvoicingPayPalRow(nil), existing...), pending...)
	payments, err := data_models.PayPalRowPayments(tx, owner, all)
	if err != nil {
		return nil, err
	}
	byOwnID := map[string]data_models.InvoicingPayPalRow{}
	for _, r := range all {
		byOwnID[r.TransactionID] = r
	}
	// via is the payment id a row names through the row it names (ruling
	// 1's third look-up), or "".
	via := func(r data_models.InvoicingPayPalRow) string {
		if other, ok := byOwnID[r.ReferenceTxnID]; ok && other.TransactionID != r.TransactionID {
			return other.ReferenceTxnID
		}
		return ""
	}
	refs := []string{}
	for _, r := range pending {
		refs = append(refs, r.ReferenceTxnID)
		if v := via(r); v != "" {
			refs = append(refs, v)
		}
	}
	deleted, err := data_models.TombstonedPayPalPayments(tx, owner, refs)
	if err != nil {
		return nil, err
	}
	outgoing, err := data_models.StoredPayPalOutgoingIDs(tx, owner, refs)
	if err != nil {
		return nil, err
	}
	for _, r := range pending {
		ref, v := r.ReferenceTxnID, via(r)
		if _, ok := payments[r.TransactionID]; ok {
			out.lines[r.TransactionID] = paypalRowLineMatched
			out.toStore = append(out.toStore, r)
			continue
		}
		switch {
		case deleted[ref] || (v != "" && deleted[v]):
			out.lines[r.TransactionID] = paypalRowLineDeleted
		case parsed.OutgoingIDs[ref] || outgoing[ref]:
			out.lines[r.TransactionID] = paypalRowLineOutgoing
		default:
			out.lines[r.TransactionID] = paypalRowLineUnmatched
			out.toStore = append(out.toStore, r)
		}
	}
	return out, nil
}

// count moves the file's rows into the summary (ruling 4): a stored row
// counts under RefundsOrReversals, an already imported one under Duplicates
// (and DeletedEarlier for line d), and either leaves the skipped reason the
// parser gave it. A row of line e stays skipped. So the counts add up:
// rows_read = imported + refunds_or_reversals + duplicates + skipped.
func (d *paypalRowsImport) count(s *invoicingImportSummary) {
	unskip := func(reason string) {
		if s.SkippedReasons[reason] > 0 {
			s.SkippedReasons[reason]--
			if s.SkippedReasons[reason] == 0 {
				delete(s.SkippedReasons, reason)
			}
			s.Skipped--
		}
	}
	for _, r := range d.dupes {
		s.Duplicates++
		unskip(r.SkipReason)
	}
	for id, line := range d.lines {
		switch line {
		case paypalRowLineMatched, paypalRowLineUnmatched:
			s.RefundsOrReversals++
		case paypalRowLineStored, paypalRowLineExpense:
			s.Duplicates++
		case paypalRowLineDeleted:
			s.Duplicates++
			s.DeletedEarlier++
		default:
			continue
		}
		unskip(d.reasons[id])
	}
}

// answerPayPalRows makes ruling 5's lines once the file's payments and rows
// are stored. A line is owed for each row this import stored whose payment
// is in the book, and for each row an earlier import stored that a payment
// or row stored by this import now answers. freshPayments are the ids of the
// payments this import stored. The second list is #12259's `undone`, for the
// served client.
func answerPayPalRows(tx *gorm.DB, owner uint, d *paypalRowsImport, freshPayments map[uint]bool) (paypalRowsAnswer, []paypalUndone, error) {
	answer := paypalRowsAnswer{Lines: []paypalRowLine{}}
	undone := []paypalUndone{}
	for _, line := range d.lines {
		switch line {
		case paypalRowLineUnmatched:
			answer.Unmatched++
		case paypalRowLineExpense:
			answer.AsExpense++
		}
	}
	rows, err := data_models.ListInvoicingPayPalRows(tx, owner)
	if err != nil || len(rows) == 0 {
		return answer, undone, err
	}
	payments, err := data_models.PayPalRowPayments(tx, owner, rows)
	if err != nil {
		return answer, undone, err
	}
	storedNow := map[string]bool{}
	for _, r := range d.toStore {
		storedNow[r.TransactionID] = true
	}
	byPayment := map[uint][]data_models.InvoicingPayPalRow{}
	var lineRows []data_models.InvoicingPayPalRow
	for _, r := range rows {
		p, ok := payments[r.TransactionID]
		if !ok {
			continue
		}
		byPayment[p.ID] = append(byPayment[p.ID], r)
		if storedNow[r.TransactionID] || freshPayments[p.ID] || storedNow[r.ReferenceTxnID] {
			lineRows = append(lineRows, r)
		}
	}
	if len(lineRows) == 0 {
		return answer, undone, nil
	}
	selection, _, err := readBookSelection(tx, owner)
	if err != nil {
		return answer, undone, err
	}
	invoices, err := data_models.LiveInvoicesForPayments(tx, owner)
	if err != nil {
		return answer, undone, err
	}
	counted := map[uint]map[string]paypalRowCount{}
	sortPayPalRows(lineRows)
	for _, r := range lineRows {
		p := payments[r.TransactionID]
		if counted[p.ID] == nil {
			counted[p.ID] = map[string]paypalRowCount{}
			for _, c := range countPayPalRows(p.GrossCents, byPayment[p.ID]).Rows {
				counted[p.ID][c.Row.TransactionID] = c
			}
		}
		line := paypalRowLine{
			Kind:          r.Kind,
			TransactionID: r.TransactionID,
			PaidOn:        r.PaidOn.Format(invoicingDateLayout),
			AmountCents:   r.AmountCents,
			Currency:      r.Currency,
			Payment: paypalUndonePayment{
				ID:            p.ID,
				TransactionID: p.TransactionID,
				PaidOn:        p.PaidOn.Format(invoicingDateLayout),
				SenderName:    p.SenderName,
				GrossCents:    p.GrossCents,
				Currency:      p.Currency,
				Removed:       p.RemovedAt != nil,
			},
			Book: paypalRowBookOf(r, p, counted[p.ID][r.TransactionID], paymentCountsInBook(selection.BookCounting, p)),
		}
		if ref, ok := invoices[p.ID]; ok && ref.Status == data_models.InvoiceStatusIssued && ref.InvoiceNumber != nil {
			line.Invoice = &paypalUndoneInvoice{ID: ref.ID, InvoiceNumber: *ref.InvoiceNumber}
		}
		answer.Lines = append(answer.Lines, line)
		if p.RemovedAt == nil && r.Kind != data_models.PayPalRowReversalReturned && r.AmountCents <= p.GrossCents {
			kind := "refund"
			if r.Kind == data_models.PayPalRowReversal {
				kind = "reversal"
			}
			undone = append(undone, paypalUndone{Kind: kind, TransactionID: line.TransactionID, PaidOn: line.PaidOn,
				AmountCents: r.AmountCents, Full: r.AmountCents == p.GrossCents, Payment: line.Payment, Invoice: line.Invoice})
		}
	}
	return answer, undone, nil
}

// paymentCountsInBook reports whether the Book counts the payment now: it is
// live, its category is counted, and it is in euros (system_3 #12258). Its
// rows count only while it does (ruling 3).
func paymentCountsInBook(b data_models.BookCounting, p data_models.InvoicingPayment) bool {
	return p.RemovedAt == nil && p.Kind == data_models.PaymentKindIncoming && p.Currency == "EUR" && bookCountsIncome(b, p.Category)
}

// paypalRowBookOf is ruling 5's second-sentence state for one row.
func paypalRowBookOf(r data_models.InvoicingPayPalRow, p data_models.InvoicingPayment, c paypalRowCount, counts bool) paypalRowBook {
	switch {
	case p.RemovedAt != nil:
		return paypalRowBook{State: paypalRowBookRemoved}
	case !counts:
		return paypalRowBook{State: paypalRowBookNotCounted}
	}
	n := absCents(c.ChangeCents)
	b := paypalRowBook{CountedCents: n}
	if r.Kind == data_models.PayPalRowReversalReturned {
		b.OverBefore = c.OverBefore
	}
	switch {
	case n == r.AmountCents:
		b.State = paypalRowBookFull
	case n == 0:
		b.State = paypalRowBookNone
	default:
		b.State = paypalRowBookPart
	}
	return b
}
