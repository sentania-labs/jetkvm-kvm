package native

import "testing"

func (f uiFont) textWidth(text string) int {
	width := 0
	for i := range len(text) {
		next := byte(0)
		if i+1 < len(text) {
			next = text[i+1]
		}
		width += f.glyphWidth(text[i], next)
	}
	return width
}

// A pairing shows its code on the enrollment page, with another headline and the address
// that asked in the place of the host. The headline is as wide as its text.
func TestCloudPairingTextsFitTheEnrollmentPage(t *testing.T) {
	objects := readUIScreen(t, "cloud_enrollment_screen")
	headline, code := objects["cloud_enrollment_headline"], objects["cloud_enrollment_code"]
	if headline == nil || code == nil || headline.parent != code.parent {
		t.Fatal("the headline is not next to the code in screens.c")
	}
	// The width of the labels, as TestCloudEnrollmentScreenFitsTheDisplay derives it.
	const width = 228

	for _, text := range []string{"Enter this code at", "Cloud code, asked by"} {
		if got := readUIFont(t, "ui_font_font_book20").textWidth(text); got > width {
			t.Errorf("the headline %q needs %d pixels and the page has %d", text, got, width)
		}
	}
	if got := readUIFont(t, "ui_font_font_book18").textWidth("255.255.255.255"); got > width {
		t.Errorf("an IPv4 address needs %d pixels and the page has %d", got, width)
	}
}
