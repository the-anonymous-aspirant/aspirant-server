package handlers

import (
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"unicode"

	"aspirant-online/server/data_models"

	"github.com/gin-gonic/gin"
	"github.com/jinzhu/gorm"
)

// Payers from payments into the client book (system_3 #10548, under #10539;
// design §3.142 Decisions 4-6). The owner ticks which senders of zir incoming
// payments become clients; one transaction adds them and links every payment
// of each ticked row. Nothing here runs on its own: every row starts unticked
// in the dialog that calls these endpoints.

const (
	maxPayersPerAdd      = 200
	maxPaymentsPerAdd    = 2000
	payerLeftOutPayPal   = "paypal_to_n26"
	payerLeftOutCategory = "other_category"
	payerLeftOutNoName   = "no_name"
)

type payerCurrencyTotal struct {
	Currency string `json:"currency"`
	Cents    int64  `json:"cents"`
}

type payerClientRef struct {
	ID          uint   `json:"id"`
	Name        string `json:"name"`
	PayPalEmail string `json:"paypal_email"`
	// HasIBAN says whether the client already has an IBAN, never which one
	// (security C5, c75108): the dialog needs only to know whether saving
	// would give it the row's (system_3 #12232).
	HasIBAN bool `json:"has_iban"`
}

// payerCandidate is one row of the dialog: one sender, grouped by PayPal
// email or else by Decision 4's "the same" name.
type payerCandidate struct {
	Key          string               `json:"key"`
	Payer        string               `json:"payer"`
	TidiedName   string               `json:"tidied_name"`
	PayPalEmail  string               `json:"paypal_email,omitempty"`
	PaymentIDs   []uint               `json:"payment_ids"`
	PaymentCount int                  `json:"payment_count"`
	Totals       []payerCurrencyTotal `json:"totals"`
	FirstPaidOn  string               `json:"first_paid_on"`
	LastPaidOn   string               `json:"last_paid_on"`
	// SameClient is a client already in the book that this payer is (by
	// PayPal email, or by Decision 4's "the same" name): the dialog offers it
	// rather than a new client.
	SameClient *payerClientRef `json:"same_client,omitempty"`
	// MatchesSeveral is true when the payer's name is the one thing that
	// matched and it fits more than one client: SameClient is then left out
	// and the dialog asks which (system_3 #12393 ruling 6). Such a payer
	// still counts as one that matches a client (#12294's sentence).
	MatchesSeveral bool `json:"matches_several,omitempty"`
	// CarriesIBAN is true when every payment of the row carries the same N26
	// payer IBAN and no client in the book has it yet: the value saving
	// would put on a client that has none. The IBAN itself is never served
	// (security C5, c75108; system_3 #12232).
	CarriesIBAN bool `json:"carries_iban"`
	iban        string
	mixedIBAN   bool
}

// tidyPayerName is Decision 6: trim and collapse spaces; a name written all
// in capitals or all in lower case is capitalised word by word; a name in
// mixed case is kept as written, because someone wrote it that way.
//
// Where a word starts (system_3 #12314, design c83830, amending Decision 6):
// after a space and after a hyphen ("Anna-Lena"). After an apostrophe only
// when it is the one apostrophe in its word and more than one letter follows
// it before the word ends ("O'Brien", "D'Angelo"; not "Max's", not
// "Rock'n'roll": a word with two is a contraction, not a name prefix).
//
// aspirant-client's tidyName is the same rule, for hand entry. Both run one
// table of cases: the client's tests/e2e/fixtures/payer_tidy_cases.json, of
// which testdata/payer_tidy_cases.json is a copy.
func tidyPayerName(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" || (s != strings.ToUpper(s) && s != strings.ToLower(s)) {
		return s
	}
	runes := []rune(strings.ToLower(s))
	var b strings.Builder
	start := true
	for i, r := range runes {
		if start && unicode.IsLetter(r) {
			b.WriteRune(unicode.ToUpper(r))
			start = false
			continue
		}
		b.WriteRune(r)
		switch {
		case isNameWordEnd(r):
			start = true
		case isNameApostrophe(r):
			start = apostropheStartsWord(runes, i)
		default:
			start = false
		}
	}
	return b.String()
}

func isNameWordEnd(r rune) bool { return r == ' ' || r == '-' }

func isNameApostrophe(r rune) bool { return r == '\'' || r == '’' }

// apostropheStartsWord is whether the apostrophe at runes[at] starts a new
// word: it is the one apostrophe in its word, and more than one letter
// follows it before the word ends.
func apostropheStartsWord(runes []rune, at int) bool {
	from := at
	for from > 0 && !isNameWordEnd(runes[from-1]) {
		from--
	}
	to := at + 1
	for to < len(runes) && !isNameWordEnd(runes[to]) {
		to++
	}
	apostrophes := 0
	for _, r := range runes[from:to] {
		if isNameApostrophe(r) {
			apostrophes++
		}
	}
	if apostrophes != 1 {
		return false
	}
	letters := 0
	for _, r := range runes[at+1 : to] {
		if unicode.IsLetter(r) {
			letters++
		}
	}
	return letters > 1
}

// payerEmail is the grouping email of a payment: its sender's email,
// lower-cased (the PayPal import stores what PayPal printed).
func payerEmail(p data_models.InvoicingPayment) string {
	return strings.ToLower(strings.TrimSpace(p.SenderEmail))
}

// payerLeftOutReason says why an incoming, unlinked payment is not a
// candidate, or "" when it is one (Decision 5's rules, in this order).
func payerLeftOutReason(p data_models.InvoicingPayment) string {
	if isPayPalTransferIntoN26(p) {
		return payerLeftOutPayPal
	}
	if p.Category != data_models.PaymentCategoryUncategorised && p.Category != data_models.PaymentCategoryPaidWork {
		return payerLeftOutCategory
	}
	if payerEmail(p) == "" && normalisePayerName(p.SenderName) == "" {
		return payerLeftOutNoName
	}
	return ""
}

// payerKey groups a candidate payment: by PayPal email when it has one,
// otherwise by its normalised name.
func payerKey(p data_models.InvoicingPayment) string {
	if e := payerEmail(p); e != "" {
		return "email:" + e
	}
	return "name:" + normalisePayerName(p.SenderName)
}

// unlinkedIncomingPayments is the population both endpoints work from: the
// owner's incoming payments with no client yet.
func unlinkedIncomingPayments(db *gorm.DB, owner uint) ([]data_models.InvoicingPayment, error) {
	var ps []data_models.InvoicingPayment
	// A removed payment is matched to no payer until restored (§3.143 Decision 6).
	err := db.Where("owner_user_id = ? AND kind = ? AND client_id IS NULL AND removed_at IS NULL", owner, data_models.PaymentKindIncoming).
		Order("paid_on asc, id asc").Find(&ps).Error
	return ps, err
}

// buildPayerCandidates groups the population into dialog rows and counts what
// it leaves out, by kind.
func buildPayerCandidates(ps []data_models.InvoicingPayment, clients []data_models.InvoicingClient) ([]payerCandidate, map[string]int) {
	leftOut := map[string]int{}
	rows := map[string]*payerCandidate{}
	var order []string
	totals := map[string]map[string]int64{}
	for _, p := range ps {
		if why := payerLeftOutReason(p); why != "" {
			leftOut[why]++
			continue
		}
		k := payerKey(p)
		row := rows[k]
		if row == nil {
			payer := strings.Join(strings.Fields(p.SenderName), " ")
			if payer == "" {
				payer = payerEmail(p)
			}
			row = &payerCandidate{Key: k, Payer: payer, TidiedName: tidyPayerName(p.SenderName), PayPalEmail: payerEmail(p)}
			rows[k] = row
			order = append(order, k)
			totals[k] = map[string]int64{}
		}
		if row.TidiedName == "" && strings.TrimSpace(p.SenderName) != "" {
			row.TidiedName = tidyPayerName(p.SenderName)
		}
		if row.PaymentCount == 0 {
			row.iban = p.SenderIBAN
		} else if p.SenderIBAN != row.iban {
			row.mixedIBAN = true
		}
		row.PaymentIDs = append(row.PaymentIDs, p.ID)
		row.PaymentCount++
		totals[k][p.Currency] += p.GrossCents
		day := p.PaidOn.Format(invoicingDateLayout)
		if row.FirstPaidOn == "" || day < row.FirstPaidOn {
			row.FirstPaidOn = day
		}
		if day > row.LastPaidOn {
			row.LastPaidOn = day
		}
	}
	out := make([]payerCandidate, 0, len(order))
	for _, k := range order {
		row := rows[k]
		for cur, cents := range totals[k] {
			row.Totals = append(row.Totals, payerCurrencyTotal{Currency: cur, Cents: cents})
		}
		sort.Slice(row.Totals, func(i, j int) bool { return row.Totals[i].Currency < row.Totals[j].Currency })
		fieldName := row.TidiedName
		if fieldName == "" {
			fieldName = row.Payer
		}
		row.SameClient, row.MatchesSeveral = sameClientFor(row.PayPalEmail, fieldName, clients)
		row.CarriesIBAN = row.iban != "" && !row.mixedIBAN && !clientHasIBAN(clients, row.iban)
		out = append(out, *row)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].PaymentCount != out[j].PaymentCount {
			return out[i].PaymentCount > out[j].PaymentCount
		}
		return strings.ToLower(out[i].Payer) < strings.ToLower(out[j].Payer)
	})
	return out, leftOut
}

// clientHasIBAN reports whether any client in the book has iban (both in
// NormaliseIBAN's form).
func clientHasIBAN(clients []data_models.InvoicingClient, iban string) bool {
	for _, cl := range clients {
		if cl.IBAN == iban {
			return true
		}
	}
	return false
}

func clientRef(cl data_models.InvoicingClient) *payerClientRef {
	return &payerClientRef{ID: cl.ID, Name: cl.Name, PayPalEmail: cl.PayPalEmail, HasIBAN: cl.IBAN != ""}
}

// sameClientFor finds the book client a payer already is: one whose PayPal
// email is the payer's, else the one sameClientByName gives for its name.
// name is the text the row's field starts with: the tidied payer name.
// several is true when no email matched and the name fits more than one
// client, so the dialog asks which (system_3 #12393 ruling 6).
func sameClientFor(email, name string, clients []data_models.InvoicingClient) (ref *payerClientRef, several bool) {
	if email != "" {
		for _, cl := range clients {
			if strings.EqualFold(cl.PayPalEmail, email) {
				return clientRef(cl), false
			}
		}
	}
	cl, several := sameClientByName(name, clients)
	if cl != nil {
		return clientRef(*cl), false
	}
	return nil, several
}

// sameClientByName is ruling 5's steps 1 and 2 (system_3 #12360, as #12393
// ruling 4 amends them) for the client a name is. Two clients can share a
// name: "Add client" lets zir add a second Mara Esempio (#12264).
//   - Step 1: the clients whose names read alike name (readAlike). One wins;
//     two or more ask. A difference ze cannot see never chooses a client:
//     with "O'Neil" and "O’Neil" in the book, either asks.
//   - Step 2: if none reads alike, the clients that are the same as name
//     (sameClientName), and with each of them the clients whose names read
//     alike its name. One is the match; two or more ask, however they are
//     spelled.
//
// It returns the one client, or nil and whether the steps would ask. A name
// that fits no client gives nil and false. #12360's step 3, the first in the
// book's order, is gone: that is the question now.
func sameClientByName(name string, clients []data_models.InvoicingClient) (match *data_models.InvoicingClient, several bool) {
	var alike []int
	for i := range clients {
		if readAlike(clients[i].Name, name) {
			alike = append(alike, i)
		}
	}
	if len(alike) == 0 {
		for i := range clients {
			if sameClientName(clients[i].Name, name) {
				alike = append(alike, i)
				continue
			}
			for j := range clients {
				if sameClientName(clients[j].Name, name) && readAlike(clients[i].Name, clients[j].Name) {
					alike = append(alike, i)
					break
				}
			}
		}
	}
	switch len(alike) {
	case 0:
		return nil, false
	case 1:
		return &clients[alike[0]], false
	}
	return nil, true
}

// ListPayerCandidatesHandler is GET /invoicing/payers/candidates: the rows
// of "Add payers to your client book" and the counts of what it leaves out.
func ListPayerCandidatesHandler(c *gin.Context) {
	db := c.MustGet("db").(*gorm.DB)
	owner := invoicingUserID(c)
	ps, err := unlinkedIncomingPayments(db, owner)
	if err != nil {
		log.Printf("Error listing payments for payer candidates: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error listing payers")
		return
	}
	clients, err := data_models.ListInvoicingClients(db, owner)
	if err != nil {
		log.Printf("Error listing clients for payer candidates: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error listing payers")
		return
	}
	rows, leftOut := buildPayerCandidates(ps, clients)
	c.JSON(http.StatusOK, gin.H{
		"payers": rows,
		"left_out": gin.H{
			payerLeftOutPayPal:   leftOut[payerLeftOutPayPal],
			payerLeftOutCategory: leftOut[payerLeftOutCategory],
			payerLeftOutNoName:   leftOut[payerLeftOutNoName],
		},
	})
}

type payersAddRow struct {
	PaymentIDs    []uint `json:"payment_ids"`
	ClientID      *uint  `json:"client_id"`
	NewClientName string `json:"new_client_name"`
	// SecondClient makes the row's new client one of its own even when its
	// name is the same as an earlier row's (system_3 #12319: "Add as a
	// second Mara Esempio"). Without it, rows of one new name are one client.
	SecondClient bool `json:"second_client"`
}

type payersAddRequest struct {
	Payers []payersAddRow `json:"payers"`
}

// AddPayersHandler is POST /invoicing/payers: for each ticked row, link its
// payments to an existing client or to a new one, all in one transaction —
// every row is saved, or none is (Decision 5). Rows whose new names are the
// same (Decision 4) are one client, unless a row asks for a second one
// (system_3 #12319).
func AddPayersHandler(c *gin.Context) {
	db := c.MustGet("db").(*gorm.DB)
	owner := invoicingUserID(c)
	var req payersAddRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		RespondWithError(c, http.StatusBadRequest, "Invalid request body")
		return
	}
	bad := func(msg string) { respondError(c, http.StatusBadRequest, "invalid_field", msg) }
	if len(req.Payers) == 0 || len(req.Payers) > maxPayersPerAdd {
		bad(fmt.Sprintf("payers must list between 1 and %d rows", maxPayersPerAdd))
		return
	}
	seenPayment := map[uint]bool{}
	total := 0
	for i := range req.Payers {
		row := &req.Payers[i]
		row.NewClientName = strings.TrimSpace(row.NewClientName)
		if (row.ClientID == nil) == (row.NewClientName == "") {
			bad(fmt.Sprintf("payers[%d] needs exactly one of client_id and new_client_name", i))
			return
		}
		if row.NewClientName != "" {
			if !validOneLineName(row.NewClientName) || !validClientName(row.NewClientName) {
				msg := fmt.Sprintf("payers[%d].new_client_name must be one line of at most %d characters with at least one letter or digit", i, maxManualSenderRunes)
				// The row's own cause and position, so the dialog says it at
				// that payer (system_3 #12300 ruling 1).
				r := newClientNameRefusal(row.NewClientName)
				if r == nil {
					bad(msg)
					return
				}
				respondFieldRefusal(c, "new_client_name", &refusal{code: r.code, limit: r.limit, item: i + 1, whole: true, message: msg})
				return
			}
		} else if row.SecondClient {
			bad(fmt.Sprintf("payers[%d].second_client needs new_client_name", i))
			return
		}
		if len(row.PaymentIDs) == 0 {
			bad(fmt.Sprintf("payers[%d].payment_ids must not be empty", i))
			return
		}
		for _, id := range row.PaymentIDs {
			if id == 0 || seenPayment[id] {
				bad(fmt.Sprintf("payers[%d].payment_ids has a zero or repeated id", i))
				return
			}
			seenPayment[id] = true
		}
		total += len(row.PaymentIDs)
	}
	if total > maxPaymentsPerAdd {
		bad(fmt.Sprintf("at most %d payments per add", maxPaymentsPerAdd))
		return
	}

	fail := func(tx *gorm.DB, what string, err error) {
		tx.Rollback()
		log.Printf("Error adding payers (%s): %v", what, err)
		RespondWithError(c, http.StatusInternalServerError, "Error adding payers")
	}
	tx := db.Begin()
	defer tx.RollbackUnlessCommitted()
	// One add at a time per book: the candidate re-read, the duplicate-name
	// check and the inserts run under the issuing lock.
	if _, err := lockIssuing(tx, owner); err != nil {
		fail(tx, "lock", err)
		return
	}
	ps, err := unlinkedIncomingPayments(tx, owner)
	if err != nil {
		fail(tx, "payments", err)
		return
	}
	// A payment is linkable only while it is still a candidate: the owner's,
	// incoming, unlinked, and not left out by rule. Anything else — linked
	// meanwhile, recategorised, deleted, or someone else's — refuses the
	// whole add, so the dialog can re-read rather than half-save.
	candidates := map[uint]data_models.InvoicingPayment{}
	for _, p := range ps {
		if payerLeftOutReason(p) == "" {
			candidates[p.ID] = p
		}
	}
	for id := range seenPayment {
		if _, ok := candidates[id]; !ok {
			tx.Rollback()
			respondError(c, http.StatusConflict, "payer_stale",
				fmt.Sprintf("payment %d is no longer waiting for a client; reload the list", id))
			return
		}
	}
	clients, err := data_models.ListInvoicingClients(tx, owner)
	if err != nil {
		fail(tx, "clients", err)
		return
	}
	emailTaken := func(email string) bool {
		for _, cl := range clients {
			if strings.EqualFold(cl.PayPalEmail, email) {
				return true
			}
		}
		return false
	}
	ibanTaken := func(iban string) bool { return clientHasIBAN(clients, iban) }

	// Each row's PayPal email, when every payment in it carries the same
	// one, and the same for the N26 payer's IBAN (system_3 #11551).
	emails := make([]string, len(req.Payers))
	ibans := make([]string, len(req.Payers))
	for i, row := range req.Payers {
		for j, id := range row.PaymentIDs {
			e := payerEmail(candidates[id])
			if j == 0 {
				emails[i] = e
			} else if e != emails[i] {
				emails[i] = ""
				break
			}
		}
		for j, id := range row.PaymentIDs {
			v := candidates[id].SenderIBAN
			if j == 0 {
				ibans[i] = v
			} else if v != ibans[i] {
				ibans[i] = ""
				break
			}
		}
	}
	// Rows of one new name are one client (Decision 4, system_3 #12319):
	// the first row's key is its normalised name; a second_client row is a
	// group of its own.
	groupOf := make([]string, len(req.Payers))
	for i, row := range req.Payers {
		if row.NewClientName == "" {
			continue
		}
		if row.SecondClient {
			groupOf[i] = fmt.Sprintf("second:%d", i)
		} else {
			groupOf[i] = "name:" + normalisePayerName(row.NewClientName)
		}
	}
	// The book as it was read: a new name is refused against these clients
	// only, never against one this add has just made.
	bookLen := len(clients)

	added, linked := 0, 0
	var addedClients []data_models.InvoicingClient
	groupClient := map[string]int{} // group key -> index into clients
	for i, row := range req.Payers {
		email, iban := emails[i], ibans[i]
		var cl *data_models.InvoicingClient
		if k, ok := groupClient[groupOf[i]]; ok && row.NewClientName != "" {
			// A later row of a name this add already made: its payments go
			// to that client, whose fields were filled from every row of the
			// group when it was created.
			cl = &clients[k]
		} else if row.NewClientName != "" {
			for k := range clients[:bookLen] {
				if sameClientName(clients[k].Name, row.NewClientName) {
					tx.Rollback()
					c.JSON(http.StatusConflict, gin.H{
						"error":  ErrorDetail{Code: "client_exists", Message: fmt.Sprintf("payers[%d]: %s is already in your client book", i, clients[k].Name)},
						"client": clients[k],
						// The refused row, so the dialog can offer the client
						// at that row's field (system_3 #12360, ruling 8).
						"row": i,
					})
					return
				}
			}
			// The client's name is this, the group's first row's, as typed.
			nc := data_models.InvoicingClient{OwnerUserID: owner, Name: row.NewClientName}
			// The group's rows in order: the first fills each field, and a
			// later row fills only one still empty (system_3 #12319), as an
			// existing client takes a row's email only when it has none.
			for j := i; j < len(req.Payers); j++ {
				if groupOf[j] != groupOf[i] {
					continue
				}
				e, v := emails[j], ibans[j]
				// A new client from a PayPal row gets that sender's email, so
				// later PayPal imports link by themselves — unless another
				// client already answers to it, which would make the match
				// ambiguous.
				if nc.PayPalEmail == "" && e != "" && !emailTaken(e) {
					nc.PayPalEmail = e
				}
				// The same address is also the only contact detail the import
				// carries for this payer, so the new client's card shows it
				// (system_3 #11507). It is set on the client being created and
				// never on an existing one; an address the client form would
				// refuse is left out, so the card can still be saved later.
				if nc.Email == "" && e != "" && validOptionalEmail(e) {
					nc.Email = e
				}
				// A new client from an N26 row gets its payer's IBAN, so later
				// N26 imports link by themselves, under the PayPal email's
				// rule: never when another client already has it (#11551).
				if nc.IBAN == "" && v != "" && !ibanTaken(v) {
					nc.IBAN = v
				}
			}
			if err := tx.Create(&nc).Error; err != nil {
				fail(tx, "create client", err)
				return
			}
			if err := data_models.RecordInvoicingAuditEvent(tx, owner, invoicingActionCreate, invoicingEntityClient, nc.ID, auditDetails(gin.H{"after": clientAudit(nc), "iban_changed": nc.IBAN != "", "via": "payers"})); err != nil {
				fail(tx, "audit client", err)
				return
			}
			clients = append(clients, nc)
			addedClients = append(addedClients, nc)
			groupClient[groupOf[i]] = len(clients) - 1
			cl = &clients[len(clients)-1]
			added++
		} else {
			existing, err := data_models.GetInvoicingClient(tx, owner, *row.ClientID)
			if err != nil {
				fail(tx, "read client", err)
				return
			}
			if existing == nil {
				tx.Rollback()
				bad(fmt.Sprintf("payers[%d].client_id does not name a client", i))
				return
			}
			// An existing client gets the PayPal email only when its own is
			// empty and no other client answers to it (Decision 5), and the
			// N26 payer's IBAN under the same rule (system_3 #12232), so later
			// N26 payments from it link by themselves. Both land in one update
			// and one audit row, which records the IBAN only as iban_changed.
			before := *existing
			if email != "" && existing.PayPalEmail == "" && !emailTaken(email) {
				existing.PayPalEmail = email
			}
			if iban != "" && existing.IBAN == "" && !ibanTaken(iban) {
				existing.IBAN = iban
			}
			if existing.PayPalEmail != before.PayPalEmail || existing.IBAN != before.IBAN {
				if err := tx.Save(existing).Error; err != nil {
					fail(tx, "update client", err)
					return
				}
				if err := data_models.RecordInvoicingAuditEvent(tx, owner, invoicingActionUpdate, invoicingEntityClient, existing.ID, auditDetails(withVia(clientAuditChange(before, *existing), "payers"))); err != nil {
					fail(tx, "audit client update", err)
					return
				}
				for k := range clients {
					if clients[k].ID == existing.ID {
						clients[k].PayPalEmail = existing.PayPalEmail
						clients[k].IBAN = existing.IBAN
					}
				}
			}
			cl = existing
		}
		for _, id := range row.PaymentIDs {
			p := candidates[id]
			before := p.ClientID
			p.ClientID = &cl.ID
			// The client card holds the IBAN from here on, so the payment's
			// copy goes with the link (security C4, c75108).
			if err := tx.Model(&data_models.InvoicingPayment{}).Where("id = ? AND owner_user_id = ?", p.ID, owner).
				UpdateColumns(map[string]interface{}{"client_id": cl.ID, "sender_iban": ""}).Error; err != nil {
				fail(tx, "link payment", err)
				return
			}
			details := auditDetails(gin.H{
				"before": gin.H{"category": p.Category, "client_id": before},
				"after":  gin.H{"category": p.Category, "client_id": p.ClientID},
				"via":    "payers",
			})
			if err := data_models.RecordInvoicingAuditEvent(tx, owner, invoicingActionCategorise, invoicingEntityPayment, p.ID, details); err != nil {
				fail(tx, "audit payment", err)
				return
			}
			linked++
		}
	}
	if err := tx.Commit().Error; err != nil {
		log.Printf("Error committing payers add: %v", err)
		RespondWithError(c, http.StatusInternalServerError, "Error adding payers")
		return
	}
	if addedClients == nil {
		addedClients = []data_models.InvoicingClient{}
	}
	c.JSON(http.StatusOK, gin.H{"clients_added": added, "payments_linked": linked, "clients": addedClients})
}
