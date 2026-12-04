package handlers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"
)

// PDF text extraction for the N26 import (system_3 #9812). The text layer is
// read with poppler's pdftotext (-layout keeps the template's two-column
// label/value rows on one line), run as a subprocess so a malformed PDF can
// at worst kill the child, never the server; the child's memory and what the
// server holds of its output are capped too (system_3 #13308). The pure-Go candidates could not
// decode these files' font cmaps at all — the evaluation is in
// docs/DECISIONS.md ("PDF text extraction for the N26 import").

const (
	// n26ExtractTimeout bounds one pdftotext run; the files are one or a few
	// pages, so a run that needs longer is stuck, not large.
	n26ExtractTimeout = 10 * time.Second

	// maxN26PDFBytes bounds one uploaded PDF, same cap as the PayPal CSV
	// import. The real confirmations are ~180 KB.
	maxN26PDFBytes = 5 << 20

	// maxN26FilesPerRequest bounds one parse request; the operator's batch is
	// five files, and a bigger upload is better split anyway.
	maxN26FilesPerRequest = 10

	// maxN26PDFPages and maxN26TextBytes bound the extractor explicitly
	// rather than leaving the timeout as the only brake on a crafted
	// many-page PDF (security review N1, #9812 c60279). A confirmation is
	// one page; statements are a handful.
	maxN26PDFPages  = 20
	maxN26TextBytes = 1 << 20
)

var errNotAPDF = errors.New("the file is not a PDF")

// ExtractN26PDFText returns the PDF's text layer via `pdftotext -layout`.
// pdftotext needs a seekable input, so the bytes go through a temp file that
// is removed before returning.
func ExtractN26PDFText(data []byte) (string, error) {
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		return "", errNotAPDF
	}
	tmp, err := os.CreateTemp("", "n26-import-*.pdf")
	if err != nil {
		return "", fmt.Errorf("temp file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", fmt.Errorf("temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("temp file: %w", err)
	}

	// The run is the export's (runPopplerWith): under popplerMemoryCapKB, with
	// a minimal environment (security review N2, #9812 c60279), stderr held to
	// its first 4 KiB and watched for "Out of memory", and stdout refused as
	// soon as it passes maxN26TextBytes. A PDF of junk operators made this
	// pdftotext print 83 MB of stderr in 10 s, all of it held in the server
	// (system_3 #13308).
	out, err := runPopplerWith(context.Background(), n26ExtractTimeout, maxN26TextBytes,
		"pdftotext", "-layout", "-l", strconv.Itoa(maxN26PDFPages), tmp.Name(), "-")
	if errors.Is(err, errPopplerTimeout) {
		return "", fmt.Errorf("pdftotext timed out after %s", n26ExtractTimeout)
	}
	if err != nil {
		return "", err
	}
	return string(out), nil
}
