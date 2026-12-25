package native

import (
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// uiFont holds the metrics of a committed LVGL font: the advance of each glyph and the
// kerning of each pair, in 1/16 pixel, as lv_font_fmt_txt reads them.
type uiFont struct {
	advance    []int
	kerning    map[[2]int]int
	kernScale  int
	lineHeight int
}

func readUIFont(t *testing.T, name string) uiFont {
	t.Helper()
	source := readUISource(t, "fonts/"+name+".c")
	font := uiFont{
		kerning:    map[[2]int]int{},
		kernScale:  cInt(t, source, `\.kern_scale = (\d+)`),
		lineHeight: cInt(t, source, `\.line_height = (\d+)`),
	}
	// The glyphs start at the space, as the one character map of these fonts says.
	if !strings.Contains(source, ".range_start = 32, .range_length = 95, .glyph_id_start = 1,") {
		t.Fatalf("%s has another character map than the one this test reads", name)
	}
	for _, match := range regexp.MustCompile(`\.adv_w = (\d+)`).FindAllStringSubmatch(source, -1) {
		advance, _ := strconv.Atoi(match[1])
		font.advance = append(font.advance, advance)
	}
	pairs := cInts(t, source, "kern_pair_glyph_ids[] =")
	values := cInts(t, source, "kern_pair_values[] =")
	if len(pairs) != 2*len(values) {
		t.Fatalf("%s has %d kerning pairs for %d values", name, len(pairs)/2, len(values))
	}
	for i, value := range values {
		font.kerning[[2]int{pairs[2*i], pairs[2*i+1]}] = value
	}
	return font
}

// glyphWidth is the width LVGL gives a character that is followed by next (0 for none).
func (f uiFont) glyphWidth(char, next byte) int {
	glyph := int(char) - 32 + 1
	kerning := 0
	if next != 0 {
		kerning = (f.kerning[[2]int{glyph, int(next) - 32 + 1}] * f.kernScale) >> 4
	}
	return (f.advance[glyph] + kerning + 8) >> 4
}

func readUISource(t *testing.T, name string) string {
	t.Helper()
	source, err := os.ReadFile("eez/src/ui/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(source)
}

func cInt(t *testing.T, source, pattern string) int {
	t.Helper()
	match := regexp.MustCompile(pattern).FindStringSubmatch(source)
	if match == nil {
		t.Fatalf("%q is not in the source", pattern)
	}
	value, _ := strconv.Atoi(match[1])
	return value
}

// cInts reads the numbers of the array that is declared with the given text.
func cInts(t *testing.T, source, declaration string) []int {
	t.Helper()
	_, rest, found := strings.Cut(source, declaration)
	if !found {
		t.Fatalf("%q is not in the source", declaration)
	}
	_, rest, _ = strings.Cut(rest, "{")
	body, _, _ := strings.Cut(rest, "}")
	var values []int
	for _, number := range regexp.MustCompile(`-?\d+`).FindAllString(body, -1) {
		value, _ := strconv.Atoi(number)
		values = append(values, value)
	}
	return values
}

// uiObject is one object of a screen in screens.c, with what the screen sets on it.
type uiObject struct {
	parent        *uiObject
	depth         int
	name          string
	width, height string
	pad           map[string]int
	longMode      string
}

// readUIScreen reads the objects of a screen from the function that creates it. Each
// object is created in a block of its own inside the block of its parent.
func readUIScreen(t *testing.T, screen string) map[string]*uiObject {
	t.Helper()
	_, body, found := strings.Cut(readUISource(t, "screens.c"), "void create_screen_"+screen+"() {")
	if !found {
		t.Fatalf("screens.c does not create %s", screen)
	}
	body, _, _ = strings.Cut(body, "\nvoid ")

	var (
		named   = map[string]*uiObject{}
		current *uiObject
		depth   = 1
		set     = regexp.MustCompile(`^lv_obj_set_style_pad_(left|right|top|bottom)\(obj, (\d+),`)
		size    = regexp.MustCompile(`^lv_obj_set_size\(obj, (.+), ([^,]+)\);$`)
		name    = regexp.MustCompile(`^objects\.(\w+) = obj;$`)
		long    = regexp.MustCompile(`^lv_label_set_long_mode\(obj, (\w+)\);$`)
	)
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		depth -= strings.Count(line, "}")
		for current != nil && current.depth > depth {
			current = current.parent
		}
		switch {
		case strings.HasPrefix(line, "lv_obj_t *obj = "):
			current = &uiObject{parent: current, depth: depth, pad: map[string]int{}}
		case current == nil:
		case set.MatchString(line):
			match := set.FindStringSubmatch(line)
			current.pad[match[1]], _ = strconv.Atoi(match[2])
		case size.MatchString(line):
			match := size.FindStringSubmatch(line)
			current.width, current.height = match[1], match[2]
		case name.MatchString(line):
			current.name = name.FindStringSubmatch(line)[1]
			named[current.name] = current
		case long.MatchString(line):
			current.longMode = long.FindStringSubmatch(line)[1]
		}
		depth += strings.Count(line, "{")
	}
	return named
}

// The page is 300x240 and has no room to spare: the code is set in the 30 pixel font and
// must stay on one line, and a long host must not push it off the page.
func TestCloudEnrollmentScreenFitsTheDisplay(t *testing.T) {
	objects := readUIScreen(t, "cloud_enrollment_screen")
	screen, container := objects["cloud_enrollment_screen"], objects["cloud_enrollment_container"]
	host, code := objects["cloud_enrollment_host"], objects["cloud_enrollment_code"]
	if screen == nil || container == nil || host == nil || code == nil {
		t.Fatal("the screen, its container or its labels are not in screens.c")
	}
	if screen.width != "300" || screen.height != "240" {
		t.Fatalf("the screen is %sx%s, want 300x240", screen.width, screen.height)
	}

	// The padding of the screen comes from its style. A rotated display swaps left and
	// right, which leaves the same width.
	_, style, _ := strings.Cut(readUISource(t, "styles.c"), "void init_style_flex_screen_MAIN_DEFAULT(lv_style_t *style) {")
	style, _, _ = strings.Cut(style, "}")
	width := 300 - cInt(t, style, `lv_style_set_pad_left\(style, (\d+)\)`) - cInt(t, style, `lv_style_set_pad_right\(style, (\d+)\)`)
	height := 240 - cInt(t, style, `lv_style_set_pad_top\(style, (\d+)\)`) - cInt(t, style, `lv_style_set_pad_bottom\(style, (\d+)\)`)

	// Every object between the screen and the code takes the whole width of its parent,
	// less its own padding.
	if code.width != "LV_PCT(100)" {
		t.Fatalf("the code label is %s wide, want the whole width", code.width)
	}
	for object := code.parent; object != screen; object = object.parent {
		if object == nil {
			t.Fatal("the code label is not on the screen")
		}
		if object.width != "LV_PCT(100)" {
			t.Fatalf("an object around the code label is %s wide, want the whole width", object.width)
		}
		width -= object.pad["left"] + object.pad["right"]
	}

	// The widest code any enrollment can show: for each place, the widest way to get
	// there, with the kerning of each pair.
	const alphabet = "BCDFGHJKLMNPQRSTVWXZ"
	bold := readUIFont(t, "ui_font_font_bold30")
	widest := map[byte]int{}
	for i := 0; i < len(alphabet); i++ {
		widest[alphabet[i]] = 0
	}
	for _, place := range "XXX-XXXX" {
		chars := alphabet
		if place == '-' {
			chars = "-"
		}
		next := map[byte]int{}
		for i := 0; i < len(chars); i++ {
			for previous, before := range widest {
				next[chars[i]] = max(next[chars[i]], before+bold.glyphWidth(previous, chars[i]))
			}
		}
		widest = next
	}
	codeWidth := 0
	for last, before := range widest {
		codeWidth = max(codeWidth, before+bold.glyphWidth(last, 0))
	}
	if codeWidth > width {
		t.Errorf("the widest code needs %d pixels and the label has %d", codeWidth, width)
	}

	// The host is one line that ends in dots when it is too long, so its height is known.
	book := readUIFont(t, "ui_font_font_book18")
	hostHeight, err := strconv.Atoi(host.height)
	if host.longMode != "LV_LABEL_LONG_DOT" || err != nil || hostHeight < book.lineHeight || hostHeight >= 2*book.lineHeight {
		t.Errorf("the host label has long mode %q and height %s, want one line of %d pixels that ends in dots",
			host.longMode, host.height, book.lineHeight)
	}

	// The headline, the host and the code fit in the container without scrolling. The
	// rows between them come from the theme and are not counted: they have the rest.
	if container.height != "LV_PCT(80)" || code.height != "LV_SIZE_CONTENT" {
		t.Fatalf("the container is %s high and the code label %s: this test reads another layout", container.height, code.height)
	}
	headline := readUIFont(t, "ui_font_font_book20")
	labels := headline.lineHeight + hostHeight + code.pad["top"] + bold.lineHeight
	if room := height * 80 / 100; labels > room {
		t.Errorf("the labels need %d pixels and the container has %d", labels, room)
	}
}

// The home screen has no room to spare: the line with the code fits when the IPv6 or the MAC
// address is not there.
func TestHomeScreenHasRoomForTheCloudCode(t *testing.T) {
	objects := readUIScreen(t, "home_screen")
	container, address, code := objects["home_info_container"], objects["home_info_ipv4_addr"], objects["home_info_cloud_code"]
	if container == nil || address == nil || code == nil || code.parent != container {
		t.Fatal("the line with the code is not with the addresses of the home screen")
	}
	if container.height != "LV_PCT(47)" || code.height != "LV_SIZE_CONTENT" {
		t.Fatalf("the container is %s high and the line %s: this test reads another layout", container.height, code.height)
	}
	_, style, _ := strings.Cut(readUISource(t, "styles.c"), "void init_style_flex_screen_MAIN_DEFAULT(lv_style_t *style) {")
	style, _, _ = strings.Cut(style, "}")
	width := 300 - cInt(t, style, `lv_style_set_pad_left\(style, (\d+)\)`) - cInt(t, style, `lv_style_set_pad_right\(style, (\d+)\)`)
	height := (240 - cInt(t, style, `lv_style_set_pad_top\(style, (\d+)\)`) - cInt(t, style, `lv_style_set_pad_bottom\(style, (\d+)\)`)) * 47 / 100

	// The rows between the lines come from the theme, which gives a small display 8 pixels.
	const row = 8
	line := readUIFont(t, "ui_font_font_book16")
	address4 := readUIFont(t, "ui_font_font_bold30").lineHeight
	if needed := address4 + 2*(row+line.lineHeight); needed > height {
		t.Errorf("the lines need %d pixels and the container has %d", needed, height)
	}
	if address4+3*(row+line.lineHeight) <= height {
		t.Error("there is room for four lines: the MAC address does not have to go")
	}

	// The panel is 240x300. Turned by 90 or 270 the page is 300 wide, at 0 and 180 it is 240
	// wide, with the same padding. The app has a text for each (cloudEnrollmentHomeText).
	for before, width := range map[string]int{"Cloud code: ": width, "Code ": width - 60} {
		for _, char := range "BCDFGHJKLMNPQRSTVWXZ" {
			text := before + strings.Repeat(string(char), 4) + "-" + strings.Repeat(string(char), 4)
			needed := 0
			for i := range len(text) {
				next := byte(0)
				if i+1 < len(text) {
					next = text[i+1]
				}
				needed += line.glyphWidth(text[i], next)
			}
			if needed > width {
				t.Errorf("%q needs %d pixels and the line has %d", text, needed, width)
			}
		}
	}
}
