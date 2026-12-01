package handlers

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"aspirant-online/server/data_models"
)

// paypalRowsCase is one money case of system_3 #12350's table, as
// testdata/paypal_rows_cases.json holds it. The client's refundRows.js runs
// the same file.
type paypalRowsCase struct {
	Case    string `json:"case"`
	Name    string `json:"name"`
	Payment struct {
		PaidOn      string `json:"paid_on"`
		AmountCents int64  `json:"amount_cents"`
	} `json:"payment"`
	PaymentCounts bool `json:"payment_counts"`
	Rows          []struct {
		TransactionID string `json:"transaction_id"`
		Kind          string `json:"kind"`
		PaidOn        string `json:"paid_on"`
		AmountCents   int64  `json:"amount_cents"`
	} `json:"rows"`
	Counted []struct {
		PaidOn      string `json:"paid_on"`
		Kind        string `json:"kind"`
		ChangeCents int64  `json:"change_cents"`
	} `json:"counted"`
	Months map[string]struct {
		InCents  int64 `json:"in_cents"`
		OutCents int64 `json:"out_cents"`
	} `json:"months"`
	KeptCents                 int64 `json:"kept_cents"`
	RefundedPlusReversedCents int64 `json:"refunded_plus_reversed_cents"`
}

func loadPayPalRowsCases(t *testing.T) []paypalRowsCase {
	t.Helper()
	raw, err := os.ReadFile("testdata/paypal_rows_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []paypalRowsCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Cases) != 19 {
		t.Fatalf("the table holds %d cases, want A to S and L (19)", len(file.Cases))
	}
	return file.Cases
}

func (c paypalRowsCase) rows(t *testing.T) []data_models.InvoicingPayPalRow {
	out := make([]data_models.InvoicingPayPalRow, 0, len(c.Rows))
	for _, r := range c.Rows {
		day, err := time.Parse("2006-01-02", r.PaidOn)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, data_models.InvoicingPayPalRow{TransactionID: r.TransactionID, Kind: r.Kind, PaidOn: day, AmountCents: r.AmountCents, Currency: "EUR"})
	}
	return out
}

// Every case of the table: each row's count in the order of counting, the
// months the payment and its rows add up to, Kept, and refunded plus
// reversed now (ruling 7's second line).
func TestCountPayPalRows_TheSpecsMoneyCases(t *testing.T) {
	for _, c := range loadPayPalRowsCases(t) {
		t.Run(c.Case, func(t *testing.T) {
			got := countPayPalRows(c.Payment.AmountCents, c.rows(t))
			if len(got.Rows) != len(c.Counted) {
				t.Fatalf("%d rows counted, want %d", len(got.Rows), len(c.Counted))
			}
			months := map[string][2]int64{}
			if c.PaymentCounts {
				m := months[c.Payment.PaidOn[:7]]
				m[0] += c.Payment.AmountCents
				months[c.Payment.PaidOn[:7]] = m
			}
			for i, want := range c.Counted {
				r := got.Rows[i]
				if r.Row.PaidOn.Format("2006-01-02") != want.PaidOn || r.Row.Kind != want.Kind || r.ChangeCents != want.ChangeCents {
					t.Errorf("row %d: %s %s counts %d, want %s %s %d", i, r.Row.PaidOn.Format("2006-01-02"), r.Row.Kind, r.ChangeCents, want.PaidOn, want.Kind, want.ChangeCents)
				}
				if !c.PaymentCounts {
					continue
				}
				m := months[want.PaidOn[:7]]
				if r.ChangeCents > 0 {
					m[1] += r.ChangeCents
				} else if r.ChangeCents < 0 {
					m[0] -= r.ChangeCents
				}
				months[want.PaidOn[:7]] = m
			}
			for k, v := range months {
				if v == [2]int64{} {
					delete(months, k)
				}
			}
			if len(months) != len(c.Months) {
				t.Errorf("months %v, want %v", months, c.Months)
			}
			for k, want := range c.Months {
				if months[k] != [2]int64{want.InCents, want.OutCents} {
					t.Errorf("%s: in/out %v, want %d/%d", k, months[k], want.InCents, want.OutCents)
				}
			}
			if got.KeptCents != c.KeptCents {
				t.Errorf("kept %d, want %d", got.KeptCents, c.KeptCents)
			}
			if got.RefundedPlusReversedCents != c.RefundedPlusReversedCents {
				t.Errorf("refunded plus reversed %d, want %d", got.RefundedPlusReversedCents, c.RefundedPlusReversedCents)
			}
		})
	}
}

// The figures the spec's table states in words, pinned apart from the
// file, so a change to the file alone cannot move them.
func TestCountPayPalRows_TheTablesWords(t *testing.T) {
	day := func(s string) time.Time { d, _ := time.Parse("2006-01-02", s); return d }
	row := func(id, kind, on string, cents int64) data_models.InvoicingPayPalRow {
		return data_models.InvoicingPayPalRow{TransactionID: id, Kind: kind, PaidOn: day(on), AmountCents: cents}
	}
	// Case A, the user question: €30.00 out in November, €90.00 kept.
	a := countPayPalRows(12000, []data_models.InvoicingPayPalRow{row("R1", data_models.PayPalRowRefundPaid, "2026-11-12", 3000)})
	if a.Rows[0].ChangeCents != 3000 || a.KeptCents != 9000 {
		t.Errorf("case A: %+v", a)
	}
	// Case I: the return counts €90.00 in December, and the refunds and
	// reversals before it came to more than the payment.
	i := countPayPalRows(12000, []data_models.InvoicingPayPalRow{
		row("R1", data_models.PayPalRowRefundPaid, "2026-11-12", 3000),
		row("V1", data_models.PayPalRowReversal, "2026-11-20", 12000),
		row("W1", data_models.PayPalRowReversalReturned, "2026-12-05", 12000),
	})
	if i.Rows[2].ChangeCents != -9000 || !i.Rows[2].OverBefore || i.KeptCents != 9000 {
		t.Errorf("case I: %+v", i)
	}
	// Case O: the return counts €50.00, no more than was reversed, and
	// nothing before it was more than the payment.
	o := countPayPalRows(12000, []data_models.InvoicingPayPalRow{
		row("V1", data_models.PayPalRowReversal, "2026-11-20", 5000),
		row("W1", data_models.PayPalRowReversalReturned, "2026-12-05", 12000),
	})
	if o.Rows[1].ChangeCents != -5000 || o.Rows[1].OverBefore {
		t.Errorf("case O: %+v", o)
	}
	// Case R: a return dated before its reversal counts for nothing.
	r := countPayPalRows(12000, []data_models.InvoicingPayPalRow{
		row("V1", data_models.PayPalRowReversal, "2026-12-05", 12000),
		row("W1", data_models.PayPalRowReversalReturned, "2026-11-20", 12000),
	})
	if r.Rows[0].Row.TransactionID != "W1" || r.Rows[0].ChangeCents != 0 || r.Rows[1].ChangeCents != 12000 {
		t.Errorf("case R: %+v", r)
	}
}
