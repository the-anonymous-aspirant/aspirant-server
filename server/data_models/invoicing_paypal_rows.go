package data_models

import (
	"sort"
	"strings"
	"time"

	"github.com/jinzhu/gorm"
)

// The three kinds of PayPal row that belong to a payment of money in
// (system_3 #12350, Words). Each has one label on every surface: "Refund
// paid", "Reversal" and "Reversal returned".
const (
	PayPalRowRefundPaid       = "refund_paid"
	PayPalRowReversal         = "reversal"
	PayPalRowReversalReturned = "reversal_returned"
)

// InvoicingPayPalRow is a refund ze paid, a reversal, or a reversal
// returned to zir, as one PayPal file gives it (system_3 #12350, ruling 1).
// It is stored when its file is imported, whether or not its payment is in
// the book, and it is stored once per book and PayPal id: a later import of
// the same row counts as already imported, and the first amount stands.
//
// It keeps no name and no note: those are its payment's. Its payment is
// never stored on it either. PayPalRowPayments finds it each time the book is
// read, so the order of the files does not matter and a payment removed when
// the row arrived is found once it is restored.
//
// No list or look-up of payments or expenses reads this table, so a reader
// that does not know about rows leaves them out: that is the Book as it was
// before rows existed.
type InvoicingPayPalRow struct {
	ID          uint `json:"id" gorm:"primary_key"`
	OwnerUserID uint `json:"-" gorm:"column:owner_user_id;not null;default:0;unique_index:idx_invoicing_paypal_rows_owner_txn"`
	// TransactionID is PayPal's own id for the row.
	TransactionID string `json:"transaction_id" gorm:"type:text;not null;unique_index:idx_invoicing_paypal_rows_owner_txn"`
	// ReferenceTxnID names the payment the row belongs to, or, for a return
	// that names its reversal, that reversal's own id.
	ReferenceTxnID string    `json:"reference_txn_id" gorm:"type:text;not null"`
	Kind           string    `json:"kind" gorm:"type:text;not null"`
	PaidOn         time.Time `json:"paid_on" gorm:"type:date;not null"`
	Currency       string    `json:"currency" gorm:"type:text;not null"`
	// AmountCents is positive: the money that went out, or for a reversal
	// returned the money that came back.
	AmountCents int64 `json:"amount_cents" gorm:"not null"`
	// FeeCents is the row's Fee as its file gives it, 0 when the file has no
	// fee column (system_3 #12382, c76987 on #12350). Nothing reads it yet.
	FeeCents  int64     `json:"fee_cents" gorm:"not null;default:0"`
	CreatedAt time.Time `json:"created_at"`
}

func (InvoicingPayPalRow) TableName() string { return "invoicing_paypal_rows" }

// IsPayPalRowKind reports whether s is one of the three row kinds.
func IsPayPalRowKind(s string) bool {
	return s == PayPalRowRefundPaid || s == PayPalRowReversal || s == PayPalRowReversalReturned
}

// ListInvoicingPayPalRows returns the owner's stored rows, oldest day first.
func ListInvoicingPayPalRows(db *gorm.DB, owner uint) ([]InvoicingPayPalRow, error) {
	var rows []InvoicingPayPalRow
	err := db.Where("owner_user_id = ?", owner).Order("paid_on asc, transaction_id asc").Find(&rows).Error
	return rows, err
}

// StoredPayPalRowIDs returns which of the given PayPal ids are stored as rows
// in the owner's book.
func StoredPayPalRowIDs(db *gorm.DB, owner uint, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, part := range chunks(nonEmpty(ids)) {
		var found []string
		if err := db.Model(&InvoicingPayPalRow{}).
			Where("owner_user_id = ? AND transaction_id IN (?)", owner, part).
			Pluck("transaction_id", &found).Error; err != nil {
			return nil, err
		}
		for _, id := range found {
			out[id] = true
		}
	}
	return out, nil
}

// InsertInvoicingPayPalRows stores new rows. A row whose PayPal id is
// already stored in the book is left as it is (the first amount stands), so
// two imports that race cannot store one row twice.
func InsertInvoicingPayPalRows(tx *gorm.DB, rows []InvoicingPayPalRow) error {
	now := gorm.NowFunc()
	for _, r := range rows {
		if err := tx.Exec(`INSERT INTO invoicing_paypal_rows
			(owner_user_id, transaction_id, reference_txn_id, kind, paid_on, currency, amount_cents, fee_cents, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (owner_user_id, transaction_id) DO NOTHING`,
			r.OwnerUserID, r.TransactionID, r.ReferenceTxnID, r.Kind, r.PaidOn, r.Currency, r.AmountCents, r.FeeCents, now).Error; err != nil {
			return err
		}
	}
	return nil
}

// PayPalRowPayments finds each row's payment (system_3 #12350, ruling 1). The
// payment is the owner's own payment of money in, live or removed, in the
// row's own currency, that is one of:
//   - an imported PayPal payment whose transaction id is the row's Reference
//     Txn ID;
//   - a hand-entered payment with method PayPal whose reference is that id,
//     compared in upper case as a hand entry stores it;
//   - or, when the Reference Txn ID is the own PayPal id of a stored row, that
//     row's payment. One step only.
//
// A payment deleted for good is no payment. The result maps a row's own
// PayPal id to its payment; a row with none is not in the map. rows are the
// owner's stored rows (the third look-up reads among them) plus any the
// caller is about to store.
func PayPalRowPayments(db *gorm.DB, owner uint, rows []InvoicingPayPalRow) (map[string]InvoicingPayment, error) {
	out := map[string]InvoicingPayment{}
	if len(rows) == 0 {
		return out, nil
	}
	byOwnID := map[string]InvoicingPayPalRow{}
	refSet := map[string]bool{}
	for _, r := range rows {
		byOwnID[r.TransactionID] = r
		refSet[r.ReferenceTxnID] = true
	}
	for _, r := range rows {
		if other, ok := byOwnID[r.ReferenceTxnID]; ok {
			refSet[other.ReferenceTxnID] = true
		}
	}
	refs := make([]string, 0, len(refSet))
	upper := make([]string, 0, len(refSet))
	for ref := range refSet {
		refs = append(refs, ref)
		upper = append(upper, strings.ToUpper(ref))
	}
	sort.Strings(refs)
	sort.Strings(upper)

	imported := map[string][]InvoicingPayment{}
	for _, part := range chunks(nonEmpty(refs)) {
		var found []InvoicingPayment
		if err := db.Where("owner_user_id = ? AND source = ? AND entry = ? AND kind = ? AND transaction_id IN (?)",
			owner, "paypal", PaymentEntryImport, PaymentKindIncoming, part).Order("id asc").Find(&found).Error; err != nil {
			return nil, err
		}
		for _, p := range found {
			imported[p.TransactionID] = append(imported[p.TransactionID], p)
		}
	}
	byHand := map[string][]InvoicingPayment{}
	for _, part := range chunks(nonEmpty(upper)) {
		var found []InvoicingPayment
		if err := db.Where("owner_user_id = ? AND entry = ? AND method = ? AND kind = ? AND reference IN (?)",
			owner, PaymentEntryManual, "paypal", PaymentKindIncoming, part).Order("id asc").Find(&found).Error; err != nil {
			return nil, err
		}
		for _, p := range found {
			byHand[p.Reference] = append(byHand[p.Reference], p)
		}
	}

	direct := func(ref, currency string) (InvoicingPayment, bool) {
		for _, p := range imported[ref] {
			if p.Currency == currency {
				return p, true
			}
		}
		for _, p := range byHand[strings.ToUpper(ref)] {
			if p.Currency == currency {
				return p, true
			}
		}
		return InvoicingPayment{}, false
	}
	for _, r := range rows {
		if r.ReferenceTxnID == "" {
			continue
		}
		if p, ok := direct(r.ReferenceTxnID, r.Currency); ok {
			out[r.TransactionID] = p
			continue
		}
		if other, ok := byOwnID[r.ReferenceTxnID]; ok && other.TransactionID != r.TransactionID {
			if p, ok := direct(other.ReferenceTxnID, r.Currency); ok {
				out[r.TransactionID] = p
			}
		}
	}
	return out, nil
}

// PayPalRowsOfPayment returns the stored rows that follow the payment, each
// found by PayPalRowPayments.
func PayPalRowsOfPayment(db *gorm.DB, p InvoicingPayment) ([]InvoicingPayPalRow, error) {
	rows, err := ListInvoicingPayPalRows(db, p.OwnerUserID)
	if err != nil {
		return nil, err
	}
	payments, err := PayPalRowPayments(db, p.OwnerUserID, rows)
	if err != nil {
		return nil, err
	}
	var out []InvoicingPayPalRow
	for _, r := range rows {
		if q, ok := payments[r.TransactionID]; ok && q.ID == p.ID {
			out = append(out, r)
		}
	}
	return out, nil
}

// PayPalExpenseIDs returns which of the given PayPal ids are expenses in the
// owner's book, live or removed (ruling 4, line b). An expense deleted for
// good is gone, so its row is decided by the later lines.
func PayPalExpenseIDs(db *gorm.DB, owner uint, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, part := range chunks(nonEmpty(ids)) {
		var found []string
		if err := db.Model(&InvoicingExpense{}).
			Where("owner_user_id = ? AND source = ? AND transaction_id IN (?)", owner, "paypal", part).
			Pluck("transaction_id", &found).Error; err != nil {
			return nil, err
		}
		for _, id := range found {
			out[id] = true
		}
	}
	return out, nil
}

// TombstonedPayPalPayments returns which of the given ids name a PayPal
// payment the owner deleted for good (ruling 4, line d).
func TombstonedPayPalPayments(db *gorm.DB, owner uint, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, part := range chunks(nonEmpty(ids)) {
		var found []string
		if err := db.Model(&InvoicingPaymentTombstone{}).
			Where("owner_user_id = ? AND source = ? AND transaction_id IN (?)", owner, "paypal", part).
			Pluck("transaction_id", &found).Error; err != nil {
			return nil, err
		}
		for _, id := range found {
			out[id] = true
		}
	}
	return out, nil
}

// StoredPayPalOutgoingIDs returns which of the given ids name a stored PayPal
// withdrawal or a PayPal expense, live or removed (ruling 4, line e).
func StoredPayPalOutgoingIDs(db *gorm.DB, owner uint, ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, part := range chunks(nonEmpty(ids)) {
		var found []string
		if err := db.Model(&InvoicingPayment{}).
			Where("owner_user_id = ? AND source = ? AND kind = ? AND transaction_id IN (?)", owner, "paypal", PaymentKindWithdrawal, part).
			Pluck("transaction_id", &found).Error; err != nil {
			return nil, err
		}
		for _, id := range found {
			out[id] = true
		}
	}
	expenses, err := PayPalExpenseIDs(db, owner, ids)
	if err != nil {
		return nil, err
	}
	for id := range expenses {
		out[id] = true
	}
	return out, nil
}
