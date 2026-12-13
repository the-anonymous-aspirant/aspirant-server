package handlers

import (
	"net/http"

	"aspirant-online/server/data_models"

	"github.com/jinzhu/gorm"
)

// Invoices compare against what was kept (system_3 #12350, ruling 10; A3,
// #13052). Kept is a payment's amount minus what its refund and reversal rows
// take back now, by the counting rule in invoicing_paypal_rows_count.go. It
// does not depend on whether the payment counts in the Book.

const (
	codePaymentNothingKept = "payment_nothing_kept"
	msgPaymentNothingKept  = "This payment was refunded or reversed in full, so there is nothing to invoice."

	codePaymentReferenceFollowed = "payment_reference_followed"
	msgPaymentReferenceFollowed  = "A refund or reversal follows this payment by its PayPal reference, so the method and reference stay."

	generateLeftOutNothingKept = "nothing_kept"
)

// keptCents returns Kept for each of the given payments, by id. A payment that
// no stored row follows keeps its whole amount, so with no row stored every
// figure is the payment's amount, as before this build. The amount counted
// from is the one passed in: for a numbered invoice that is its own copy of the
// payment (system_3 #12266), and the rows are those that follow the payment of
// that id now.
func keptCents(db *gorm.DB, owner uint, payments []data_models.InvoicingPayment) (map[uint]int64, error) {
	if len(payments) == 0 {
		return map[uint]int64{}, nil
	}
	byPayment, err := paypalRowsByPayment(db, owner)
	if err != nil {
		return nil, err
	}
	return keptFrom(byPayment, payments), nil
}

// paypalRowsByPayment reads the owner's stored rows once and groups them by
// the payment each follows (A1's look-up). A row that follows no payment is
// left out. For a reader that needs Kept for many lists, such as the check
// screen.
func paypalRowsByPayment(db *gorm.DB, owner uint) (map[uint][]data_models.InvoicingPayPalRow, error) {
	byPayment := map[uint][]data_models.InvoicingPayPalRow{}
	rows, err := data_models.ListInvoicingPayPalRows(db, owner)
	if err != nil || len(rows) == 0 {
		return byPayment, err
	}
	found, err := data_models.PayPalRowPayments(db, owner, rows)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if p, ok := found[r.TransactionID]; ok {
			byPayment[p.ID] = append(byPayment[p.ID], r)
		}
	}
	return byPayment, nil
}

// keptFrom is Kept for each payment, from rows grouped by paypalRowsByPayment.
func keptFrom(byPayment map[uint][]data_models.InvoicingPayPalRow, payments []data_models.InvoicingPayment) map[uint]int64 {
	out := make(map[uint]int64, len(payments))
	for _, p := range payments {
		out[p.ID] = p.GrossCents
		if rs := byPayment[p.ID]; len(rs) > 0 {
			out[p.ID] = countPayPalRows(p.GrossCents, rs).KeptCents
		}
	}
	return out
}

// nothingKept splits the payments into those with something kept and those
// with nothing kept, each in the order given.
func nothingKept(payments []data_models.InvoicingPayment, kept map[uint]int64) (some, none []data_models.InvoicingPayment) {
	for _, p := range payments {
		if kept[p.ID] <= 0 {
			none = append(none, p)
		} else {
			some = append(some, p)
		}
	}
	return some, none
}

// refuseNothingKept is Create invoice's and the ticked Generate's refusal of a
// payment with nothing kept (ruling 10). The callers have already refused or
// passed over every payment a live invoice covers, so each one here is on no
// issued invoice and no draft. The check that issue and draft edit share does
// not call it: a draft made before the refund can still be edited and issued,
// and its difference warning says what is wrong.
func refuseNothingKept(payments []data_models.InvoicingPayment, kept map[uint]int64) *invoicingGuardError {
	_, none := nothingKept(payments, kept)
	if len(none) == 0 {
		return nil
	}
	ids := make([]uint, 0, len(none))
	for _, p := range none {
		ids = append(ids, p.ID)
	}
	return guard(http.StatusUnprocessableEntity, codePaymentNothingKept, "%s", msgPaymentNothingKept).
		with("payment_id", ids[0], "payment_ids", ids)
}
