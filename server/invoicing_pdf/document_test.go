package invoicing_pdf

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"aspirant-online/server/data_models"
)

// #8367-C1: the printed content. The legal sentences are compared byte for
// byte with the spec (c51399, §4.5), placeholders filled.

func day(y, m, d int) *time.Time {
	t := time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	return &t
}

func issuedInput(klein bool) Input {
	num, n := "2026-001", 1
	return Input{
		Profile: data_models.InvoicingProfile{
			FullName: "Flower Example", Address: "Beispielstraße 1\n10117 Berlin",
			Steuernummer: "12/345/67890", Email: "flower@example.test", IsKleinunternehmer: klein,
			InvoiceNumberPrefix: "2026",
		},
		Client: data_models.InvoicingClient{Name: "Łukasz Müller GmbH", Address: "Nordweg 2\n13353 Berlin"},
		Invoice: data_models.InvoicingInvoice{
			ID: 1, Status: "issued", Number: &n, InvoiceNumber: &num, Currency: "EUR",
			IssueDate: day(2026, 10, 21), ServiceDateFrom: day(2026, 7, 14), ServiceDateTo: day(2026, 7, 14),
			VatRateBP: 1900, NetCents: 123456, VatCents: 23457, TotalCents: 146913,
		},
		Items: []data_models.InvoicingLineItem{
			{Position: 1, Description: "Wandbild „Sommer“", QuantityMilli: 2500, UnitPriceCents: 1999, LineTotalCents: 4998},
		},
		Payments: []data_models.InvoicingPayment{
			{Source: "paypal", TransactionID: "1AA11111AA1111111", PaidOn: time.Date(2026, 7, 14, 0, 0, 0, 0, time.UTC)},
		},
	}
}

func notes(d Document) string { return strings.Join(d.Notes, "\n") }

func TestBuild_KleinunternehmerinCarriesEveryParagraph14Field(t *testing.T) {
	in := issuedInput(true)
	in.Invoice.TotalCents = 4998
	d, err := Build(in)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if d.Title != "Rechnung" {
		t.Errorf("title %q", d.Title)
	}
	wantIssuer := []string{"Flower Example", "Beispielstraße 1", "10117 Berlin", "Steuernummer: 12/345/67890", "flower@example.test"}
	if strings.Join(d.Issuer, "|") != strings.Join(wantIssuer, "|") {
		t.Errorf("issuer: %q", d.Issuer)
	}
	if strings.Join(d.Recipient, "|") != "Łukasz Müller GmbH|Nordweg 2|13353 Berlin" {
		t.Errorf("recipient (names print exactly, beyond Latin-1 too): %q", d.Recipient)
	}
	wantMeta := []Field{{"Rechnungsnummer", "2026-001"}, {"Rechnungsdatum", "21.10.2026"}, {"Leistungsdatum", "14.07.2026"}}
	for i, f := range wantMeta {
		if i >= len(d.Meta) || d.Meta[i] != f {
			t.Errorf("meta[%d]: got %+v, want %+v", i, d.Meta, f)
		}
	}
	if len(d.Items) != 1 || d.Items[0] != (ItemRow{"1", "Wandbild „Sommer“", "2,5", "19,99 €", "49,98 €"}) {
		t.Errorf("items: %+v", d.Items)
	}
	if len(d.Totals) != 1 || d.Totals[0] != (Field{"Gesamtbetrag", "49,98 €"}) {
		t.Errorf("totals without VAT rows: %+v", d.Totals)
	}
	want := []string{
		"Es gilt die Steuerbefreiung für Kleinunternehmer gemäß § 19 UStG.",
		"Zahlung erhalten am 14.07.2026 per PayPal (Transaktions-ID: 1AA11111AA1111111)",
	}
	if strings.Join(d.Notes, "\n") != strings.Join(want, "\n") {
		t.Errorf("legal text differs from the spec:\n got: %q\nwant: %q", d.Notes, want)
	}
}

// system_3 #9967: the optional issuer phone prints under the email, and only
// when set (the test above pins the block without it).
func TestBuild_PhonePrintsUnderTheEmailOnlyWhenSet(t *testing.T) {
	in := issuedInput(true)
	in.Profile.Phone = "+49 30 1234567"
	d, err := Build(in)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	want := []string{"Flower Example", "Beispielstraße 1", "10117 Berlin", "Steuernummer: 12/345/67890", "flower@example.test", "Tel.: +49 30 1234567"}
	if strings.Join(d.Issuer, "|") != strings.Join(want, "|") {
		t.Errorf("issuer with a phone: %q", d.Issuer)
	}
	in.Profile.Phone = ""
	d, _ = Build(in)
	for _, line := range d.Issuer {
		if strings.HasPrefix(line, "Tel.") {
			t.Errorf("an empty phone printed a line: %q", d.Issuer)
		}
	}
}

func TestBuild_RegularVatShowsNetRateVatGrossAndNoParagraph19(t *testing.T) {
	d, err := Build(issuedInput(false))
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	want := []Field{
		{"Nettobetrag", "1.234,56 €"},
		{"Umsatzsteuer 19 %", "234,57 €"},
		{"Gesamtbetrag (brutto)", "1.469,13 €"},
	}
	if len(d.Totals) != 3 {
		t.Fatalf("totals: %+v", d.Totals)
	}
	for i := range want {
		if d.Totals[i] != want[i] {
			t.Errorf("totals[%d]: got %+v, want %+v", i, d.Totals[i], want[i])
		}
	}
	if strings.Contains(notes(d), "§ 19") {
		t.Errorf("a VAT-charging invoice must not carry the § 19 line")
	}
}

// system_3 #12261: an invoice that charges VAT is priced from what was
// received, so its lines are gross; a Kleinunternehmerin's carry no VAT.
func TestBuild_VatMarksTheLinesGross(t *testing.T) {
	for _, klein := range []bool{false, true} {
		d, err := Build(issuedInput(klein))
		if err != nil {
			t.Fatalf("build: %v", err)
		}
		if d.GrossItems != !klein {
			t.Errorf("klein=%v: GrossItems=%v", klein, d.GrossItems)
		}
	}
}

func TestBuild_ServicePeriodAndSeveralPayments(t *testing.T) {
	in := issuedInput(true)
	in.Invoice.ServiceDateTo = day(2026, 8, 3)
	in.Payments = append(in.Payments, data_models.InvoicingPayment{Source: "stripe", TransactionID: "ch_123", PaidOn: time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC)})
	d, err := Build(in)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if d.Meta[2] != (Field{"Leistungszeitraum", "14.07.2026 – 03.08.2026"}) {
		t.Errorf("period: %+v", d.Meta[2])
	}
	if !strings.Contains(notes(d), "Zahlung erhalten am 03.08.2026 per Stripe (Transaktions-ID: ch_123)") {
		t.Errorf("one confirmation per payment: %q", d.Notes)
	}
}

func TestBuild_RefusesAnUnissuedInvoice(t *testing.T) {
	in := issuedInput(true)
	in.Invoice.InvoiceNumber, in.Invoice.IssueDate = nil, nil
	if _, err := Build(in); err == nil {
		t.Fatal("built a document for a draft")
	}
}

func TestFormatters(t *testing.T) {
	money := map[int64]string{0: "0,00 €", 5: "0,05 €", 123456: "1.234,56 €", 100000000: "1.000.000,00 €", -1050: "-10,50 €"}
	for in, want := range money {
		if got := FormatEuro(in, "EUR"); got != want {
			t.Errorf("FormatEuro(%d) = %q, want %q", in, got, want)
		}
	}
	if got := FormatEuro(500, "USD"); got != "5,00 USD" {
		t.Errorf("non-EUR: %q", got)
	}
	qty := map[int64]string{1000: "1", 2500: "2,5", 1250: "1,25", 500: "0,5", 12000: "12"}
	for in, want := range qty {
		if got := formatDecimalMilli(in); got != want {
			t.Errorf("formatDecimalMilli(%d) = %q, want %q", in, got, want)
		}
	}
	for bp, want := range map[int]string{1900: "19 %", 700: "7 %", 1950: "19,5 %"} {
		if got := FormatVatRate(bp); got != want {
			t.Errorf("FormatVatRate(%d) = %q, want %q", bp, got, want)
		}
	}
}

// #8409: a hand-entered payment prints its method in German, and its own
// reference; without a reference the sentence ends at the method. Its
// internal id is never printed.
func TestBuild_ManualPaymentLines(t *testing.T) {
	in := issuedInput(true)
	in.Payments = []data_models.InvoicingPayment{
		{Source: "manual", Entry: "manual", TransactionID: "M-0011223344556677", Method: "bank_transfer", Reference: "RE-2026-17", PaidOn: time.Date(2026, 7, 14, 0, 0, 0, 0, time.UTC)},
		{Source: "manual", Entry: "manual", TransactionID: "M-8899aabbccddeeff", Method: "cash", PaidOn: time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)},
	}
	d, err := Build(in)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	got := notes(d)
	for _, want := range []string{
		"Zahlung erhalten am 14.07.2026 per Banküberweisung (Transaktions-ID: RE-2026-17)",
		"Zahlung erhalten am 20.07.2026 in bar\n",
	} {
		if !strings.Contains(got+"\n", want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
	if strings.Contains(got, "M-") || strings.Contains(got, "in bar (") {
		t.Errorf("internal id or an empty reference printed: %q", got)
	}
}

// #9835: a Kleinbetragsrechnung (§33 UStDV, up to 250 EUR gross) may go to a
// client with no address. The recipient block is then the name alone, and
// the service date is still printed: § 14 UStG requires it on every invoice.
func TestBuild_NoClientAddressPrintsNameOnlyAndTheServiceDate(t *testing.T) {
	in := issuedInput(true)
	in.Client.Address = ""
	in.Invoice.TotalCents = 4998
	d, err := Build(in)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if strings.Join(d.Recipient, "|") != "Łukasz Müller GmbH" {
		t.Errorf("recipient without an address: %q", d.Recipient)
	}
	if len(d.Meta) != 3 || d.Meta[2] != (Field{"Leistungsdatum", "14.07.2026"}) {
		t.Errorf("service date must print without an address: %+v", d.Meta)
	}
	if _, err := Render(d); err != nil {
		t.Errorf("render without an address: %v", err)
	}
}

// system_3 #9971: the issuer's and the client's contact links, and the
// client's phone, are never printed, even when the builder is handed them.
func TestBuild_ContactLinksAndClientPhoneNeverPrint(t *testing.T) {
	in := issuedInput(true)
	in.Profile.InstagramURL = "https://www.instagram.com/flower.studio/"
	in.Profile.TelegramURL = "https://t.me/flower_studio"
	in.Client.Phone = "+49 151 99887766"
	in.Client.InstagramURL = "https://www.instagram.com/galerie.nord/"
	in.Client.TelegramURL = "https://t.me/galerie_nord"
	d, err := Build(in)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	all := fmt.Sprintf("%+v", d)
	for _, m := range []string{"instagram", "t.me", "99887766", "flower_studio", "galerie_nord"} {
		if strings.Contains(all, m) {
			t.Errorf("document carries %q: %s", m, all)
		}
	}
}

// system_3 #12257: an N26 payment prints how it was paid ("per
// Banküberweisung") and never an id the server derived for the row. An N26
// transfer confirmation's operation id is the bank's own and prints; PayPal
// and a hand entry print as before; a source with no known method ends the
// line at the date.
func TestBuild_N26PaymentPrintsBankTransferAndNoDerivedID(t *testing.T) {
	on := func(d int) time.Time { return time.Date(2026, 10, d, 0, 0, 0, 0, time.UTC) }
	in := issuedInput(true)
	in.Payments = []data_models.InvoicingPayment{
		{Source: "n26", Entry: data_models.PaymentEntryImport, TransactionID: "csv-f00dfeedcafe0123456789ab", PaidOn: on(1)},
		{Source: "n26", Entry: data_models.PaymentEntryImport, TransactionID: "stmt-0123456789abcdef01234567", PaidOn: on(2)},
		{Source: "n26", Entry: data_models.PaymentEntryImport, TransactionID: "a1b2c3d4-0000-4000-8000-000000000001", PaidOn: on(3)},
		{Source: "paypal", Entry: data_models.PaymentEntryImport, TransactionID: "1AA11111AA1111111", PaidOn: on(4)},
		{Source: "manual", Entry: data_models.PaymentEntryManual, TransactionID: "M-0000000000000001", Method: "bank_transfer", Reference: "RE-2026-17", PaidOn: on(5)},
		{Source: "manual", Entry: data_models.PaymentEntryManual, TransactionID: "M-0000000000000002", Method: "cash", PaidOn: on(6)},
		{Source: "invented-bank", Entry: data_models.PaymentEntryImport, TransactionID: "X-1", PaidOn: on(7)},
	}
	d, err := Build(in)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	want := []string{
		"Es gilt die Steuerbefreiung für Kleinunternehmer gemäß § 19 UStG.",
		"Zahlung erhalten am 01.10.2026 per Banküberweisung",
		"Zahlung erhalten am 02.10.2026 per Banküberweisung",
		"Zahlung erhalten am 03.10.2026 per Banküberweisung (Transaktions-ID: a1b2c3d4-0000-4000-8000-000000000001)",
		"Zahlung erhalten am 04.10.2026 per PayPal (Transaktions-ID: 1AA11111AA1111111)",
		"Zahlung erhalten am 05.10.2026 per Banküberweisung (Transaktions-ID: RE-2026-17)",
		"Zahlung erhalten am 06.10.2026 in bar",
		"Zahlung erhalten am 07.10.2026",
	}
	if notes(d) != strings.Join(want, "\n") {
		t.Errorf("payment lines:\n got: %q\nwant: %q", d.Notes, want)
	}
	for _, bad := range []string{"csv-", "stmt-", "M-000", "per n26", "invented-bank"} {
		if strings.Contains(notes(d), bad) {
			t.Errorf("the notes print %q: %q", bad, d.Notes)
		}
	}
}

// system_3 #12414 (§3.178): cash reads "in bar", Other prints no method word,
// and each keeps its reference when it has one. Bank transfer, PayPal and
// Stripe print as before. "per Bar" and "per Sonstige" are never printed.
func TestBuild_EveryMethodWithAndWithoutAReference(t *testing.T) {
	on := func(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC) }
	manual := func(d int, method, ref string) data_models.InvoicingPayment {
		return data_models.InvoicingPayment{Source: "manual", Entry: data_models.PaymentEntryManual,
			TransactionID: fmt.Sprintf("M-%016d", d), Method: method, Reference: ref, PaidOn: on(d)}
	}
	in := issuedInput(true)
	in.Payments = []data_models.InvoicingPayment{
		manual(1, "bank_transfer", "RE-1"), manual(2, "bank_transfer", ""),
		manual(3, "paypal", "PP-1"), manual(4, "paypal", ""),
		manual(5, "stripe", "ch_1"), manual(6, "stripe", ""),
		manual(7, "cash", "Q-7"), manual(8, "cash", ""),
		manual(9, "other", "TX-9"), manual(10, "other", ""),
	}
	d, err := Build(in)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	want := []string{
		"Es gilt die Steuerbefreiung für Kleinunternehmer gemäß § 19 UStG.",
		"Zahlung erhalten am 01.11.2026 per Banküberweisung (Transaktions-ID: RE-1)",
		"Zahlung erhalten am 02.11.2026 per Banküberweisung",
		"Zahlung erhalten am 03.11.2026 per PayPal (Transaktions-ID: PP-1)",
		"Zahlung erhalten am 04.11.2026 per PayPal",
		"Zahlung erhalten am 05.11.2026 per Stripe (Transaktions-ID: ch_1)",
		"Zahlung erhalten am 06.11.2026 per Stripe",
		"Zahlung erhalten am 07.11.2026 in bar (Transaktions-ID: Q-7)",
		"Zahlung erhalten am 08.11.2026 in bar",
		"Zahlung erhalten am 09.11.2026 (Transaktions-ID: TX-9)",
		"Zahlung erhalten am 10.11.2026",
	}
	if notes(d) != strings.Join(want, "\n") {
		t.Errorf("payment lines:\n got: %q\nwant: %q", d.Notes, want)
	}
	for _, bad := range []string{"per Bar", "per Sonstige", "M-0"} {
		if strings.Contains(notes(d), bad) {
			t.Errorf("the notes print %q: %q", bad, d.Notes)
		}
	}
}
