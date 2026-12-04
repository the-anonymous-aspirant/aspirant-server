package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"aspirant-online/server/data_models"

	"github.com/jinzhu/gorm"
)

// Every writer that names a client the request chooses takes the book lock
// before it reads that client (system_3 #13359). The client delete holds the
// same lock while it checks that nothing names the client, and nothing has a
// foreign key to invoicing_clients. So a writer that read the client first,
// or took no lock, could commit a row naming a client a delete had just
// removed.
//
// The tests run on sqlite with one connection, which serialises everything,
// so two requests in parallel cannot show the race. The spy stands in for the
// book lock instead: it takes the real lock and then deletes the client in
// that transaction, as a delete that committed just before the lock was
// granted would leave it. A writer that reads the client after its lock finds
// it gone. A writer that read it before, or never locked, names it.

const lockRaceUser = invoiceFixtureUser

// lockRaceFixture is the id-range fixture (a draft, an expense, a payment
// without a client) with the N26 import routes, and client X, whom nothing
// names: the client each writer is asked to name.
type lockRaceFixture struct {
	*idRangeFixture
	clientX uint
}

const (
	lockRaceEmail = "atelier@example.test"
	lockRaceTxn   = "5EE55555EE5555555"
)

func newLockRaceFixture(t *testing.T) *lockRaceFixture {
	t.Helper()
	x := newIDRangeFixture(t)
	x.r.POST("/invoicing/payments/import-n26/parse", ImportN26ParseHandler)
	x.r.POST("/invoicing/payments/import-n26/confirm", ImportN26ConfirmHandler)
	w := invoicingDo(x.r, "POST", "/invoicing/clients",
		fmt.Sprintf(`{"name":"Atelier Beispiel","paypal_email":%q,"iban":%q}`, lockRaceEmail, exampleIBANSpaced))
	var created struct {
		Client data_models.InvoicingClient `json:"client"`
	}
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &created) != nil || created.Client.ID == 0 {
		t.Fatalf("seed client X: %d %s", w.Code, w.Body.String())
	}
	return &lockRaceFixture{idRangeFixture: x, clientX: created.Client.ID}
}

// namesX counts the rows of every client-naming table that name client X.
func (f *lockRaceFixture) namesX(t *testing.T) int {
	t.Helper()
	total := 0
	for _, table := range []string{"invoicing_payments", "invoicing_invoices", "invoicing_expenses"} {
		var n int
		if err := f.db.Table(table).Where("client_id = ?", f.clientX).Count(&n).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		total += n
	}
	return total
}

// armDelete replaces the book lock, until the test ends, with one that takes
// the real lock and then, the first time, deletes client X in the same
// transaction. It returns how many times the delete ran.
func (f *lockRaceFixture) armDelete(t *testing.T) *int {
	t.Helper()
	fired := 0
	real := lockBook
	lockBook = func(tx *gorm.DB, owner uint) error {
		if err := real(tx, owner); err != nil {
			return err
		}
		if fired == 0 {
			if err := tx.Exec("DELETE FROM invoicing_clients WHERE id = ? AND owner_user_id = ?", f.clientX, owner).Error; err != nil {
				return err
			}
		}
		fired++
		return nil
	}
	t.Cleanup(func() { lockBook = real })
	return &fired
}

// lockRaceWriters are the writers that name a client the request chooses. A
// draft create and draft generation are not here: they take the client from
// payments that already name it, so the delete refuses that client.
var lockRaceWriters = []struct {
	name string
	call func(t *testing.T, f *lockRaceFixture) *httptest.ResponseRecorder
}{
	{"draft edit, client_id only", func(t *testing.T, f *lockRaceFixture) *httptest.ResponseRecorder {
		return invoicingDo(f.r, "PUT", fmt.Sprintf("/invoicing/invoices/%d", f.draftID), fmt.Sprintf(`{"client_id":%d}`, f.clientX))
	}},
	{"manual payment", func(t *testing.T, f *lockRaceFixture) *httptest.ResponseRecorder {
		return invoicingDo(f.r, "POST", "/invoicing/payments/manual",
			fmt.Sprintf(`{"paid_on":"2026-07-14","gross_cents":1000,"method":"cash","note":"x","client_id":%d}`, f.clientX))
	}},
	{"payment edit", func(t *testing.T, f *lockRaceFixture) *httptest.ResponseRecorder {
		return invoicingDo(f.r, "PATCH", fmt.Sprintf("/invoicing/payments/%d", f.payments[2].ID), fmt.Sprintf(`{"client_id":%d}`, f.clientX))
	}},
	{"add payers", func(t *testing.T, f *lockRaceFixture) *httptest.ResponseRecorder {
		// A payer is offered only under a name.
		if err := f.db.Model(&data_models.InvoicingPayment{}).Where("id = ?", f.payments[1].ID).
			UpdateColumn("sender_name", "Atelier Beispiel").Error; err != nil {
			t.Fatalf("name the payer: %v", err)
		}
		return invoicingDo(f.r, "POST", "/invoicing/payers",
			fmt.Sprintf(`{"payers":[{"payment_ids":[%d],"client_id":%d}]}`, f.payments[1].ID, f.clientX))
	}},
	{"manual expense", func(t *testing.T, f *lockRaceFixture) *httptest.ResponseRecorder {
		return invoicingDo(f.r, "POST", "/invoicing/expenses/manual",
			fmt.Sprintf(`{"paid_on":"2026-07-02","amount_cents":2500,"client_id":%d}`, f.clientX))
	}},
	{"expense edit", func(t *testing.T, f *lockRaceFixture) *httptest.ResponseRecorder {
		return invoicingDo(f.r, "PATCH", fmt.Sprintf("/invoicing/expenses/%d", f.expenseID), fmt.Sprintf(`{"client_id":%d}`, f.clientX))
	}},
	{"PayPal import, matched by email", func(t *testing.T, f *lockRaceFixture) *httptest.ResponseRecorder {
		csv := `"Date","Time","TimeZone","Name","Type","Status","Currency","Gross","Fee","Net","From Email Address","To Email Address","Transaction ID","Item Title","Reference Txn ID","Subject","Note","Balance Impact"` + "\n" +
			`"08/03/2026","10:00:00","CEST","Atelier Beispiel","General Payment","Completed","EUR","80.00","0.00","80.00","` + lockRaceEmail + `","flower@example.test","` + lockRaceTxn + `","","","","","Credit"` + "\n"
		return uploadCSV(t, f.r, csv, "mdy")
	}},
	{"N26 confirm, matched by IBAN", func(t *testing.T, f *lockRaceFixture) *httptest.ResponseRecorder {
		// The parse reads the file and takes no lock; the confirm writes.
		lockBefore := lockBook
		lockBook = data_models.LockInvoicingBook
		w := uploadN26(t, f.r, map[string][]byte{"export.csv": n26CSV(n26CSVLine("2026-10-02", "Atelier Beispiel", exampleIBANSpaced, "100.00"))})
		lockBook = lockBefore
		if w.Code != http.StatusOK {
			t.Fatalf("N26 parse: %d %s", w.Code, w.Body.String())
		}
		return confirmN26(t, f.r, decodeN26Parse(t, w).Files[0].Candidates)
	}},
}

// Unarmed, each writer names client X: the row exercises a write that names
// a client, so the armed run below is not vacuous.
func TestClientLock_EachWriterNamesTheClientItIsGiven(t *testing.T) {
	for _, wr := range lockRaceWriters {
		t.Run(wr.name, func(t *testing.T) {
			f := newLockRaceFixture(t)
			w := wr.call(t, f)
			if w.Code >= 300 {
				t.Fatalf("answered %d: %s", w.Code, w.Body.String())
			}
			if n := f.namesX(t); n != 1 {
				t.Fatalf("%d rows name client X, want 1", n)
			}
		})
	}
}

// Armed, the client is gone by the time the writer holds the book lock. The
// writer must refuse, or store its row without the client, and never name it.
func TestClientLock_AWriterReadsTheClientOnlyAfterTheBookLock(t *testing.T) {
	for _, wr := range lockRaceWriters {
		t.Run(wr.name, func(t *testing.T) {
			f := newLockRaceFixture(t)
			fired := f.armDelete(t)
			w := wr.call(t, f)
			if *fired == 0 {
				t.Fatalf("the writer never took the book lock (answered %d: %s)", w.Code, w.Body.String())
			}
			if w.Code >= 500 {
				t.Fatalf("answered %d: %s", w.Code, w.Body.String())
			}
			if n := f.namesX(t); n != 0 {
				t.Fatalf("%d rows name client X, which the delete removed (answered %d: %s)", n, w.Code, w.Body.String())
			}
		})
	}
}

