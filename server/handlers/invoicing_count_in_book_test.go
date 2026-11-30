package handlers

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"aspirant-online/server/data_models"

	"github.com/gin-gonic/gin"
)

// system_3 #12284 (review point 2): a category ze types into an expense can
// be ticked in the Book's current selection with "count_in_book": true. The
// expense, the category and the tick are one outcome, in one transaction. A
// preset is never changed; the selection reads "(changed)".

// quarterlySelected stores a preset "Quarterly" counting Travel, and selects
// it. Returns the preset's id.
func quarterlySelected(t *testing.T, r *gin.Engine) string {
	t.Helper()
	code, got, _, body := bookCall(t, r, "POST", "/invoicing/book/presets",
		`{"name":"Quarterly","income":["paid_work"],"expense_all":false,"expense":["travel"]}`)
	if code != http.StatusCreated {
		t.Fatalf("preset: %d %s", code, body)
	}
	id := got.Preset.ID
	if code, _, _, body := bookCall(t, r, "PUT", "/invoicing/book/selection",
		fmt.Sprintf(`{"income":["paid_work"],"expense_all":false,"expense":["travel"],"preset":%q}`, id)); code != http.StatusOK {
		t.Fatalf("select: %d %s", code, body)
	}
	return id
}

func selectionNow(t *testing.T, r *gin.Engine) bookResp {
	t.Helper()
	_, got, _, _ := bookCall(t, r, "GET", "/invoicing/book/selection", "")
	return got
}

func TestCountInBook_TicksTheNewCategoryWithTheExpense(t *testing.T) {
	db, r := newCategoryFixture(t)
	id := quarterlySelected(t, r)
	before := auditCount(t, db, "book_selection")

	catCreateExpense(t, r, `{"paid_on":"2026-07-14","amount_cents":700,"category":"Guitar strings","create_category":true,"count_in_book":true}`)

	got := selectionNow(t, r)
	if strings.Join(got.Selection.Expense, ",") != "Guitar strings,travel" {
		t.Errorf("the typed category is ticked beside Travel: %+v", got.Selection.Expense)
	}
	if got.Selection.Preset != id || !got.Selection.Changed {
		t.Errorf("the selection still names Quarterly and reads changed: %+v", got.Selection)
	}
	for _, p := range got.Presets {
		if p.ID == id && strings.Join(p.Expense, ",") != "travel" {
			t.Errorf("the preset itself is not changed: %+v", p)
		}
	}
	if after := auditCount(t, db, "book_selection"); after != before+1 {
		t.Errorf("one audit row for the tick: %d -> %d", before, after)
	}

	// Typed again, already ticked: nothing more to write.
	catCreateExpense(t, r, `{"paid_on":"2026-07-15","amount_cents":800,"category":"guitar STRINGS","create_category":true,"count_in_book":true}`)
	if after := auditCount(t, db, "book_selection"); after != before+1 {
		t.Errorf("an already ticked name writes no second row: %d -> %d", before, after)
	}
}

func TestCountInBook_UntickedLeavesTheSelection(t *testing.T) {
	db, r := newCategoryFixture(t)
	quarterlySelected(t, r)
	before := auditCount(t, db, "book_selection")
	catCreateExpense(t, r, `{"paid_on":"2026-07-14","amount_cents":700,"category":"Guitar strings","create_category":true}`)
	catCreateExpense(t, r, `{"paid_on":"2026-07-14","amount_cents":900,"category":"Strings two","create_category":true,"count_in_book":false}`)
	if got := selectionNow(t, r); strings.Join(got.Selection.Expense, ",") != "travel" || got.Selection.Changed {
		t.Errorf("without the tick the stored rule holds: %+v", got.Selection)
	}
	if after := auditCount(t, db, "book_selection"); after != before {
		t.Errorf("no selection write: %d -> %d", before, after)
	}
}

func TestCountInBook_WorkOnlyAlreadyCountsIt(t *testing.T) {
	db, r := newCategoryFixture(t)
	catCreateExpense(t, r, `{"paid_on":"2026-07-14","amount_cents":700,"category":"Guitar strings","create_category":true,"count_in_book":true}`)
	if s, _ := data_models.GetInvoicingBookSelection(db, expenseFixtureUser); s != nil {
		t.Errorf("no selection stored: Work only counts every expense already: %+v", s)
	}
	// Work only stored as it is: still nothing to tick.
	bookCall(t, r, "PUT", "/invoicing/book/selection", `{"income":["paid_work"],"expense_all":true,"expense":[],"preset":"work_only"}`)
	catCreateExpense(t, r, `{"paid_on":"2026-07-14","amount_cents":800,"category":"Strings two","create_category":true,"count_in_book":true}`)
	if got := selectionNow(t, r); !got.Selection.ExpenseAll || len(got.Selection.Expense) != 0 || got.Selection.Changed {
		t.Errorf("Work only is left as it is: %+v", got.Selection)
	}
}

func TestCountInBook_OneOutcome(t *testing.T) {
	db, r := newCategoryFixture(t)
	quarterlySelected(t, r)
	before := auditCount(t, db, "book_selection")
	cats := catCount(t, db, &data_models.InvoicingExpenseCategory{})
	expenses := catCount(t, db, &data_models.InvoicingExpense{})

	// Refused after the tick (an unknown client): neither the expense, nor
	// the category, nor the tick is kept.
	if code, _, body := createExpense(t, r, `{"paid_on":"2026-07-14","amount_cents":300,"category":"Brand new","create_category":true,"count_in_book":true,"client_id":999}`); code != http.StatusBadRequest || !strings.Contains(body, "client_id") {
		t.Fatalf("unknown client: %d %s", code, body)
	}
	// Private never counts, typed or not.
	w := invoicingDo(r, "POST", "/invoicing/expenses/manual", `{"paid_on":"2026-07-14","amount_cents":300,"category":"private","create_category":true,"count_in_book":true}`)
	if e := errOf(t, w.Body.Bytes()); w.Code != http.StatusBadRequest || e.Error.Code != "invalid_choice" || !strings.Contains(w.Body.String(), `"field":"count_in_book"`) {
		t.Errorf("Private: %d %s", w.Code, w.Body.String())
	}
	// The flag goes only with a typed category, and only as true or false.
	for _, b := range []string{
		`{"paid_on":"2026-07-14","amount_cents":300,"category":"travel","count_in_book":true}`,
		`{"paid_on":"2026-07-14","amount_cents":300,"category":"X","create_category":true,"count_in_book":"yes"}`,
	} {
		if w := invoicingDo(r, "POST", "/invoicing/expenses/manual", b); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "count_in_book") {
			t.Errorf("%s: %d %s", b, w.Code, w.Body.String())
		}
	}

	if got := selectionNow(t, r); strings.Join(got.Selection.Expense, ",") != "travel" {
		t.Errorf("no refused tick is kept: %+v", got.Selection)
	}
	if after := auditCount(t, db, "book_selection"); after != before {
		t.Errorf("refusals wrote %d selection rows", after-before)
	}
	if n := catCount(t, db, &data_models.InvoicingExpenseCategory{}); n != cats {
		t.Errorf("refusals left %d categories behind", n-cats)
	}
	if n := catCount(t, db, &data_models.InvoicingExpense{}); n != expenses {
		t.Errorf("refusals stored %d expenses", n-expenses)
	}
}

func TestCountInBook_OnAnEdit(t *testing.T) {
	_, r := newCategoryFixture(t)
	quarterlySelected(t, r)
	e := catCreateExpense(t, r, `{"paid_on":"2026-07-14","amount_cents":700,"category":"travel"}`)
	if code, body := catPatchExpense(r, e.ID, `{"category":"Guitar strings","create_category":true,"count_in_book":true}`); code != http.StatusOK {
		t.Fatalf("edit: %d %s", code, body)
	}
	if got := selectionNow(t, r); strings.Join(got.Selection.Expense, ",") != "Guitar strings,travel" || !got.Selection.Changed {
		t.Errorf("an edit ticks it the same way: %+v", got.Selection)
	}
	// Refused later in the same edit (keys run in order, and client_id
	// comes after category): the tick goes with it.
	if code, body := catPatchExpense(r, e.ID, `{"category":"Another one","create_category":true,"count_in_book":true,"client_id":999}`); code != http.StatusBadRequest || !strings.Contains(body, "client_id") {
		t.Fatalf("refused edit: %d %s", code, body)
	}
	if got := selectionNow(t, r); strings.Contains(strings.Join(got.Selection.Expense, ","), "Another one") {
		t.Errorf("a refused edit keeps no tick: %+v", got.Selection)
	}
	if code, body := catPatchExpense(r, e.ID, `{"note":"x","count_in_book":true}`); code != http.StatusBadRequest || !strings.Contains(body, "count_in_book") {
		t.Errorf("without a typed category: %d %s", code, body)
	}
}
