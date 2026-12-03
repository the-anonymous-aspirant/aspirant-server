package invoicing_pdf

import (
	"image"
	"strings"
	"testing"
)

// system_3 #12331: the pixel cap is what bounds a logo decode's memory, and
// 25 MP let one 16-bit PNG take about 290 MB of heap. The cap is now 16 MP
// (4000×4000), refused from the header like every other pixel cap.

func TestNormalizeLogo_PixelCapIs16Megapixels(t *testing.T) {
	if MaxLogoMegapixels != 16 {
		t.Fatalf("MaxLogoMegapixels = %d, want 16", MaxLogoMegapixels)
	}
	// One row over 4000×4000. The file is a 1×1 PNG whose header claims the
	// size, so a refusal that came from decoding would read "could not be
	// read", not the pixel sentence.
	_, err := NormalizeLogo(hugeHeaderPNG(t, 4001, 4000))
	le, ok := err.(*LogoError)
	if !ok {
		t.Fatalf("4001×4000: got %v, want a LogoError", err)
	}
	if le.Code != LogoTooManyPixels || le.Width != 4001 || le.Height != 4000 {
		t.Fatalf("4001×4000: got %q %d×%d, want %q 4001×4000", le.Code, le.Width, le.Height, LogoTooManyPixels)
	}
	if !strings.Contains(le.Error(), "16 megapixels") {
		t.Errorf("message %q does not name 16 megapixels", le.Error())
	}
}

// A 16-bit RGBA PNG exactly at the cap is the largest decode the server now
// does, and it is accepted.
func TestNormalizeLogo_Accepts16BitPNGAtThePixelCap(t *testing.T) {
	img := image.NewRGBA64(image.Rect(0, 0, 4000, 4000))
	for i := range img.Pix {
		img.Pix[i] = 0xff // opaque white: all ink, and it compresses to little
	}
	raw := encodePNG(t, img)
	if len(raw) > MaxLogoBytes {
		t.Fatalf("fixture is %d bytes, over the byte cap", len(raw))
	}
	l, err := NormalizeLogo(raw)
	if err != nil {
		t.Fatalf("4000×4000 16-bit PNG: %v", err)
	}
	if l.Width != LogoOutputMaxPx || l.Height != LogoOutputMaxPx {
		t.Errorf("normalized to %d×%d, want %d×%d", l.Width, l.Height, LogoOutputMaxPx, LogoOutputMaxPx)
	}
}
