package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"aspirant-online/server/data_models"

	"github.com/jinzhu/gorm"
)

// system_3 #12307: a client that nothing names can be deleted. One that a
// payment, an invoice or an expense names, removed ones and drafts included,
// is refused with its counts, and the list says the same before any press.

const (
	deleteClientsUser  = uint(7)
	deleteClientsOther = uint(8)
)

func newDeleteClient(t *testing.T, db *gorm.DB, owner uint, name string) uint {
	t.Helper()
	cl := data_models.InvoicingClient{OwnerUserID: owner, Name: name, Address: "Probeweg 1\n10115 Berlin", PayPalEmail: "probe@example.org"}
	if err := db.Create(&cl).Error; err != nil {
		t.Fatalf("client: %v", err)
	}
	return cl.ID
}

var deleteRefSeq int

func nameByPayment(t *testing.T, db *gorm.DB, owner, client uint, removed bool) {
	t.Helper()
	deleteRefSeq++
	p := data_models.InvoicingPayment{OwnerUserID: owner, Source: "manual", TransactionID: fmt.Sprintf("T-%d", deleteRefSeq),
		Kind: "payment", PaidOn: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), Currency: "EUR", GrossCents: 5000, ClientID: &client}
	if removed {
		at := time.Now()
		p.RemovedAt = &at
	}
	if err := db.Create(&p).Error; err != nil {
		t.Fatalf("payment: %v", err)
	}
}

func nameByInvoice(t *testing.T, db *gorm.DB, owner, client uint, status string) {
	t.Helper()
	inv := data_models.InvoicingInvoice{OwnerUserID: owner, Status: status, ClientID: &client}
	if status != data_models.InvoiceStatusDraft {
		deleteRefSeq++
		n := fmt.Sprintf("RE-%d", deleteRefSeq)
		inv.InvoiceNumber = &n
	}
	if err := db.Create(&inv).Error; err != nil {
		t.Fatalf("invoice: %v", err)
	}
}

func nameByExpense(t *testing.T, db *gorm.DB, owner, client uint, removed bool) {
	t.Helper()
	deleteRefSeq++
	e := data_models.InvoicingExpense{OwnerUserID: owner, Source: "manual", TransactionID: fmt.Sprintf("E-%d", deleteRefSeq),
		PaidOn: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC), Currency: "EUR", AmountCents: 1500, ClientID: &client}
	if removed {
		at := time.Now()
		e.RemovedAt = &at
	}
	if err := db.Create(&e).Error; err != nil {
		t.Fatalf("expense: %v", err)
	}
}

func clientDeleteAudits(t *testing.T, db *gorm.DB, id uint) []data_models.InvoicingAuditEvent {
	t.Helper()
	var rows []data_models.InvoicingAuditEvent
	if err := db.Where("entity_type = ? AND entity_id = ? AND action = ?", invoicingEntityClient, id, invoicingActionDelete).Find(&rows).Error; err != nil {
		t.Fatalf("audit: %v", err)
	}
	return rows
}

func TestDeleteClient_AnUnusedClientIsDeletedAndTheRecordHoldsNothingOfIt(t *testing.T) {
	db := setupInvoicingDB(t)
	r := setupInvoicingRouter(db, deleteClientsUser)
	// A client with a name, an email, a PayPal email and an IBAN (security's
	// condition 2 on #12307): none of them may reach the delete's record or
	// its answer, and the IBAN leaves with the row.
	w := invoicingDo(r, "POST", "/invoicing/clients", fmt.Sprintf(`{"name":"Mara Esempio","address":"Probeweg 1\n10115 Berlin","email":"mara@example.org","paypal_email":"mara.pay@example.org","iban":%q}`, exampleIBAN))
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body.String())
	}
	id := decodeClient(t, w.Body.String()).ID
	var before []data_models.InvoicingAuditEvent
	db.Where("entity_type = ? AND entity_id = ?", invoicingEntityClient, id).Find(&before)

	w = invoicingDo(r, "DELETE", fmt.Sprintf("/invoicing/clients/%d", id), "")
	if w.Code != http.StatusOK || w.Body.String() != fmt.Sprintf(`{"deleted":%d}`, id) {
		t.Fatalf("delete: %d %s, want 200 {\"deleted\":%d}", w.Code, w.Body.String(), id)
	}
	if got, _ := data_models.GetInvoicingClient(db, deleteClientsUser, id); got != nil {
		t.Fatalf("the client is still there: %+v", got)
	}
	var left int
	db.Model(&data_models.InvoicingClient{}).Where("iban = ?", exampleIBAN).Count(&left)
	if left != 0 {
		t.Errorf("%d client rows still hold the IBAN", left)
	}
	var all []data_models.InvoicingAuditEvent
	db.Find(&all)
	for _, a := range all {
		if strings.Contains(a.Details, exampleIBAN) {
			t.Errorf("audit row %d holds the IBAN: %s", a.ID, a.Details)
		}
	}
	audits := clientDeleteAudits(t, db, id)
	if len(audits) != 1 || audits[0].UserID != deleteClientsUser || audits[0].Details != "{}" {
		t.Fatalf("delete audit rows %+v, want one with details {}", audits)
	}
	// The earlier rows of the client are left as they were.
	var after []data_models.InvoicingAuditEvent
	db.Where("entity_type = ? AND entity_id = ? AND action <> ?", invoicingEntityClient, id, invoicingActionDelete).Find(&after)
	if len(after) != len(before) || len(before) == 0 || after[0].Details != before[0].Details {
		t.Errorf("earlier audit rows changed: before %+v, after %+v", before, after)
	}

	// A second delete finds no client.
	if w := invoicingDo(r, "DELETE", fmt.Sprintf("/invoicing/clients/%d", id), ""); w.Code != http.StatusNotFound {
		t.Errorf("a second delete: %d %s, want 404", w.Code, w.Body.String())
	}
}

func TestDeleteClient_ANamedClientIsRefusedWithItsCounts(t *testing.T) {
	cases := []struct {
		name    string
		refer   func(t *testing.T, db *gorm.DB, id uint)
		want    data_models.ClientReferences
		message string
	}{
		{"a payment", func(t *testing.T, db *gorm.DB, id uint) { nameByPayment(t, db, deleteClientsUser, id, false) },
			data_models.ClientReferences{Payments: 1}, "Cannot be deleted: 1 payment names this client."},
		{"a removed payment", func(t *testing.T, db *gorm.DB, id uint) { nameByPayment(t, db, deleteClientsUser, id, true) },
			data_models.ClientReferences{Payments: 1}, "Cannot be deleted: 1 payment names this client."},
		{"a draft", func(t *testing.T, db *gorm.DB, id uint) {
			nameByInvoice(t, db, deleteClientsUser, id, data_models.InvoiceStatusDraft)
		}, data_models.ClientReferences{Invoices: 1}, "Cannot be deleted: 1 invoice names this client."},
		{"an issued invoice", func(t *testing.T, db *gorm.DB, id uint) {
			nameByInvoice(t, db, deleteClientsUser, id, data_models.InvoiceStatusIssued)
		}, data_models.ClientReferences{Invoices: 1}, "Cannot be deleted: 1 invoice names this client."},
		{"a removed expense", func(t *testing.T, db *gorm.DB, id uint) { nameByExpense(t, db, deleteClientsUser, id, true) },
			data_models.ClientReferences{Expenses: 1}, "Cannot be deleted: 1 expense names this client."},
		{"three payments and two invoices", func(t *testing.T, db *gorm.DB, id uint) {
			for i := 0; i < 3; i++ {
				nameByPayment(t, db, deleteClientsUser, id, i == 2)
			}
			nameByInvoice(t, db, deleteClientsUser, id, data_models.InvoiceStatusDraft)
			nameByInvoice(t, db, deleteClientsUser, id, data_models.InvoiceStatusIssued)
		}, data_models.ClientReferences{Payments: 3, Invoices: 2}, "Cannot be deleted: 3 payments and 2 invoices name this client."},
		{"one of each", func(t *testing.T, db *gorm.DB, id uint) {
			nameByPayment(t, db, deleteClientsUser, id, false)
			nameByInvoice(t, db, deleteClientsUser, id, data_models.InvoiceStatusDraft)
			nameByExpense(t, db, deleteClientsUser, id, false)
		}, data_models.ClientReferences{Payments: 1, Invoices: 1, Expenses: 1}, "Cannot be deleted: 1 payment, 1 invoice and 1 expense name this client."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupInvoicingDB(t)
			r := setupInvoicingRouter(db, deleteClientsUser)
			id := newDeleteClient(t, db, deleteClientsUser, "Mara Esempio")
			other := newDeleteClient(t, db, deleteClientsUser, "Mara Esempio")
			tc.refer(t, db, id)

			w := invoicingDo(r, "DELETE", fmt.Sprintf("/invoicing/clients/%d", id), "")
			if w.Code != http.StatusConflict {
				t.Fatalf("delete: %d %s, want 409", w.Code, w.Body.String())
			}
			var resp struct {
				Error ErrorDetail `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			want := map[string]interface{}{"payments": float64(tc.want.Payments), "invoices": float64(tc.want.Invoices), "expenses": float64(tc.want.Expenses)}
			if resp.Error.Code != "client_in_use" || resp.Error.Message != tc.message || fmt.Sprint(resp.Error.Details) != fmt.Sprint(want) {
				t.Fatalf("refusal %+v, want client_in_use %q %v", resp.Error, tc.message, want)
			}
			if strings.Contains(w.Body.String(), "Mara") || strings.Contains(w.Body.String(), "example.org") {
				t.Errorf("the refusal names the client: %s", w.Body.String())
			}
			if got, _ := data_models.GetInvoicingClient(db, deleteClientsUser, id); got == nil {
				t.Fatal("a refused delete removed the client")
			}
			if n := len(clientDeleteAudits(t, db, id)); n != 0 {
				t.Errorf("a refused delete wrote %d audit rows", n)
			}

			// The list says the same before any press, and the namesake that
			// nothing names reads as free.
			lw := invoicingDo(r, "GET", "/invoicing/clients", "")
			var list struct {
				Clients []struct {
					ID         uint                         `json:"id"`
					References data_models.ClientReferences `json:"references"`
				} `json:"clients"`
			}
			if err := json.Unmarshal(lw.Body.Bytes(), &list); err != nil || lw.Code != http.StatusOK {
				t.Fatalf("list: %d %s", lw.Code, lw.Body.String())
			}
			got := map[uint]data_models.ClientReferences{}
			for _, c := range list.Clients {
				got[c.ID] = c.References
			}
			if got[id] != tc.want || got[other] != (data_models.ClientReferences{}) {
				t.Errorf("list references %+v, want %d: %+v and %d: none", got, id, tc.want, other)
			}

			// The namesake goes.
			if w := invoicingDo(r, "DELETE", fmt.Sprintf("/invoicing/clients/%d", other), ""); w.Code != http.StatusOK {
				t.Errorf("delete of the unnamed namesake: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestDeleteClient_AnotherBooksClientAnswersAsAnUnknownID(t *testing.T) {
	db := setupInvoicingDB(t)
	theirs := newDeleteClient(t, db, deleteClientsOther, "Atelier Beispiel")
	r := setupInvoicingRouter(db, deleteClientsUser)

	unknown := invoicingDo(r, "DELETE", "/invoicing/clients/999999", "")
	w := invoicingDo(r, "DELETE", fmt.Sprintf("/invoicing/clients/%d", theirs), "")
	if w.Code != http.StatusNotFound || w.Body.String() != unknown.Body.String() {
		t.Fatalf("another book's client: %d %s, want what an unknown id answers: %d %s", w.Code, w.Body.String(), unknown.Code, unknown.Body.String())
	}
	if got, _ := data_models.GetInvoicingClient(db, deleteClientsOther, theirs); got == nil {
		t.Fatal("another book's client was deleted")
	}
}

func TestDeleteClient_InvalidID(t *testing.T) {
	db := setupInvoicingDB(t)
	r := setupInvoicingRouter(db, deleteClientsUser)
	for _, id := range []string{"0", "abc", "-1"} {
		if w := invoicingDo(r, "DELETE", "/invoicing/clients/"+id, ""); w.Code != http.StatusBadRequest {
			t.Errorf("id %q: %d %s, want 400", id, w.Code, w.Body.String())
		}
	}
}

func TestClientInUseMessage(t *testing.T) {
	for _, tc := range []struct {
		r    data_models.ClientReferences
		want string
	}{
		{data_models.ClientReferences{Payments: 2}, "Cannot be deleted: 2 payments name this client."},
		{data_models.ClientReferences{Invoices: 1, Expenses: 4}, "Cannot be deleted: 1 invoice and 4 expenses name this client."},
	} {
		if got := clientInUseMessage(tc.r); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.r, got, tc.want)
		}
	}
}
