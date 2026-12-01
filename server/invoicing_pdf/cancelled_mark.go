package invoicing_pdf

import (
	"errors"
	"fmt"
	"math"

	"github.com/signintech/gopdf"
)

// The mark a cancelled invoice carries when it leaves the app (system_3
// #12267, from the #11498 review's C3-12). Its stored PDF is the document as
// it was issued and has no sign of the Storno, so served as it is it reads as
// a valid invoice (§3.132 Decision 1: "A visible "cancelled" stamp on every
// page would be the route"). MarkCancelled draws the mark over a copy of every
// page; the stored bytes are never changed.
const (
	cancelledMarkSize  = 54.0
	cancelledMarkAlpha = 0.45
)

// The line in the top margin (system_3 #12368). The diagonal is a pale red,
// and a black-and-white scan or a fax at mid grey keeps none of it, nor does a
// red-lit scanner. So every page also carries the mark's words once more,
// bold, black and solid, centred in the top margin with their ink between 36
// and 55 pt from the top edge: a band the invoice never draws in (marginTop
// is 56; the logo starts at 48, never left of 399).
const (
	cancelledLineSize = 14.0
	// The top of the line's cell. Measured at 288 dpi, a top-aligned 14 pt
	// cell's ink runs from 0.25 to 10.25 pt below it (the words have no
	// descender), so at 39 the ink is 39.25 to 49.25 pt from the top edge, as
	// the design's mock has it (39.2 to 48.8), and 208.5 to 386.25 pt from the
	// left. That leaves 6.75 pt above a table that continues at 56 pt.
	cancelledLineTop = 39.0
)

// CancelledMarkText is the mark's words; day is the Berlin day of the Storno,
// written as the invoice writes its dates ("24.11.2026").
func CancelledMarkText(day string) string { return "STORNIERT am " + day }

// MarkCancelled returns the stored PDF with the mark drawn diagonally across
// every page. It returns an error, never the unmarked file, when the copy
// cannot be made: a missing mark must not read as a valid invoice.
func MarkCancelled(stored []byte, day string) (out []byte, err error) {
	if day == "" {
		return nil, errors.New("mark cancelled invoice: no cancellation day")
	}
	// The page importer panics on a file it cannot parse.
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, fmt.Errorf("mark cancelled invoice: %v", r)
		}
	}()
	pdf := &gopdf.GoPdf{}
	pdf.Start(gopdf.Config{PageSize: *gopdf.PageSizeA4})
	if err := pdf.AddTTFFontData("bold", fontBold); err != nil {
		return nil, fmt.Errorf("mark cancelled invoice: load font: %w", err)
	}
	if err := pdf.ImportPagesFromSource(stored, "/MediaBox"); err != nil {
		return nil, fmt.Errorf("mark cancelled invoice: import pages: %w", err)
	}
	pages := pdf.GetNumberOfPages()
	if pages == 0 {
		return nil, errors.New("mark cancelled invoice: the stored PDF has no pages")
	}
	text := CancelledMarkText(day)
	if err := pdf.SetFont("bold", "", cancelledMarkSize); err != nil {
		return nil, fmt.Errorf("mark cancelled invoice: %w", err)
	}
	width, err := pdf.MeasureTextWidth(text)
	if err != nil {
		return nil, fmt.Errorf("mark cancelled invoice: %w", err)
	}
	// Along the diagonal from the lower left to the upper right, centred.
	angle := math.Atan2(pageH, pageW) * 180 / math.Pi
	cx, cy := pageW/2, pageH/2
	for p := 1; p <= pages; p++ {
		if err := pdf.SetPage(p); err != nil {
			return nil, fmt.Errorf("mark cancelled invoice: page %d: %w", p, err)
		}
		pdf.SetTextColor(178, 24, 24)
		pdf.Rotate(angle, cx, cy)
		// A cell, not Text: gopdf applies a transparency to a cell's text
		// only, and the invoice must stay legible under the mark.
		pdf.SetXY(cx-width/2, cy-cancelledMarkSize/2)
		see := gopdf.Transparency{Alpha: cancelledMarkAlpha, BlendModeType: gopdf.NormalBlendMode}
		if err := pdf.CellWithOption(&gopdf.Rect{W: width, H: cancelledMarkSize}, text, gopdf.CellOption{Align: gopdf.Left | gopdf.Middle, Transparency: &see}); err != nil {
			return nil, fmt.Errorf("mark cancelled invoice: page %d: %w", p, err)
		}
		pdf.RotateReset()
	}
	if err := pdf.SetFont("bold", "", cancelledLineSize); err != nil {
		return nil, fmt.Errorf("mark cancelled invoice: %w", err)
	}
	lineW, err := pdf.MeasureTextWidth(text)
	if err != nil {
		return nil, fmt.Errorf("mark cancelled invoice: %w", err)
	}
	for p := 1; p <= pages; p++ {
		if err := pdf.SetPage(p); err != nil {
			return nil, fmt.Errorf("mark cancelled invoice: page %d: %w", p, err)
		}
		pdf.SetTextColor(0, 0, 0)
		pdf.SetXY(pageW/2-lineW/2, cancelledLineTop)
		if err := pdf.CellWithOption(&gopdf.Rect{W: lineW, H: cancelledLineSize}, text, gopdf.CellOption{Align: gopdf.Left | gopdf.Top}); err != nil {
			return nil, fmt.Errorf("mark cancelled invoice: page %d: line: %w", p, err)
		}
	}
	return pdf.GetBytesPdfReturnErr()
}
