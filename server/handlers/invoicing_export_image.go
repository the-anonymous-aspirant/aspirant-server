package handlers

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/signintech/gopdf"
)

// A PDF as images, at a size the reader chose (system_3 #13292, child A of
// #12915). Some upload forms take only images or an images-only PDF, under a
// size limit. The client already holds each PDF as a
// blob (one invoice, the merged PDF of the ticked ones, the Book's month,
// which pdfmake makes in the browser), so one route that converts a posted
// PDF serves all three; the Book's PDF never exists on the server.
//
// The pages are drawn by poppler's pdftoppm, in a subprocess with a timeout
// and a minimal environment, as the N26 import runs pdftotext
// (invoicing_n26_pdf.go). PNG and JPEG stack the pages top to bottom into one
// image (c80477); the images-only PDF has one picture per page, at the page's
// own size. The server tries the sizes largest first and, at each size, the
// quality steps in turn, and serves the first file at or under max_kb. Below
// the smallest size, 9-10 pt invoice text stops reading cleanly, so when even
// that does not fit it answers 422 cannot_fit with the smallest size it
// reached, and serves neither a smaller unreadable file nor a larger one.
//
// Nothing is stored and nothing is audited: the route reads the posted file
// and writes no row.

const (
	// maxExportImagePDFBytes bounds one posted PDF. A month's merged invoices
	// are well under it.
	maxExportImagePDFBytes = 10 << 20
	// exportImageFormSlack is the multipart framing and the two short fields
	// allowed around the file.
	exportImageFormSlack = 64 << 10
	// maxExportImagePages bounds one request: a month of invoices or a Book
	// month fits, and every page is rendered up to three times.
	maxExportImagePages = 24
	// maxExportImageStackPixels bounds the stacked PNG or JPEG. A size whose
	// stack would be larger is skipped for the next one down. At the floor,
	// 24 pages in a 1169 px box are at most 24 * 1169^2 = 32.8 MP, so the
	// floor always fits; at 4 bytes a pixel the canvas stays under 144 MB.
	maxExportImageStackPixels = 36_000_000

	// codeCannotFit is a PDF that does not fit max_kb even at the smallest
	// readable size; details.smallest_kb says how close it came.
	codeCannotFit = "cannot_fit"
)

// exportImageSizes are the long side of each page in pixels, largest first:
// A4 at 150, 125 and 100 dpi. The last one is the legibility floor. The size
// is set in pixels (pdftoppm -scale-to), not by DPI, so a crafted PDF with a
// huge page cannot make a huge bitmap.
var exportImageSizes = []int{1754, 1462, 1169}

// exportImageJPEGQualities are the JPEG steps at each size, best first. The
// images-only PDF uses them for its pages.
var exportImageJPEGQualities = []int{80, 65, 50}

// exportImageMaxKB are the size presets the client offers (#12915 c83339).
var exportImageMaxKB = map[string]int{"200": 200, "500": 500, "1024": 1024}

type exportImageFormat struct {
	contentType string
	ext         string
}

var exportImageFormats = map[string]exportImageFormat{
	"png":  {"image/png", "png"},
	"jpeg": {"image/jpeg", "jpg"},
	"pdf":  {"application/pdf", "pdf"},
}

// exportImageFileBase is the served file's name before its extension. The
// upload's own name is never echoed back; the client names the saved file.
const exportImageFileBase = "Rechnungsbild"

// One render at a time in the process, like the logo's decode slot (#12331):
// a 24-page stack takes up to maxExportImageStackPixels*4 bytes of heap, and
// the server runs with no memory limit. A second request waits for the slot,
// up to exportImageWait, and then answers 503 busy.
var (
	exportImageSlot = make(chan struct{}, 1)
	exportImageWait = 10 * time.Second
	// exportImageRunTimeout bounds one pdfinfo or pdftoppm run.
	exportImageRunTimeout = 10 * time.Second
	// popplerDir, when set, is where pdfinfo and pdftoppm are run from
	// instead of PATH; a test points it at a stand-in that never ends.
	popplerDir = ""
)

// errPopplerTimeout is a pdfinfo or pdftoppm run that ran past
// exportImageRunTimeout.
var errPopplerTimeout = errors.New("the PDF took too long to draw")

// exportImageRefusal answers a request the route turns down: the posted PDF
// cannot be drawn (unreadable_pdf) or has too many pages (too_many_pages).
// It is a request error, never a server fault.
type exportImageRefusal struct{ r *refusal }

func (e *exportImageRefusal) Error() string { return e.r.message }

// ExportInvoicingImageHandler answers POST /invoicing/export/image: the
// multipart `file` (a PDF) as `format` (png, jpeg or pdf) at or under
// `max_kb` (200, 500 or 1024) kilobytes.
func ExportInvoicingImageHandler(c *gin.Context) {
	raw, format, maxKB, ok := exportImageRequest(c)
	if !ok {
		return
	}

	timer := time.NewTimer(exportImageWait)
	defer timer.Stop()
	select {
	case exportImageSlot <- struct{}{}:
	case <-timer.C:
		respondError(c, http.StatusServiceUnavailable, codeBusy,
			"Another file is being converted. Try again in a moment.")
		return
	case <-c.Request.Context().Done():
		c.Abort()
		return
	}
	defer func() { <-exportImageSlot }()

	out, smallest, err := convertPDFToImage(c.Request.Context(), raw, format, maxKB*1024)
	var refused *exportImageRefusal
	switch {
	case errors.As(err, &refused):
		respondFieldRefusal(c, "file", refused.r)
		return
	case c.Request.Context().Err() != nil:
		c.Abort()
		return
	case err != nil:
		log.Printf("Error converting a PDF to %s: %v", format, err)
		RespondWithError(c, http.StatusInternalServerError, "Failed to convert the PDF")
		return
	}
	if out == nil {
		smallestKB := (smallest + 1023) / 1024
		msg := fmt.Sprintf("The file cannot be made readable at %d KB or less; the smallest readable size is %d KB.", maxKB, smallestKB)
		log.Printf("Error response: %d - %s - %s", http.StatusUnprocessableEntity, codeCannotFit, msg)
		c.JSON(http.StatusUnprocessableEntity, ErrorResponse{Error: ErrorDetail{
			Code: codeCannotFit, Message: msg, Field: "max_kb", Limit: int64(maxKB),
			Details: map[string]interface{}{"smallest_kb": smallestKB},
		}})
		return
	}
	f := exportImageFormats[format]
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, exportImageFileName(format)))
	c.Data(http.StatusOK, f.contentType, out)
}

// exportImageRequest reads and checks the form. ok is false when a field was
// refused; the answer has then been written.
func exportImageRequest(c *gin.Context) (raw []byte, format string, maxKB int, ok bool) {
	tooLarge := &refusal{code: codeFileTooLarge, limit: maxExportImagePDFBytes >> 20, whole: true,
		message: fmt.Sprintf("the file is larger than %d MB", maxExportImagePDFBytes>>20)}
	// Bound the request before the multipart parser sees it: Gin spools a
	// form past 32 MiB to temp files before any handler check runs (the
	// receipt upload's discipline, security review #8634 c53354 item 3).
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxExportImagePDFBytes+exportImageFormSlack)
	file, err := c.FormFile("file")
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) || strings.Contains(err.Error(), "request body too large") {
			respondFieldRefusal(c, "file", tooLarge)
			return nil, "", 0, false
		}
		respondFieldRefusal(c, "file", refuseWhole(codeMissingFile, "No file received"))
		return nil, "", 0, false
	}
	if file.Size > maxExportImagePDFBytes {
		respondFieldRefusal(c, "file", tooLarge)
		return nil, "", 0, false
	}
	f, err := file.Open()
	if err != nil {
		RespondWithError(c, http.StatusInternalServerError, "Failed to read the file")
		return nil, "", 0, false
	}
	defer f.Close()
	raw, err = io.ReadAll(io.LimitReader(f, maxExportImagePDFBytes+1))
	if err != nil {
		RespondWithError(c, http.StatusInternalServerError, "Failed to read the file")
		return nil, "", 0, false
	}
	switch {
	case len(raw) == 0:
		respondFieldRefusal(c, "file", refuseWhole(codeEmptyFile, "the file is empty"))
		return nil, "", 0, false
	case len(raw) > maxExportImagePDFBytes:
		respondFieldRefusal(c, "file", tooLarge)
		return nil, "", 0, false
	case !bytes.HasPrefix(raw, []byte("%PDF-")):
		respondFieldRefusal(c, "file", refuseWhole(codeUnsupportedType, "the file is not a PDF"))
		return nil, "", 0, false
	}

	format = c.PostForm("format")
	if _, known := exportImageFormats[format]; !known {
		respondFieldRefusal(c, "format", refuse(codeInvalidChoice, "must be png, jpeg or pdf"))
		return nil, "", 0, false
	}
	maxKB, known := exportImageMaxKB[c.PostForm("max_kb")]
	if !known {
		respondFieldRefusal(c, "max_kb", refuse(codeInvalidChoice, "must be 200, 500 or 1024"))
		return nil, "", 0, false
	}
	return raw, format, maxKB, true
}

// convertPDFToImage draws the PDF as format and returns the first result at or
// under maxBytes. When none fits, out is nil and smallest is the size of the
// smallest file it made.
func convertPDFToImage(ctx context.Context, raw []byte, format string, maxBytes int) (out []byte, smallest int, err error) {
	dir, err := os.MkdirTemp("", "export-image-*")
	if err != nil {
		return nil, 0, fmt.Errorf("temp dir: %w", err)
	}
	defer os.RemoveAll(dir)
	pdfPath := filepath.Join(dir, "in.pdf")
	if err := os.WriteFile(pdfPath, raw, 0o600); err != nil {
		return nil, 0, fmt.Errorf("temp file: %w", err)
	}

	longSidesPt, err := pdfPageLongSides(ctx, pdfPath)
	if err != nil {
		return nil, 0, err
	}

	for _, size := range exportImageSizes {
		if format != "pdf" && !stackFits(longSidesPt, size) {
			continue
		}
		pages, err := renderPDFPages(ctx, pdfPath, dir, size, len(longSidesPt))
		if err != nil {
			return nil, 0, err
		}
		var tries [][]byte
		switch format {
		case "pdf":
			tries, err = imagesOnlyPDFs(ctx, pages, longSidesPt, maxBytes)
		default:
			tries, err = stackedImages(ctx, pages, format, maxBytes)
		}
		if err != nil {
			return nil, 0, err
		}
		for _, b := range tries {
			if len(b) <= maxBytes {
				return b, 0, nil
			}
			if smallest == 0 || len(b) < smallest {
				smallest = len(b)
			}
		}
	}
	return nil, smallest, nil
}

// stackFits reports whether the pages, drawn with their long side at size
// pixels, stack into at most maxExportImageStackPixels. A page drawn in a
// size x size box is at most size^2 pixels, which is what this counts: the
// stack's width is the widest page, so a narrow page costs its full row.
func stackFits(longSidesPt []float64, size int) bool {
	return len(longSidesPt)*size*size <= maxExportImageStackPixels
}

// popplerMemoryCapKB caps a poppler run's address space, in KiB (512 MiB).
// -scale-to bounds the bitmap pdftoppm writes, not what it allocates to
// decode an image inside the PDF: in the served image, a 2 MB PDF holding a
// 700,000,000 x 1 image took pdftoppm to 1.5 GB until the timeout, at the
// server's oom_score_adj of -500 and with no container memory limit
// (security review of this route, #13292 c83503). Under the cap a normal
// invoice page peaks near 30 MB.
const popplerMemoryCapKB = 524288

// popplerCapScript sets the cap and then runs the tool in the shell's place.
// $0 is the tool and "$@" its arguments, so nothing posted is parsed by the
// shell; exec keeps the pid, so the timeout's kill and WaitDelay still reach
// the tool; and when ulimit fails, && refuses the run rather than running it
// uncapped.
var popplerCapScript = fmt.Sprintf(`ulimit -v %d && exec "$0" "$@"`, popplerMemoryCapKB)

// popplerOutOfMemory is what poppler prints when an allocation fails under
// the cap. pdftoppm still exits 0 and writes the page with the image left
// out, so the run is refused here rather than served as a page that may be
// blank.
var popplerOutOfMemory = []byte("Out of memory")

// A poppler run's output is held in the server's own heap, which the cap
// does not cover. A PDF of junk operators made pdftoppm print 80 MB of
// syntax errors in 10 s (security review on #13306, c83511), so neither
// stream is held whole.
const (
	// popplerStderrKeep is how much of stderr is kept, for the error message
	// and the log.
	popplerStderrKeep = 4 << 10
	// popplerStdoutKeep bounds stdout, which only pdfinfo writes: its page
	// lines and the document's metadata. More than this is refused.
	popplerStdoutKeep = 1 << 20
)

// boundedWriter keeps the first keep bytes written to it and notes whether
// more came. The first time more comes it calls stop, which ends the run
// there, rather than letting the tool write on until the timeout (system_3
// #13308). It never fails a write itself: the run is ended by its context,
// so the refusal names the bound, not a broken pipe.
type boundedWriter struct {
	keep       int
	buf        []byte
	overflowed bool
	stop       func()
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	room := w.keep - len(w.buf)
	if len(p) > room && !w.overflowed {
		w.overflowed = true
		if w.stop != nil {
			w.stop()
		}
	}
	w.buf = append(w.buf, p[:min(max(room, 0), len(p))]...)
	return len(p), nil
}

// popplerStderr keeps the first popplerStderrKeep bytes of stderr and
// watches the whole stream for popplerOutOfMemory: a PDF can print pages of
// syntax errors first and push that line far past the kept head. The last
// len(popplerOutOfMemory)-1 bytes are carried between writes, so a match
// split across two writes is still found.
type popplerStderr struct {
	head        []byte
	carry       []byte
	outOfMemory bool
}

func (w *popplerStderr) Write(p []byte) (int, error) {
	if room := popplerStderrKeep - len(w.head); room > 0 {
		w.head = append(w.head, p[:min(room, len(p))]...)
	}
	if w.outOfMemory {
		return len(p), nil
	}
	keep := len(popplerOutOfMemory) - 1
	// Only the carry and the first keep bytes of p can hold a split match;
	// a whole one inside p is found in p itself.
	seam := append(append(make([]byte, 0, 2*keep), w.carry...), p[:min(keep, len(p))]...)
	if bytes.Contains(seam, popplerOutOfMemory) || bytes.Contains(p, popplerOutOfMemory) {
		w.outOfMemory = true
		return len(p), nil
	}
	if len(p) >= keep {
		w.carry = append(w.carry[:0], p[len(p)-keep:]...)
	} else {
		joined := append(append(make([]byte, 0, len(w.carry)+len(p)), w.carry...), p...)
		w.carry = joined[max(0, len(joined)-keep):]
	}
	return len(p), nil
}

// oneLine folds the kept head of stderr onto one line, so the cause is one
// log line: poppler's messages quote the PDF, and a line break in them would
// otherwise start a log line the PDF wrote.
func oneLine(b []byte) string {
	return strings.Join(strings.Fields(string(b)), " ")
}

// runPoppler runs one poppler tool for the export, under the export's
// timeout and stdout bound.
func runPoppler(ctx context.Context, tool string, args ...string) ([]byte, error) {
	return runPopplerWith(ctx, exportImageRunTimeout, popplerStdoutKeep, tool, args...)
}

// runPopplerWith runs one poppler tool under popplerMemoryCapKB, with the
// minimal environment the N26 import gives pdftotext (security review N2,
// #9812 c60279), and returns its standard output. The run is ended at
// timeout, or as soon as stdout passes stdoutKeep bytes; stderr is held to
// its first popplerStderrKeep bytes. The export and the N26 import both run
// through it (system_3 #13308).
func runPopplerWith(ctx context.Context, timeout time.Duration, stdoutKeep int, tool string, args ...string) ([]byte, error) {
	if popplerDir != "" {
		tool = filepath.Join(popplerDir, tool)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out := &boundedWriter{keep: stdoutKeep, stop: cancel}
	stderr := &popplerStderr{}
	cmd := exec.CommandContext(ctx, "/bin/sh", append([]string{"-c", popplerCapScript, tool}, args...)...)
	cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	cmd.Stdout = out
	cmd.Stderr = stderr
	// A killed tool's children may hold its output open; stop waiting for them.
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	// Checked first: passing the bound ends the run, so the run's own error
	// is the kill, not the cause.
	if out.overflowed {
		return nil, fmt.Errorf("%s wrote more than %d bytes of output", filepath.Base(tool), stdoutKeep)
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, errPopplerTimeout
		}
		return nil, fmt.Errorf("%s: %v (%s)", filepath.Base(tool), err, oneLine(stderr.head))
	}
	if stderr.outOfMemory {
		return nil, fmt.Errorf("%s ran out of its %d KiB memory cap (%s)", filepath.Base(tool), popplerMemoryCapKB, oneLine(stderr.head))
	}
	return out.buf, nil
}

// unreadablePDF is the refusal for a PDF poppler could not read or draw in
// time. The cause stays in the server's log.
func unreadablePDF(cause error) error {
	log.Printf("export image: the posted PDF could not be drawn: %v", cause)
	msg := "the PDF could not be read"
	if errors.Is(cause, errPopplerTimeout) {
		msg = errPopplerTimeout.Error()
	}
	return &exportImageRefusal{refuseWhole(codeUnreadablePDF, msg)}
}

var (
	pdfinfoPagesLine = regexp.MustCompile(`^Pages:\s+(\d+)\s*$`)
	pdfinfoSizeLine  = regexp.MustCompile(`^Page\s+(\d+)\s+size:\s+([0-9.]+)\s+x\s+([0-9.]+)\s+pts`)
)

// pdfPageLongSides returns each page's long side in points, read by pdfinfo.
// More than maxExportImagePages pages is refused before anything is drawn.
func pdfPageLongSides(ctx context.Context, pdfPath string) ([]float64, error) {
	out, err := runPoppler(ctx, "pdfinfo", "-f", "1", "-l", strconv.Itoa(maxExportImagePages), pdfPath)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, unreadablePDF(err)
	}
	pages := -1
	sides := map[int]float64{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if m := pdfinfoPagesLine.FindStringSubmatch(line); m != nil {
			pages, _ = strconv.Atoi(m[1])
		} else if m := pdfinfoSizeLine.FindStringSubmatch(line); m != nil {
			n, _ := strconv.Atoi(m[1])
			w, _ := strconv.ParseFloat(m[2], 64)
			h, _ := strconv.ParseFloat(m[3], 64)
			sides[n] = max(w, h)
		}
	}
	if pages > maxExportImagePages {
		return nil, &exportImageRefusal{&refusal{code: codeTooManyPages, limit: maxExportImagePages, whole: true,
			message: fmt.Sprintf("the PDF has %d pages; at most %d can be converted at once", pages, maxExportImagePages)}}
	}
	if pages < 1 || len(sides) != pages {
		return nil, unreadablePDF(fmt.Errorf("pdfinfo read %d pages and %d page sizes", pages, len(sides)))
	}
	longSides := make([]float64, pages)
	for i := range longSides {
		s, ok := sides[i+1]
		if !ok || s <= 0 {
			return nil, unreadablePDF(fmt.Errorf("pdfinfo gave no size for page %d", i+1))
		}
		longSides[i] = s
	}
	return longSides, nil
}

// renderPDFPages draws every page with its long side at size pixels, as PNG
// files in dir, and returns their paths in page order.
func renderPDFPages(ctx context.Context, pdfPath, dir string, size, pages int) ([]string, error) {
	prefix := filepath.Join(dir, fmt.Sprintf("s%d", size))
	if _, err := runPoppler(ctx, "pdftoppm", "-png", "-scale-to", strconv.Itoa(size),
		"-f", "1", "-l", strconv.Itoa(pages), pdfPath, prefix); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, unreadablePDF(err)
	}
	// pdftoppm pads the page number to one width within a run, so the names
	// sort in page order.
	paths, err := filepath.Glob(prefix + "-*.png")
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	if len(paths) != pages {
		return nil, unreadablePDF(fmt.Errorf("pdftoppm drew %d of %d pages", len(paths), pages))
	}
	return paths, nil
}

func pngFileConfig(path string) (image.Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return image.Config{}, err
	}
	defer f.Close()
	return png.DecodeConfig(f)
}

func decodePNGFile(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return png.Decode(f)
}

// stackedImages stacks the pages top to bottom on white and encodes the stack
// at each quality step, best first. It stops at the first result that fits.
// The pages' sizes are read from their headers first, and each page is then
// decoded and drawn in turn, so the heap holds the stack and one page.
func stackedImages(ctx context.Context, pages []string, format string, maxBytes int) ([][]byte, error) {
	width, height := 0, 0
	for _, p := range pages {
		cfg, err := pngFileConfig(p)
		if err != nil {
			return nil, unreadablePDF(fmt.Errorf("reading a drawn page: %w", err))
		}
		width = max(width, cfg.Width)
		height += cfg.Height
	}
	stack := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(stack, stack.Bounds(), image.White, image.Point{}, draw.Src)
	y := 0
	for _, p := range pages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		img, err := decodePNGFile(p)
		if err != nil {
			return nil, unreadablePDF(fmt.Errorf("decoding a drawn page: %w", err))
		}
		b := img.Bounds()
		draw.Draw(stack, image.Rect(0, y, b.Dx(), y+b.Dy()), img, b.Min, draw.Src)
		y += b.Dy()
	}

	var encoders []func(io.Writer) error
	if format == "jpeg" {
		for _, q := range exportImageJPEGQualities {
			q := q
			encoders = append(encoders, func(w io.Writer) error { return jpeg.Encode(w, stack, &jpeg.Options{Quality: q}) })
		}
	} else {
		enc := &png.Encoder{CompressionLevel: png.BestCompression}
		encoders = []func(io.Writer) error{
			func(w io.Writer) error { return enc.Encode(w, stack) },
			func(w io.Writer) error { return enc.Encode(w, toColourPalette(stack)) },
			func(w io.Writer) error { return enc.Encode(w, toGreys16(stack)) },
		}
	}
	var tries [][]byte
	for _, encode := range encoders {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		if err := encode(&buf); err != nil {
			return nil, err
		}
		tries = append(tries, buf.Bytes())
		if buf.Len() <= maxBytes {
			break
		}
	}
	return tries, nil
}

// imagesOnlyPDFs writes a PDF of one JPEG per page, each page at its original
// long side in points, at each JPEG step, best first. It stops at the first
// result that fits. The pages are decoded one at a time, so the heap holds one
// page, never the whole document.
func imagesOnlyPDFs(ctx context.Context, pages []string, longSidesPt []float64, maxBytes int) ([][]byte, error) {
	var tries [][]byte
	for _, q := range exportImageJPEGQualities {
		pdf := &gopdf.GoPdf{}
		pdf.Start(gopdf.Config{PageSize: *gopdf.PageSizeA4})
		for i, p := range pages {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			img, err := decodePNGFile(p)
			if err != nil {
				return nil, unreadablePDF(fmt.Errorf("decoding a drawn page: %w", err))
			}
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: q}); err != nil {
				return nil, err
			}
			b := img.Bounds()
			scale := longSidesPt[i] / float64(max(b.Dx(), b.Dy()))
			rect := &gopdf.Rect{W: float64(b.Dx()) * scale, H: float64(b.Dy()) * scale}
			pdf.AddPageWithOption(gopdf.PageOption{PageSize: rect})
			holder, err := gopdf.ImageHolderByBytes(buf.Bytes())
			if err != nil {
				return nil, err
			}
			if err := pdf.ImageByHolder(holder, 0, 0, rect); err != nil {
				return nil, err
			}
		}
		out := pdf.GetBytesPdf()
		tries = append(tries, out)
		if len(out) <= maxBytes {
			break
		}
	}
	return tries, nil
}

// colourPalette is a 6x6x6 colour cube (216 colours) and a ramp of 40 greys:
// 256 colours, where a page's text and its anti-aliased edges, which are
// grey, keep 40 steps instead of the cube's six.
var colourPalette = func() color.Palette {
	p := make(color.Palette, 0, 256)
	for r := 0; r < 6; r++ {
		for g := 0; g < 6; g++ {
			for b := 0; b < 6; b++ {
				p = append(p, color.RGBA{uint8(r * 51), uint8(g * 51), uint8(b * 51), 255})
			}
		}
	}
	for i := 0; i < 40; i++ {
		v := uint8(i * 255 / 39)
		p = append(p, color.RGBA{v, v, v, 255})
	}
	return p
}()

// toColourPalette maps each pixel to colourPalette in constant time: a
// near-grey pixel to the grey ramp, any other to the nearest cube colour.
// draw.Draw would search all 256 colours for each pixel, which on a 30 MP
// stack runs for seconds.
func toColourPalette(src *image.RGBA) *image.Paletted {
	b := src.Bounds()
	dst := image.NewPaletted(b, colourPalette)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			o := src.PixOffset(x, y)
			r, g, bl := int(src.Pix[o]), int(src.Pix[o+1]), int(src.Pix[o+2])
			var idx int
			if max(r, g, bl)-min(r, g, bl) < 16 {
				idx = 216 + ((r+g+bl)/3*39+127)/255
			} else {
				idx = ((r+25)/51)*36 + ((g+25)/51)*6 + (bl+25)/51
			}
			dst.Pix[dst.PixOffset(x, y)] = uint8(idx)
		}
	}
	return dst
}

var greys16 = func() color.Palette {
	p := make(color.Palette, 16)
	for i := range p {
		v := uint8(i * 17)
		p[i] = color.RGBA{v, v, v, 255}
	}
	return p
}()

// toGreys16 maps each pixel to 16 greys by its luminance: the PNG encoder
// then writes 4 bits a pixel.
func toGreys16(src *image.RGBA) *image.Paletted {
	b := src.Bounds()
	dst := image.NewPaletted(b, greys16)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			o := src.PixOffset(x, y)
			lum := (299*int(src.Pix[o]) + 587*int(src.Pix[o+1]) + 114*int(src.Pix[o+2])) / 1000
			dst.Pix[dst.PixOffset(x, y)] = uint8((lum + 8) / 17)
		}
	}
	return dst
}

// exportImageFileName is the served file's name for format.
func exportImageFileName(format string) string {
	return exportImageFileBase + "." + exportImageFormats[format].ext
}
