package handlers

import (
	"aspirant-online/server/data_models"

	"github.com/jinzhu/gorm"
)

// bookCountsPayPalRows switches on the counting of refund and reversal rows
// in the bookkeeping CSV. It is off: the Book's screen does not count them
// yet, and for any one month the file and the screen must never show two
// different totals (system_3 #12350, ruling 9). With it off, the file is byte
// for byte what it was before rows existed. It is a constant, not a setting:
// the change that makes the Book count rows (#13055) deletes it, in a reviewed
// PR released together with that change (design c90339 on #12350).
const bookCountsPayPalRows = false

// bookRowMove is what one refund or reversal row adds to the bookkeeping
// CSV (system_3 #12350, rulings 3 and 9): money out on its day for a rise in
// what is taken back, money in for a fall. A row that changes nothing is no
// move, so it adds no figure and no month.
type bookRowMove struct {
	Month    string // "2006-01", the row's own day
	Currency string // its payment's, which is its own (ruling 1's look-up)
	OutCents int64
	InCents  int64
}

// bookRowMoves counts the rows of the given payments, the ones the CSV
// counts: a row counts only while its payment counts (ruling 3). A row whose
// payment is not among them adds nothing, and so does a row with no payment.
func bookRowMoves(db *gorm.DB, owner uint, payments []data_models.InvoicingPayment) ([]bookRowMove, error) {
	if len(payments) == 0 {
		return nil, nil
	}
	rows, err := data_models.ListInvoicingPayPalRows(db, owner)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	found, err := data_models.PayPalRowPayments(db, owner, rows)
	if err != nil {
		return nil, err
	}
	counted := make(map[uint]data_models.InvoicingPayment, len(payments))
	for _, p := range payments {
		counted[p.ID] = p
	}
	byPayment := map[uint][]data_models.InvoicingPayPalRow{}
	order := []uint{}
	for _, r := range rows {
		p, ok := found[r.TransactionID]
		if !ok {
			continue
		}
		if _, ok := counted[p.ID]; !ok {
			continue
		}
		if byPayment[p.ID] == nil {
			order = append(order, p.ID)
		}
		byPayment[p.ID] = append(byPayment[p.ID], r)
	}
	var moves []bookRowMove
	for _, id := range order {
		p := counted[id]
		for _, c := range countPayPalRows(p.GrossCents, byPayment[id]).Rows {
			m := bookRowMove{Month: c.Row.PaidOn.Format("2006-01"), Currency: p.Currency}
			switch {
			case c.ChangeCents > 0:
				m.OutCents = c.ChangeCents
			case c.ChangeCents < 0:
				m.InCents = -c.ChangeCents
			default:
				continue
			}
			moves = append(moves, m)
		}
	}
	return moves, nil
}
