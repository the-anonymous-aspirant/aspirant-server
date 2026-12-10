package handlers

import (
	"encoding/json"
	"os"
	"testing"

	"aspirant-online/server/data_models"
)

// Design §3.142 Decision 4 (system_3 #10539), amended by #12360 ruling 1:
// "the same" is equality of the words forms. Accents (U+0300 to U+036F
// only) and case folded, the apostrophes taken out, a full stop, a comma
// and a hyphen read as a space, spaces collapsed.
func TestNormalisePayerName(t *testing.T) {
	for in, want := range map[string]string{
		"Mara Esempio":        "mara esempio",
		"MARA ESEMPIO":        "mara esempio",
		"  mara   esempio. ":  "mara esempio",
		"Mára Ésempio":        "mara esempio",
		"Esempio-Rossi, Mara": "esempio rossi mara",
		"O'Neill":             "oneill",
		"O´Neil":              "oneil",
		"Max’s Bar":           "maxs bar",
		"Jo\u2011Jo":          "jo jo",
		"Anna–Lena":           "anna lena",
		"A.B. Co":             "a b co",
		"Zoë Çelik":           "zoe celik",
		"Rene\u0301e":         "renee",
		"‘":                   "",
		"":                    "",
		"  ":                  "",
	} {
		if got := normalisePayerName(in); got != want {
			t.Errorf("normalisePayerName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSameClientName(t *testing.T) {
	same := [][2]string{
		{"Mara Esempio", "MARA ESEMPIO"},
		{"Mara Esempio", "mara esempio."},
		{"Mara Esempio", "Mára  Esempio"},
		{"Galerie Nord", "galerie-nord"},
	}
	for _, p := range same {
		if !sameClientName(p[0], p[1]) {
			t.Errorf("%q and %q should be the same client", p[0], p[1])
		}
	}
	// Decision 4's "close" pairs are not "the same": they stop for zir
	// choice in the form (#10539-B1) rather than linking silently.
	notSame := [][2]string{
		{"Mara Esempio", "Mara Rossi"},
		{"Mara Esempio", "Mara E."},
		{"Mara Esempio", "Esempio Mara"},
		{"Mara Esempio", "Mara Esmepio"},
		{"", ""},
		{"Mara Esempio", ""},
	}
	for _, p := range notSame {
		if sameClientName(p[0], p[1]) {
			t.Errorf("%q and %q should not be the same client", p[0], p[1])
		}
	}
}

// TestPayerMatchPairs_SharedTable runs system_3 #12360's acceptance table
// (ruling 10). testdata/payer_match_pairs.json is a copy of aspirant-client's
// tests/e2e/fixtures/payer_match_pairs.json, whose spec asserts each pair's
// state both ways round; the server has no "close", so here a pair ruled
// "the same" must be the same and every other pair must not be. Change both
// files together.
func TestPayerMatchPairs_SharedTable(t *testing.T) {
	raw, err := os.ReadFile("testdata/payer_match_pairs.json")
	if err != nil {
		t.Fatal(err)
	}
	var pairs []struct {
		A     string `json:"a"`
		B     string `json:"b"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(raw, &pairs); err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 67 {
		t.Fatalf("the table holds %d pairs, want 67", len(pairs))
	}
	for _, p := range pairs {
		want := p.State == "same"
		if got := sameClientName(p.A, p.B); got != want {
			t.Errorf("sameClientName(%q, %q) = %v, ruled %q", p.A, p.B, got, p.State)
		}
		if got := sameClientName(p.B, p.A); got != want {
			t.Errorf("sameClientName(%q, %q) = %v, ruled %q", p.B, p.A, got, p.State)
		}
	}
}

// Marks that are letters in another script are kept: only U+0300 to U+036F
// is taken out (#12360 ruling 1). Today's category Mn made these the same.
func TestSameClientName_KeepsMarksOfOtherScripts(t *testing.T) {
	if sameClientName("タカダ", "タカタ") {
		t.Error("タカダ and タカタ must not be the same")
	}
}

// Ruling 5's three steps, on a book that holds more than one client the
// same as a name.
func TestSameClientByName(t *testing.T) {
	book := []data_models.InvoicingClient{
		{Name: "Anna-Lena Schmidt"}, {Name: "Anna Lena Schmidt"},
		{Name: "Mara Esempio"}, {Name: "Mara Esempio"},
		{Name: "Galerie Nord"},
	}
	book[0].ID, book[1].ID, book[2].ID, book[3].ID, book[4].ID = 1, 2, 3, 4, 5
	for name, want := range map[string]uint{
		"Anna Lena Schmidt":    2, // step 1: letter for letter
		"Anna-Lena Schmidt":    1,
		"  Anna Lena  Schmidt": 2, // spaces do not count as spelling
		"anna lena schmidt":    0, // step 2: two spellings, asked
		"Anna.Lena Schmidt":    0,
		"mara esempio":         3, // step 3: spelled alike, the first
		"GALERIE NORD":         5, // one client the same
		"Galerie Süd":          0, // none
	} {
		got := sameClientByName(name, book)
		switch {
		case want == 0 && got != nil:
			t.Errorf("%q: got client %d, want none", name, got.ID)
		case want != 0 && (got == nil || got.ID != want):
			t.Errorf("%q: got %+v, want client %d", name, got, want)
		}
	}
}
