// Package invoicing_pdf renders the invoicing app's German invoices
// (system_3 #8367-C1). Document builds the content from an issued invoice's
// snapshot; Render lays it out on A4.
//
// The legal sentences are copied byte for byte from the spec (c51399 on
// #4383, §4.5) and must not be reworded or extended: whether they suffice is
// the lawyer review on the operator checklist (#8368), not a code decision.
package invoicing_pdf

import (
	"fmt"
	"strings"
	"time"

	"aspirant-online/server/data_models"
)

// Legal text. The %s slots are the spec's [Datum]/[PayPal/Stripe]/… and
// [Ausstellungsdatum] placeholders.
const (
	TitleRechnung = "Rechnung"
	// Names the § 19 exemption per § 34a Satz 1 Nr. 5 UStDV (in force since
	// 2026-01-01), which asks the invoice to state that the Kleinunternehmer
	// exemption applies, not merely that no VAT is charged — the spec's own
	// pre-2025 wording (system_3 #9879, operator confirmed on #9656 c61387,
	// pending the lawyer's review of the sample invoice).
	Paragraph19UStGLine = "Es gilt die Steuerbefreiung für Kleinunternehmer gemäß § 19 UStG."
	paymentReceivedLine = "Zahlung erhalten am %s per %s (Transaktions-ID: %s)"
	// A hand-entered payment without a reference ends at the method
	// (system_3 #8409): the parenthesis is printed only for a real id.
	paymentReceivedLineNoReference = "Zahlung erhalten am %s per %s"
	// A payment whose method is not known ends at the date (system_3
	// #12257): a source name is never printed as a method.
	paymentReceivedLineNoMethod = "Zahlung erhalten am %s"
	// A cash payment reads "in bar", not "per Bar"; a payment of method
	// Other prints no method word, with its reference when it has one
	// (system_3 #12414, §3.178). Only invoices issued after that build print
	// these: a stored PDF is never drawn again.
	paymentReceivedLineCash = "Zahlung erhalten am %s in bar"
	paymentReferenceSuffix  = " (Transaktions-ID: %s)"
)

// Field labels. These name the §14 UStG fields; they carry no legal claim.
const (
	labelSteuernummer      = "Steuernummer"
	labelTelefon           = "Tel."
	labelRechnungsnummer   = "Rechnungsnummer"
	labelRechnungsdatum    = "Rechnungsdatum"
	labelLeistungsdatum    = "Leistungsdatum"
	labelLeistungszeitraum = "Leistungszeitraum"
	labelNetto             = "Nettobetrag"
	labelUmsatzsteuer      = "Umsatzsteuer"
	labelBrutto            = "Gesamtbetrag (brutto)"
	labelGesamt            = "Gesamtbetrag"
)

// ItemHeaders are the line-item table's column headings.
var ItemHeaders = [5]string{"Pos.", "Beschreibung", "Menge", "Einzelpreis", "Gesamt"}

// ItemHeaderGross is printed under "Einzelpreis" and "Gesamt" when the lines
// are what was received, VAT included: an invoice that charges VAT is priced
// from the gross (system_3 #12261).
const ItemHeaderGross = "(brutto)"

// Field is a label with its value.
type Field struct {
	Label string
	Value string
}

// ItemRow is one formatted line item.
type ItemRow struct {
	Pos, Description, Quantity, UnitPrice, Total string
}

// Document is everything printed on the invoice, in reading order.
type Document struct {
	Issuer    []string // name, address lines, Steuernummer, email
	Recipient []string // client name and address lines
	Title     string
	Meta      []Field // number, issue date, service date or period
	Items     []ItemRow
	// GrossItems marks the prices as including VAT: the item table heads its
	// price and total columns with a second line, ItemHeaderGross
	// (system_3 #12261).
	GrossItems bool
	Totals     []Field
	Notes      []string // § 19 line, payment confirmations, retroactive note
	Logo       *Logo    // the issuer's logo, top right; nil prints none
}

// Input is an issued invoice with the snapshots frozen at issue.
type Input struct {
	Profile  data_models.InvoicingProfile
	Client   data_models.InvoicingClient
	Invoice  data_models.InvoicingInvoice
	Items    []data_models.InvoicingLineItem
	Payments []data_models.InvoicingPayment
	Logo     *Logo // the logo set at issue, if any (system_3 #9858)
}

// FormatDate prints a date the German way: 21.10.2026.
func FormatDate(t time.Time) string {
	return t.Format("02.01.2006")
}

// FormatEuro prints cents as German money: 1.234,56 €.
func FormatEuro(cents int64, currency string) string {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	whole := fmt.Sprint(cents / 100)
	var grouped []string
	for len(whole) > 3 {
		grouped = append([]string{whole[len(whole)-3:]}, grouped...)
		whole = whole[:len(whole)-3]
	}
	grouped = append([]string{whole}, grouped...)
	symbol := currency
	if currency == "" || currency == "EUR" {
		symbol = "€"
	}
	return fmt.Sprintf("%s%s,%02d %s", sign, strings.Join(grouped, "."), cents%100, symbol)
}

// formatDecimalMilli prints a value stored in thousandths with a German
// decimal comma and no trailing zeros: 1000 → "1", 2500 → "2,5".
func formatDecimalMilli(v int64) string {
	s := fmt.Sprintf("%d,%03d", v/1000, v%1000)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ",")
}

// FormatVatRate prints basis points as a percentage: 1900 → "19 %".
func FormatVatRate(bp int) string {
	return formatDecimalMilli(int64(bp)*10) + " %"
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// Build turns an issued invoice into the printed document. It fails on an
// invoice that has not been issued: there is no number or issue date to
// print, and an unissued PDF is not something this app produces.
func Build(in Input) (Document, error) {
	inv := in.Invoice
	if inv.InvoiceNumber == nil || inv.IssueDate == nil || inv.ServiceDateFrom == nil {
		return Document{}, fmt.Errorf("invoice %d is not issued", inv.ID)
	}
	issueDate := FormatDate(*inv.IssueDate)

	doc := Document{Title: TitleRechnung, Logo: in.Logo}
	doc.Issuer = append([]string{in.Profile.FullName}, nonEmptyLines(in.Profile.Address)...)
	doc.Issuer = append(doc.Issuer, labelSteuernummer+": "+in.Profile.Steuernummer)
	if in.Profile.Email != "" {
		doc.Issuer = append(doc.Issuer, in.Profile.Email)
	}
	// Optional, and printed only when set (system_3 #9967).
	if in.Profile.Phone != "" {
		doc.Issuer = append(doc.Issuer, labelTelefon+": "+in.Profile.Phone)
	}
	doc.Recipient = append([]string{in.Client.Name}, nonEmptyLines(in.Client.Address)...)

	doc.Meta = []Field{
		{labelRechnungsnummer, *inv.InvoiceNumber},
		{labelRechnungsdatum, issueDate},
	}
	from := *inv.ServiceDateFrom
	if inv.ServiceDateTo == nil || inv.ServiceDateTo.Equal(from) {
		doc.Meta = append(doc.Meta, Field{labelLeistungsdatum, FormatDate(from)})
	} else {
		doc.Meta = append(doc.Meta, Field{labelLeistungszeitraum, FormatDate(from) + " – " + FormatDate(*inv.ServiceDateTo)})
	}

	for i, it := range in.Items {
		doc.Items = append(doc.Items, ItemRow{
			Pos:         fmt.Sprint(i + 1),
			Description: it.Description,
			Quantity:    formatDecimalMilli(it.QuantityMilli),
			UnitPrice:   FormatEuro(it.UnitPriceCents, inv.Currency),
			Total:       FormatEuro(it.LineTotalCents, inv.Currency),
		})
	}

	if in.Profile.IsKleinunternehmer {
		doc.Totals = []Field{{labelGesamt, FormatEuro(inv.TotalCents, inv.Currency)}}
		doc.Notes = append(doc.Notes, Paragraph19UStGLine)
	} else {
		doc.GrossItems = true
		doc.Totals = []Field{
			{labelNetto, FormatEuro(inv.NetCents, inv.Currency)},
			{labelUmsatzsteuer + " " + FormatVatRate(inv.VatRateBP), FormatEuro(inv.VatCents, inv.Currency)},
			{labelBrutto, FormatEuro(inv.TotalCents, inv.Currency)},
		}
	}

	// The reference is the provider's id or the owner's own, never an id the
	// server derived for an N26 row (system_3 #12257, PrintedReference).
	for _, p := range in.Payments {
		method, ref := p.MethodLabel(), p.PrintedReference()
		switch {
		case p.IsManual() && (p.Method == "cash" || p.Method == "other"):
			// PaymentMethodLabels stays the method vocabulary other code
			// checks against; only the printed line changes here.
			line := fmt.Sprintf(paymentReceivedLineNoMethod, FormatDate(p.PaidOn))
			if p.Method == "cash" {
				line = fmt.Sprintf(paymentReceivedLineCash, FormatDate(p.PaidOn))
			}
			if ref != "" {
				line += fmt.Sprintf(paymentReferenceSuffix, ref)
			}
			doc.Notes = append(doc.Notes, line)
		case method == "":
			doc.Notes = append(doc.Notes, fmt.Sprintf(paymentReceivedLineNoMethod, FormatDate(p.PaidOn)))
		case ref != "":
			doc.Notes = append(doc.Notes, fmt.Sprintf(paymentReceivedLine, FormatDate(p.PaidOn), method, ref))
		default:
			doc.Notes = append(doc.Notes, fmt.Sprintf(paymentReceivedLineNoReference, FormatDate(p.PaidOn), method))
		}
	}
	return doc, nil
}
