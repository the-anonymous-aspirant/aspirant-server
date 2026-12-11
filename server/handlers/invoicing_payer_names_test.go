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

// TestReadAlike_SharedTable runs system_3 #12393's "Read alike" list over
// testdata/name_read_alike_pairs.json, each pair both ways round.
// aspirant-client compares names by the same list (#12393-B1), and its copy
// of this table must stay equal to this one. Change both files together.
func TestReadAlike_SharedTable(t *testing.T) {
	raw, err := os.ReadFile("testdata/name_read_alike_pairs.json")
	if err != nil {
		t.Fatal(err)
	}
	var pairs []struct {
		A     string `json:"a"`
		B     string `json:"b"`
		State string `json:"state"`
		Why   string `json:"why"`
	}
	if err := json.Unmarshal(raw, &pairs); err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 34 {
		t.Fatalf("the table holds %d pairs, want 34", len(pairs))
	}
	for _, p := range pairs {
		if p.State != "alike" && p.State != "different" {
			t.Fatalf("pair %q, %q: state %q", p.A, p.B, p.State)
		}
		want := p.State == "alike"
		if got := readAlike(p.A, p.B); got != want {
			t.Errorf("readAlike(%q, %q) = %v, want %v (%s)", p.A, p.B, got, want, p.Why)
		}
		if got := readAlike(p.B, p.A); got != want {
			t.Errorf("readAlike(%q, %q) = %v, want %v (%s)", p.B, p.A, got, want, p.Why)
		}
	}
}

func TestReadAlikeForm(t *testing.T) {
	for in, want := range map[string]string{
		"  O’Neil–Rossi ": "O'Neil-Rossi",
		"Mara\t​ Esempio":      "Mara Esempio",
		"Renée":               "Renée",
		" ":                    "",
	} {
		if got := readAlikeForm(in); got != want {
			t.Errorf("readAlikeForm(%q) = %q, want %q", in, got, want)
		}
	}
}

// Ruling 5's steps 1 and 2 as #12393 ruling 4 amends them, on a book that
// holds more than one client the same as a name.
func TestSameClientByName(t *testing.T) {
	book := []data_models.InvoicingClient{
		{Name: "Anna-Lena Schmidt"}, {Name: "Anna Lena Schmidt"},
		{Name: "Mara Esempio"}, {Name: "Mara  Esempio"},
		{Name: "Galerie Nord"},
		{Name: "O'Neil"}, {Name: "O’Neil"},
		{Name: "Lia Beispiel"}, {Name: "Lia​ Beispiel"}, {Name: "lia beispiel"},
		{Name: "..."},
	}
	for i := range book {
		book[i].ID = uint(i + 1)
	}
	const asked = ^uint(0)
	for name, want := range map[string]uint{
		"Anna Lena Schmidt":    2,     // step 1: one reads alike
		"Anna-Lena Schmidt":    1,     // step 1
		"  Anna Lena  Schmidt": 2,     // spaces do not count as spelling
		"anna lena schmidt":    asked, // step 2: two the same, asked
		"Anna.Lena Schmidt":    asked, // step 2
		"Mara Esempio":         asked, // step 1: two read alike
		"mara esempio":         asked, // step 2: two the same (was #12360's step 3, the first)
		"MARA ESEMPIO":         asked,
		"O'Neil":               asked, // step 1: a difference ze cannot see never chooses
		"O’Neil":          asked,
		"ONeil":                asked, // step 2
		"Lia Beispiel":         asked, // step 1: two read alike; "lia beispiel" does not
		"lia beispiel":         10,    // step 1: capitals count, so one reads alike
		"LIA BEISPIEL":         asked, // step 2: two the same, and a namesake of one
		"...":                  11,    // step 1 only: it has no words form
		"GALERIE NORD":         5,     // step 2: one client the same
		"Galerie Süd":          0,     // none
		"":                     0,
	} {
		got, several := sameClientByName(name, book)
		switch {
		case want == asked && (got != nil || !several):
			t.Errorf("%q: got %+v several=%v, want asked", name, got, several)
		case want == 0 && (got != nil || several):
			t.Errorf("%q: got %+v several=%v, want none", name, got, several)
		case want != 0 && want != asked && (got == nil || got.ID != want || several):
			t.Errorf("%q: got %+v several=%v, want client %d", name, got, several, want)
		}
	}
}

// Step 2 takes, with each client the same as the text, its namesakes too:
// a namesake whose words form differs (a hidden character the words form
// keeps) still makes step 2 ask.
func TestSameClientByName_Step2TakesNamesakes(t *testing.T) {
	book := []data_models.InvoicingClient{{Name: "Mara Esempio"}, {Name: "Mara​Esempio"}, {Name: "MaraEsempio"}}
	for i := range book {
		book[i].ID = uint(i + 1)
	}
	// "mara esempio" is the same as client 1 only (client 2's words form
	// keeps the U+200B), and client 1 has no namesake: the match.
	if got, several := sameClientByName("mara esempio", book); got == nil || got.ID != 1 || several {
		t.Errorf("mara esempio: got %+v several=%v, want client 1", got, several)
	}
	// "maraesempio" is the same as client 3 only, whose namesake is client 2.
	if got, several := sameClientByName("maraesempio", book); got != nil || !several {
		t.Errorf("maraesempio: got %+v several=%v, want asked", got, several)
	}
}
