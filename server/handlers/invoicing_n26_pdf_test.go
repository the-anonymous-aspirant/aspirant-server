package handlers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The N26 import's pdftotext runs as the export's poppler tools do (system_3
// #13308): under the memory cap, with stderr held to its head, and with
// stdout refused as soon as it passes maxN26TextBytes. Each test below runs
// a stand-in pdftotext through popplerDir and fails with its guard removed.

// standInPdftotext points popplerDir at a pdftotext that runs script.
func standInPdftotext(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pdftotext"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	oldDir := popplerDir
	popplerDir = dir
	t.Cleanup(func() { popplerDir = oldDir })
}

var minimalPDF = []byte("%PDF-1.4\n%%EOF\n")

// Without the cap script the stand-in reads "unlimited".
func TestExtractN26PDFText_RunsUnderTheMemoryCap(t *testing.T) {
	standInPdftotext(t, "echo \"address space limit: $(ulimit -v)\" >&2\nexit 1\n")
	_, err := ExtractN26PDFText(minimalPDF)
	if err == nil {
		t.Fatal("the stand-in failed, but the extract did not")
	}
	if want := fmt.Sprintf("address space limit: %d", popplerMemoryCapKB); !strings.Contains(err.Error(), want) {
		t.Errorf("the cause %q does not show the cap %q", err, want)
	}
}

// A PDF of junk operators made pdftotext print 83 MB of syntax errors. Only
// the 4 KiB head is held, so the cause the import logs stays short; with the
// whole stream held it is a megabyte long and this test fails.
func TestExtractN26PDFText_StderrIsHeldToItsHead(t *testing.T) {
	standInPdftotext(t, "yes \"Syntax Error (12): Unknown operator 'zz'\" | head -c 1048576 >&2\nexit 1\n")
	_, err := ExtractN26PDFText(minimalPDF)
	if err == nil {
		t.Fatal("the stand-in failed, but the extract did not")
	}
	if n := len(err.Error()); n > 5<<10 {
		t.Errorf("the cause is %d bytes; want the 4 KiB head and the tool's exit, under 5 KiB", n)
	}
	if !strings.Contains(err.Error(), "Unknown operator") {
		t.Errorf("the cause does not carry the head of stderr: %.300s", err)
	}
}

// An "Out of memory" past the kept head is still found, and the run refused.
func TestExtractN26PDFText_OutOfMemoryPastTheHeadIsRefused(t *testing.T) {
	standInPdftotext(t, "yes \"Syntax Error (12): Unknown operator 'zz'\" | head -c 1048576 >&2\necho 'Out of memory' >&2\necho 'Überweisung'\nexit 0\n")
	_, err := ExtractN26PDFText(minimalPDF)
	if err == nil || !strings.Contains(err.Error(), "memory cap") {
		t.Errorf("err = %.300v; want the run refused for its memory cap", err)
	}
}

// A text layer past maxN26TextBytes is refused while it is read: the
// stand-in writes without end, and the run is ended at the bound, well
// before the 10 s timeout. Checked only after the run, it ends at the
// timeout, and this test fails.
func TestExtractN26PDFText_OverLongTextIsRefusedWhileRead(t *testing.T) {
	standInPdftotext(t, "exec yes 'Betrag 120,00 EUR Verwendungszweck Rechnung'\n")
	start := time.Now()
	_, err := ExtractN26PDFText(minimalPDF)
	took := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("more than %d bytes", maxN26TextBytes)) {
		t.Fatalf("err = %v; want the text refused past %d bytes", err, maxN26TextBytes)
	}
	if took > n26ExtractTimeout/2 {
		t.Errorf("the refusal took %s; the run should end at the bound, not near the %s timeout", took, n26ExtractTimeout)
	}
}

// A text layer within the bound is returned as written.
func TestExtractN26PDFText_ReturnsTheText(t *testing.T) {
	standInPdftotext(t, "printf 'Überweisung\\n  Betrag   120,00 EUR\\n'\n")
	text, err := ExtractN26PDFText(minimalPDF)
	if err != nil || text != "Überweisung\n  Betrag   120,00 EUR\n" {
		t.Errorf("got %q, %v", text, err)
	}
}

// Bytes that are not a PDF never reach the tool.
func TestExtractN26PDFText_NotAPDFIsRefusedBeforeAnyRun(t *testing.T) {
	standInPdftotext(t, "echo ran >&2\nexit 1\n")
	if _, err := ExtractN26PDFText([]byte("id,amount\n")); err != errNotAPDF {
		t.Errorf("err = %v; want errNotAPDF", err)
	}
}
