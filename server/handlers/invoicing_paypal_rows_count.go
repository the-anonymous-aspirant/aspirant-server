package handlers

import (
	"sort"

	"aspirant-online/server/data_models"
)

// The counting rule for refund and reversal rows (system_3 #12350, ruling 3).
// It is the only place on the server that decides what a row counts for; the
// client mirrors it in refundRows.js, and both run the spec's case table.
//
//   - A row counts only while its payment counts. That is the caller's test:
//     this function says what each row counts for when it does.
//   - Rows are read in the order of their days. On one day: Reversals, then
//     Reversals returned, then Refunds paid, and within a kind PayPal's id,
//     ascending.
//   - Refunded so far adds each Refund paid. Reversed so far adds each
//     Reversal and subtracts each Reversal returned, and is set to 0 whenever
//     a return would take it below 0, at each row (case R).
//   - Taken back so far is the lower of refunded plus reversed, and the
//     payment's amount.
//   - Each row counts for the change it makes to taken back so far: a rise is
//     money out on the row's day, a fall money in.
//   - Kept is the payment's amount minus what is taken back now.

// paypalRowCount is one row as the rule counts it.
type paypalRowCount struct {
	Row data_models.InvoicingPayPalRow
	// ChangeCents is what the row counts for: positive is money out on its
	// day, negative is money in, 0 counts for nothing.
	ChangeCents int64
	// OverBefore is whether refunded plus reversed was more than the
	// payment's amount before this row (ruling 5's second sentence for a
	// return).
	OverBefore bool
}

// paypalRowsCounted is a payment's rows as the rule counts them.
type paypalRowsCounted struct {
	Rows []paypalRowCount
	// TakenBackCents is taken back so far after the last row; KeptCents is
	// the payment's amount minus it.
	TakenBackCents int64
	KeptCents      int64
	// RefundedPlusReversedCents is refunded plus reversed now, not held at
	// the payment's amount (ruling 7's second line shows while it is more).
	RefundedPlusReversedCents int64
}

var paypalRowKindOrder = map[string]int{
	data_models.PayPalRowReversal:         0,
	data_models.PayPalRowReversalReturned: 1,
	data_models.PayPalRowRefundPaid:       2,
}

// sortPayPalRows puts rows in the order of counting.
func sortPayPalRows(rows []data_models.InvoicingPayPalRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if !a.PaidOn.Equal(b.PaidOn) {
			return a.PaidOn.Before(b.PaidOn)
		}
		if paypalRowKindOrder[a.Kind] != paypalRowKindOrder[b.Kind] {
			return paypalRowKindOrder[a.Kind] < paypalRowKindOrder[b.Kind]
		}
		return a.TransactionID < b.TransactionID
	})
}

// countPayPalRows applies ruling 3 to one payment of amountCents and its rows.
// The rows come back in the order of counting.
func countPayPalRows(amountCents int64, rows []data_models.InvoicingPayPalRow) paypalRowsCounted {
	ordered := append([]data_models.InvoicingPayPalRow(nil), rows...)
	sortPayPalRows(ordered)
	var refunded, reversed, taken int64
	out := paypalRowsCounted{Rows: make([]paypalRowCount, 0, len(ordered))}
	for _, r := range ordered {
		over := refunded+reversed > amountCents
		switch r.Kind {
		case data_models.PayPalRowRefundPaid:
			refunded += r.AmountCents
		case data_models.PayPalRowReversal:
			reversed += r.AmountCents
		case data_models.PayPalRowReversalReturned:
			reversed -= r.AmountCents
			if reversed < 0 {
				reversed = 0
			}
		}
		now := refunded + reversed
		if now > amountCents {
			now = amountCents
		}
		out.Rows = append(out.Rows, paypalRowCount{Row: r, ChangeCents: now - taken, OverBefore: over})
		taken = now
	}
	out.TakenBackCents = taken
	out.KeptCents = amountCents - taken
	out.RefundedPlusReversedCents = refunded + reversed
	return out
}
