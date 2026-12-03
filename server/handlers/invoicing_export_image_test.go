package handlers

import (
	"bytes"
	"compress/zlib"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"log"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/signintech/gopdf"
)

// system_3 #13292: POST /invoicing/export/image turns a posted PDF into one
// stacked PNG or JPEG, or an images-only PDF, at or under a chosen size. The
// tests draw with the real poppler, as the verify surface and CI install it.

func requirePdftoppm(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"pdftoppm", "pdfinfo"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is not installed; the image export tests need poppler-utils (the verify surface installs it)", tool)
		}
	}
}

// invoiceLikePDF is pages A4 pages of 10 pt text, like an invoice. noise adds
// a block of random pixels to each page, which no JPEG or PNG step can
// shrink, to drive the route past its floor.
func invoiceLikePDF(t *testing.T, pages int, noise bool) []byte {
	return textPDF(t, pages, 40, noise)
}

// textPDF is invoiceLikePDF with lines lines of text on each page.
func textPDF(t *testing.T, pages, lines int, noise bool) []byte {
	t.Helper()
	pdf := gopdf.GoPdf{}
	pdf.Start(gopdf.Config{PageSize: *gopdf.PageSizeA4})
	if err := pdf.AddTTFFont("regular", filepath.Join("..", "invoicing_pdf", "fonts", "LiberationSans-Regular.ttf")); err != nil {
		t.Fatalf("font: %v", err)
	}
	rng := rand.New(rand.NewSource(13292))
	for p := 1; p <= pages; p++ {
		pdf.AddPage()
		if err := pdf.SetFont("regular", "", 10); err != nil {
			t.Fatalf("set font: %v", err)
		}
		for i := 0; i < lines; i++ {
			pdf.SetXY(40, 40+float64(i)*18)
			if err := pdf.Cell(nil, fmt.Sprintf("Seite %d, Zeile %d: Leistung 1,00 x 350,00 EUR = 350,00 EUR", p, i+1)); err != nil {
				t.Fatalf("cell: %v", err)
			}
		}
		if noise {
			img := image.NewRGBA(image.Rect(0, 0, 400, 560))
			rng.Read(img.Pix)
			for i := 3; i < len(img.Pix); i += 4 {
				img.Pix[i] = 255
			}
			if err := pdf.ImageFrom(img, 0, 0, &gopdf.Rect{W: 595, H: 842}); err != nil {
				t.Fatalf("noise: %v", err)
			}
		}
	}
	return pdf.GetBytesPdf()
}

func exportImageRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/invoicing/export/image", ExportInvoicingImageHandler)
	return r
}

// postExportImage posts the form; a nil file leaves the field out.
func postExportImage(t *testing.T, file []byte, format, maxKB string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if file != nil {
		fw, err := mw.CreateFormFile("file", "Rechnung-2026-001.pdf")
		if err != nil {
			t.Fatal(err)
		}
		fw.Write(file)
	}
	mw.WriteField("format", format)
	mw.WriteField("max_kb", maxKB)
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/invoicing/export/image", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	exportImageRouter().ServeHTTP(w, req)
	return w
}

func exportImageError(t *testing.T, w *httptest.ResponseRecorder) ErrorDetail {
	t.Helper()
	var e ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
		t.Fatalf("status %d, body %.120q is not an error answer: %v", w.Code, w.Body.String(), err)
	}
	return e.Error
}

// pdfPages reads a served PDF back with pdfinfo: its page count and each
// page's size in points.
func pdfPages(t *testing.T, b []byte) (int, [][2]float64) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "out.pdf")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("pdfinfo", "-f", "1", "-l", "99", path).Output()
	if err != nil {
		t.Fatalf("pdfinfo on the served PDF: %v", err)
	}
	pages := 0
	var sizes [][2]float64
	for _, line := range strings.Split(string(out), "\n") {
		if m := regexp.MustCompile(`^Pages:\s+(\d+)`).FindStringSubmatch(line); m != nil {
			pages, _ = strconv.Atoi(m[1])
		}
		if m := pdfinfoSizeLine.FindStringSubmatch(line); m != nil {
			w, _ := strconv.ParseFloat(m[2], 64)
			h, _ := strconv.ParseFloat(m[3], 64)
			sizes = append(sizes, [2]float64{w, h})
		}
	}
	return pages, sizes
}

// Each format at each preset: a 200, the file of that type, its name, at or
// under the size, and the pages it should hold.
func TestExportImage_EachFormatAtEachPreset(t *testing.T) {
	requirePdftoppm(t)
	pdf := invoiceLikePDF(t, 2, false)
	for _, format := range []string{"png", "jpeg", "pdf"} {
		for _, maxKB := range []string{"200", "500", "1024"} {
			t.Run(format+"/"+maxKB, func(t *testing.T) {
				w := postExportImage(t, pdf, format, maxKB)
				if w.Code != http.StatusOK {
					t.Fatalf("status %d: %s", w.Code, w.Body.String())
				}
				f := exportImageFormats[format]
				if got := w.Header().Get("Content-Type"); got != f.contentType {
					t.Errorf("Content-Type %q, want %q", got, f.contentType)
				}
				if got, want := w.Header().Get("Content-Disposition"), `attachment; filename="Rechnungsbild.`+f.ext+`"`; got != want {
					t.Errorf("Content-Disposition %q, want %q", got, want)
				}
				limit, _ := strconv.Atoi(maxKB)
				if n := w.Body.Len(); n > limit*1024 || n == 0 {
					t.Errorf("served %d bytes, want 1..%d", n, limit*1024)
				}
				body := w.Body.Bytes()
				switch format {
				case "png", "jpeg":
					var cfg image.Config
					var err error
					if format == "png" {
						cfg, err = png.DecodeConfig(bytes.NewReader(body))
					} else {
						cfg, err = jpeg.DecodeConfig(bytes.NewReader(body))
					}
					if err != nil {
						t.Fatalf("the answer is not a %s: %v", format, err)
					}
					// Two A4 pages stacked: twice as tall as one, about 2.83 x the width.
					if ratio := float64(cfg.Height) / float64(cfg.Width); ratio < 2.7 || ratio > 2.95 {
						t.Errorf("image %dx%d (ratio %.2f): want two A4 pages stacked, about 2.83", cfg.Width, cfg.Height, ratio)
					}
					if cfg.Width < 827 {
						t.Errorf("image width %d is below the floor's 827 (A4 at 100 dpi)", cfg.Width)
					}
				case "pdf":
					pages, sizes := pdfPages(t, body)
					if pages != 2 {
						t.Fatalf("served PDF has %d pages, want 2", pages)
					}
					for i, s := range sizes {
						if s[0] < 594 || s[0] > 596.5 || s[1] < 841 || s[1] > 843 {
							t.Errorf("page %d is %.1f x %.1f pt, want A4 (595.3 x 841.9) like the original", i+1, s[0], s[1])
						}
					}
					if !bytes.Contains(body, []byte("/DCTDecode")) {
						t.Errorf("the served PDF holds no JPEG page image")
					}
				}
			})
		}
	}
}

// The quality and palette steps: a page that does not fit 200 KB in full
// colour is served at a lower step, still at the first size, before the size
// is stepped down.
func TestExportImage_StepsDownTheQualityBeforeTheSize(t *testing.T) {
	requirePdftoppm(t)
	dir := t.TempDir()
	raw := invoiceLikePDF(t, 1, false)
	pdfPath := filepath.Join(dir, "in.pdf")
	os.WriteFile(pdfPath, raw, 0o600)
	ctx := t.Context()
	sides, err := pdfPageLongSides(ctx, pdfPath)
	if err != nil {
		t.Fatal(err)
	}
	pages, err := renderPDFPages(ctx, pdfPath, dir, exportImageSizes[0], len(sides))
	if err != nil {
		t.Fatal(err)
	}
	all, err := stackedImages(ctx, pages, "png", 0) // 0 fits nothing: every step is made
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("made %d PNG steps, want 3 (full colour, 256 colours, 16 greys)", len(all))
	}
	for i := 1; i < len(all); i++ {
		if len(all[i]) >= len(all[i-1]) {
			t.Errorf("PNG step %d is %d bytes, not smaller than step %d's %d", i+1, len(all[i]), i, len(all[i-1]))
		}
	}
	cfg, _ := png.DecodeConfig(bytes.NewReader(all[2]))
	if p, ok := cfg.ColorModel.(color.Palette); !ok || len(p) != 16 {
		t.Errorf("the last PNG step is not a 16-colour palette: %T", cfg.ColorModel)
	}
	// A limit between step 2 and step 1 serves step 2, at the first size.
	limit := (len(all[0]) + len(all[1])) / 2
	got, _, err := convertPDFToImage(ctx, raw, "png", limit)
	if err != nil || got == nil {
		t.Fatalf("convert at %d bytes: %v, nil=%v", limit, err, got == nil)
	}
	gotCfg, _ := png.DecodeConfig(bytes.NewReader(got))
	if p, ok := gotCfg.ColorModel.(color.Palette); !ok || len(p) != 256 || gotCfg.Height != 1754 {
		t.Errorf("served %dx%d %T; want the 256-colour step at the first size (1754 px tall)", gotCfg.Width, gotCfg.Height, gotCfg.ColorModel)
	}

	jpegs, err := stackedImages(ctx, pages, "jpeg", 0)
	if err != nil || len(jpegs) != 3 {
		t.Fatalf("JPEG steps: %d, %v", len(jpegs), err)
	}
	for i := 1; i < len(jpegs); i++ {
		if len(jpegs[i]) >= len(jpegs[i-1]) {
			t.Errorf("JPEG step %d is %d bytes, not smaller than step %d's %d", i+1, len(jpegs[i]), i, len(jpegs[i-1]))
		}
	}
}

// Black, white and the grey of an anti-aliased edge keep their value in both
// reduced palettes.
func TestExportImage_PalettesKeepTheGreys(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 3, 1))
	for x, v := range []uint8{0, 128, 255} {
		src.Set(x, 0, color.RGBA{v, v, v, 255})
	}
	c, g := toColourPalette(src), toGreys16(src)
	for x, want := range []uint8{0, 128, 255} {
		for name, p := range map[string]*image.Paletted{"256 colours": c, "16 greys": g} {
			r, gg, b, _ := p.At(x, 0).RGBA()
			if r != gg || gg != b {
				t.Errorf("%s: grey %d became a colour (%d,%d,%d)", name, want, r>>8, gg>>8, b>>8)
			}
			if d := int(r>>8) - int(want); d < -9 || d > 9 {
				t.Errorf("%s: grey %d became %d", name, want, r>>8)
			}
		}
	}
}

// Each refusal, by field, in the invoicing refusal shape.
func TestExportImage_Refusals(t *testing.T) {
	requirePdftoppm(t)
	good := invoiceLikePDF(t, 1, false)
	tooBig := append([]byte("%PDF-1.4\n"), bytes.Repeat([]byte("x"), maxExportImagePDFBytes)...)
	cases := []struct {
		name          string
		file          []byte
		format, maxKB string
		code, field   string
		limit         int64
	}{
		{"no file", nil, "png", "200", codeMissingFile, "file", 0},
		{"empty file", []byte{}, "png", "200", codeEmptyFile, "file", 0},
		{"over 10 MB", tooBig, "png", "200", codeFileTooLarge, "file", 10},
		{"not a PDF", []byte("\x89PNG\r\n\x1a\n"), "png", "200", codeUnsupportedType, "file", 0},
		{"unknown format", good, "gif", "200", codeInvalidChoice, "format", 0},
		{"no format", good, "", "200", codeInvalidChoice, "format", 0},
		{"unknown size", good, "png", "300", codeInvalidChoice, "max_kb", 0},
		{"size in bytes", good, "png", "204800", codeInvalidChoice, "max_kb", 0},
		{"25 pages", invoiceLikePDF(t, 25, false), "png", "200", codeTooManyPages, "file", 24},
		{"a PDF poppler cannot read", []byte("%PDF-1.4\nthis is not a PDF body\n"), "png", "200", codeUnreadablePDF, "file", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := postExportImage(t, tc.file, tc.format, tc.maxKB)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", w.Code, w.Body.String())
			}
			e := exportImageError(t, w)
			if e.Code != tc.code || e.Field != tc.field || e.Limit != tc.limit {
				t.Errorf("got code %q field %q limit %d, want %q %q %d (%s)", e.Code, e.Field, e.Limit, tc.code, tc.field, tc.limit, e.Message)
			}
		})
	}
}

// 24 pages are taken. Their stack is too large in pixels for the first two
// sizes, so it is drawn at the floor: A4 at 100 dpi, 827 px wide. The pages
// hold one line each: 24 full invoice pages come to about 2.4 MB of JPEG
// even at the floor, so they answer cannot_fit at every preset.
func TestExportImage_TwentyFourPagesStackAtTheFloor(t *testing.T) {
	requirePdftoppm(t)
	w := postExportImage(t, textPDF(t, 24, 1, false), "jpeg", "1024")
	if w.Code != http.StatusOK {
		e := exportImageError(t, w)
		t.Fatalf("status %d: %s %s", w.Code, e.Code, e.Message)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(w.Body.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Width != 827 || cfg.Height < 24*1168 || cfg.Height > 24*1169 {
		t.Errorf("image %dx%d, want 827 wide and 24 floor-size A4 pages tall", cfg.Width, cfg.Height)
	}
}

// Below the floor nothing is served: 422 cannot_fit on max_kb, with the
// smallest size reached, which is above the limit.
func TestExportImage_CannotFitBelowTheFloor(t *testing.T) {
	requirePdftoppm(t)
	noisy := invoiceLikePDF(t, 2, true)
	for _, format := range []string{"png", "jpeg", "pdf"} {
		t.Run(format, func(t *testing.T) {
			w := postExportImage(t, noisy, format, "200")
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status %d, want 422: %.300s", w.Code, w.Body.String())
			}
			if ct := w.Header().Get("Content-Disposition"); ct != "" {
				t.Errorf("a refusal carries a file name: %q", ct)
			}
			e := exportImageError(t, w)
			if e.Code != codeCannotFit || e.Field != "max_kb" || e.Limit != 200 {
				t.Errorf("got %q field %q limit %d, want cannot_fit max_kb 200", e.Code, e.Field, e.Limit)
			}
			smallest, ok := e.Details["smallest_kb"].(float64)
			if !ok || smallest <= 200 {
				t.Errorf("details.smallest_kb = %v, want a size over 200", e.Details["smallest_kb"])
			}
			if !strings.Contains(e.Message, fmt.Sprintf("%d KB", int(smallest))) {
				t.Errorf("message %q does not name the smallest size", e.Message)
			}
		})
	}
}

// A poppler run that does not end is stopped at the timeout, and the PDF is
// refused as unreadable, well before the stand-in would have ended.
func TestExportImage_StuckRenderTimesOut(t *testing.T) {
	dir := t.TempDir()
	for _, tool := range []string{"pdfinfo", "pdftoppm"} {
		// No exec: the shell's child sleep holds the output open after the
		// shell is killed, which WaitDelay must cut short.
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldDir, oldTimeout := popplerDir, exportImageRunTimeout
	popplerDir, exportImageRunTimeout = dir, 200*time.Millisecond
	t.Cleanup(func() { popplerDir, exportImageRunTimeout = oldDir, oldTimeout })

	start := time.Now()
	w := postExportImage(t, []byte("%PDF-1.4\n%%EOF\n"), "png", "200")
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the request took %s; the run should stop at the timeout", took)
	}
	e := exportImageError(t, w)
	if w.Code != http.StatusBadRequest || e.Code != codeUnreadablePDF || e.Field != "file" || e.Message != errPopplerTimeout.Error() {
		t.Errorf("status %d, %q on %q: %q; want 400 unreadable_pdf on file, %q", w.Code, e.Code, e.Field, e.Message, errPopplerTimeout.Error())
	}
}

// While one conversion holds the slot, a second waits and then answers 503
// busy, without running.
func TestExportImage_SecondConversionIsBusy(t *testing.T) {
	oldWait := exportImageWait
	exportImageWait = 50 * time.Millisecond
	exportImageSlot <- struct{}{}
	t.Cleanup(func() { <-exportImageSlot; exportImageWait = oldWait })

	w := postExportImage(t, []byte("%PDF-1.4\n%%EOF\n"), "png", "200")
	if e := exportImageError(t, w); w.Code != http.StatusServiceUnavailable || e.Code != codeBusy {
		t.Errorf("status %d code %q, want 503 busy", w.Code, e.Code)
	}
}

// Every poppler run is capped at popplerMemoryCapKB (security review on
// #13292, c83503). A stand-in pdfinfo prints the address-space limit it was
// started under; without the wrapper it reads "unlimited" and this test fails.
func TestExportImage_PopplerRunsUnderTheMemoryCap(t *testing.T) {
	dir := t.TempDir()
	stub := "#!/bin/sh\necho \"address space limit: $(ulimit -v)\" >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "pdfinfo"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	oldDir := popplerDir
	popplerDir = dir
	t.Cleanup(func() { popplerDir = oldDir })
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	w := postExportImage(t, []byte("%PDF-1.4\n%%EOF\n"), "png", "200")
	if e := exportImageError(t, w); w.Code != http.StatusBadRequest || e.Code != codeUnreadablePDF {
		t.Fatalf("status %d code %q, want 400 unreadable_pdf", w.Code, e.Code)
	}
	if want := fmt.Sprintf("address space limit: %d", popplerMemoryCapKB); !strings.Contains(logged.String(), want) {
		t.Errorf("the run's logged cause does not show the cap %q:\n%s", want, logged.String())
	}
}

// wideImagePDF is one A4 page drawing a width x 1 grey image of zeros. The
// file is small (the zeros compress), but decoding the image allocates a
// line of width bytes: the shape the security review used.
func wideImagePDF(t *testing.T, width int) []byte {
	t.Helper()
	var data bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&data, zlib.BestCompression)
	zeros := make([]byte, 1<<24)
	for left := width; left > 0; left -= len(zeros) {
		zw.Write(zeros[:min(left, len(zeros))])
	}
	zw.Close()
	content := "q 595 0 0 842 0 0 cm /Im0 Do Q"
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /XObject << /Im0 5 0 R >> >> /Contents 4 0 R >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		fmt.Sprintf("<< /Type /XObject /Subtype /Image /Width %d /Height 1 /ColorSpace /DeviceGray /BitsPerComponent 8 /Filter /FlateDecode /Length %d >>\nstream\n%s\nendstream",
			width, data.Len(), data.String()),
	}
	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = pdf.Len()
		fmt.Fprintf(&pdf, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := pdf.Len()
	fmt.Fprintf(&pdf, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&pdf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&pdf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return pdf.Bytes()
}

// A PDF whose image needs more than the cap to decode is refused. Under the
// cap pdftoppm prints "Out of memory", exits 0 and writes the page without
// the image; serving that would hand back a blank page as the invoice.
// Without the cap the run takes about 600 MB and succeeds, so this test also
// fails with the wrapper removed.
func TestExportImage_ImageOverTheMemoryCapIsRefused(t *testing.T) {
	requirePdftoppm(t)
	w := postExportImage(t, wideImagePDF(t, 200_000_000), "png", "1024")
	e := exportImageError(t, w)
	if w.Code != http.StatusBadRequest || e.Code != codeUnreadablePDF || e.Field != "file" {
		t.Fatalf("status %d code %q field %q, want 400 unreadable_pdf on file (%s)", w.Code, e.Code, e.Field, e.Message)
	}
}

// standInPdfinfo points popplerDir at a pdfinfo that runs script, and
// returns the server log written while the test runs.
func standInPdfinfo(t *testing.T, script string) *bytes.Buffer {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pdfinfo"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldDir := popplerDir
	popplerDir = dir
	t.Cleanup(func() { popplerDir = oldDir })
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &logged
}

// causeLine is the logged "could not be drawn" line.
func causeLine(t *testing.T, logged *bytes.Buffer) string {
	t.Helper()
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.Contains(line, "could not be drawn") {
			return line
		}
	}
	t.Fatalf("no 'could not be drawn' line in the log:\n%.2000s", logged.String())
	return ""
}

// Stderr is held to its first 4 KiB, yet an "Out of memory" a megabyte into
// it is still found (security review on #13306, c83511). With the whole
// stream held, the logged cause is a megabyte long and this test fails.
func TestExportImage_StderrIsBoundedAndWatchedToTheEnd(t *testing.T) {
	logged := standInPdfinfo(t, "yes \"Syntax Error (12): Unknown operator 'zz'\" | head -c 1048576 >&2\necho 'Out of memory' >&2\nexit 0\n")
	w := postExportImage(t, []byte("%PDF-1.4\n%%EOF\n"), "png", "200")
	if e := exportImageError(t, w); w.Code != http.StatusBadRequest || e.Code != codeUnreadablePDF {
		t.Fatalf("status %d code %q, want 400 unreadable_pdf", w.Code, e.Code)
	}
	if n := logged.Len(); n > 5<<10 {
		t.Errorf("the request logged %d bytes; want the 4 KiB head and a line or two, under 5 KiB", n)
	}
	line := causeLine(t, logged)
	if !strings.Contains(line, "memory cap") {
		t.Errorf("the logged cause does not name the memory cap: %.300s", line)
	}
}

// pdfinfo's stdout is bounded too: a run that writes more than 1 MiB (a PDF
// whose metadata is that large) is refused, not held.
func TestExportImage_StdoutOverItsBoundIsRefused(t *testing.T) {
	logged := standInPdfinfo(t, "yes 'Title: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' | head -c 2097152\nexit 0\n")
	w := postExportImage(t, []byte("%PDF-1.4\n%%EOF\n"), "png", "200")
	if e := exportImageError(t, w); w.Code != http.StatusBadRequest || e.Code != codeUnreadablePDF {
		t.Fatalf("status %d code %q, want 400 unreadable_pdf", w.Code, e.Code)
	}
	if line := causeLine(t, logged); !strings.Contains(line, "more than 1048576 bytes") || len(line) > 1<<10 {
		t.Errorf("logged cause %.300q (%d bytes); want the bound named, in a short line", line, len(line))
	}
}

// The cause is logged as one line, whatever line breaks the tool printed.
func TestExportImage_CauseIsOneLogLine(t *testing.T) {
	logged := standInPdfinfo(t, "printf 'first\\nINJECTED log line\\n' >&2\nexit 1\n")
	postExportImage(t, []byte("%PDF-1.4\n%%EOF\n"), "png", "200")
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.HasPrefix(line, "INJECTED") {
			t.Errorf("the tool's output started a log line of its own: %q", line)
		}
	}
	if line := causeLine(t, logged); !strings.Contains(line, "first INJECTED log line") {
		t.Errorf("the cause line %q does not carry the folded output", line)
	}
}

// The watch finds "Out of memory" split across writes, at any split, and
// after the kept head is full; the head never grows past 4 KiB.
func TestPopplerStderr_FindsASplitMatchAndKeepsOnlyTheHead(t *testing.T) {
	msg := string(popplerOutOfMemory)
	for cut := 1; cut < len(msg); cut++ {
		w := &popplerStderr{}
		w.Write(bytes.Repeat([]byte("x"), 6000))
		w.Write([]byte("Syntax Error " + msg[:cut]))
		w.Write([]byte(msg[cut:] + "\n"))
		if !w.outOfMemory {
			t.Errorf("split %q | %q: not found", msg[:cut], msg[cut:])
		}
		if len(w.head) != popplerStderrKeep {
			t.Errorf("head is %d bytes, want %d", len(w.head), popplerStderrKeep)
		}
	}
	// One byte at a time.
	w := &popplerStderr{}
	for i := range len(msg) {
		w.Write([]byte{msg[i]})
	}
	if !w.outOfMemory {
		t.Error("written a byte at a time: not found")
	}
	// No false match from pieces that do not join.
	w = &popplerStderr{}
	w.Write([]byte("Out of"))
	w.Write([]byte(" range\n"))
	w.Write([]byte(" memory"))
	if w.outOfMemory {
		t.Error(`"Out of" + " range" + " memory" read as a match`)
	}
}

func TestBoundedWriter_KeepsTheHeadAndNotesTheRest(t *testing.T) {
	w := &boundedWriter{keep: 10}
	if n, err := w.Write([]byte("0123456")); n != 7 || err != nil || w.overflowed {
		t.Fatalf("first write: n=%d err=%v overflowed=%v", n, err, w.overflowed)
	}
	if n, err := w.Write([]byte("789abc")); n != 6 || err != nil {
		t.Fatalf("second write: n=%d err=%v; a write must never fail", n, err)
	}
	if string(w.buf) != "0123456789" || !w.overflowed {
		t.Errorf("buf %q overflowed %v, want the first 10 bytes and overflowed", w.buf, w.overflowed)
	}
	w.Write([]byte("more"))
	if len(w.buf) != 10 {
		t.Errorf("buf grew to %d bytes past its bound", len(w.buf))
	}
}
