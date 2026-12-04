package data_models

import "github.com/jinzhu/gorm"

// ClientReferences counts the rows of one book that name a client by
// client_id (system_3 #12307). Removed payments and expenses count, because a
// restore would bring back a row pointing at nothing; drafts, issued and
// cancelled invoices count alike. A purged payment or expense is gone from its
// table, so it does not.
type ClientReferences struct {
	Payments int `json:"payments"`
	Invoices int `json:"invoices"`
	Expenses int `json:"expenses"`
}

// Any reports whether anything names the client.
func (r ClientReferences) Any() bool { return r.Payments+r.Invoices+r.Expenses > 0 }

// clientReferenceTables are the tables whose client_id names a client. A new
// table with a client_id column belongs here, or a client it names could be
// deleted from under it.
var clientReferenceTables = []struct {
	table string
	add   func(r *ClientReferences, n int)
}{
	{"invoicing_payments", func(r *ClientReferences, n int) { r.Payments += n }},
	{"invoicing_invoices", func(r *ClientReferences, n int) { r.Invoices += n }},
	{"invoicing_expenses", func(r *ClientReferences, n int) { r.Expenses += n }},
}

// InvoicingClientReferences counts, for each client of the owner's book, the
// rows that name it. A client nothing names is absent from the map; its zero
// value reads as no references.
func InvoicingClientReferences(db *gorm.DB, owner uint) (map[uint]ClientReferences, error) {
	out := map[uint]ClientReferences{}
	for _, t := range clientReferenceTables {
		rows, err := db.Raw("SELECT client_id, COUNT(*) FROM "+t.table+" WHERE owner_user_id = ? AND client_id IS NOT NULL GROUP BY client_id", owner).Rows()
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id uint
			var n int
			if err := rows.Scan(&id, &n); err != nil {
				rows.Close()
				return nil, err
			}
			r := out[id]
			t.add(&r, n)
			out[id] = r
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
