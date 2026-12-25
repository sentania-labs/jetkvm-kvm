//go:build cgo

package stilltest

import (
	"encoding/binary"
	"encoding/json"
	"hash/fnv"
	"os"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/native"
)

type yuv struct{ y, u, v byte }

var (
	white = yuv{235, 128, 128}
	black = yuv{16, 128, 128}
	// Limited-range BT.709, as a 1080p source sends it.
	red709  = yuv{63, 102, 240}
	blue709 = yuv{32, 240, 118}
	// Limited-range BT.601, as a source below 720 lines sends it.
	red601 = yuv{81, 90, 240}
)

// picture makes a YUYV frame; color tells the color of each pixel pair.
func picture(width, height, stride int, color func(x, y int) yuv) []byte {
	frame := make([]byte, stride*height)
	for i := range frame {
		frame[i] = 0xEB
	}
	for y := range height {
		for x := 0; x+1 < width; x += 2 {
			c := color(x, y)
			copy(frame[y*stride+x*2:], []byte{c.y, c.u, c.y, c.v})
		}
		if width%2 == 1 {
			c := color(width-1, y)
			copy(frame[y*stride+(width-1)*2:], []byte{c.y, c.u})
		}
	}
	return frame
}

func uniform(c yuv) func(int, int) yuv {
	return func(int, int) yuv { return c }
}

func rgb(pixel uint16) [3]int {
	return [3]int{int(pixel >> 11), int(pixel >> 5 & 0x3f), int(pixel & 0x1f)}
}

func expectPixel(t *testing.T, still []uint16, x, y int, want [3]int) {
	t.Helper()
	got := rgb(still[y*stillWidth+x])
	for i := range got {
		if got[i] < want[i]-1 || got[i] > want[i]+1 {
			t.Errorf("pixel %d,%d is r%d g%d b%d, want r%d g%d b%d", x, y, got[0], got[1], got[2], want[0], want[1], want[2])
			return
		}
	}
}

var (
	rgbWhite = [3]int{31, 63, 31}
	rgbBlack = [3]int{0, 0, 0}
	rgbRed   = [3]int{31, 0, 0}
	rgbBlue  = [3]int{0, 0, 31}
)

func TestStillOfA1080pFrameFillsThePage(t *testing.T) {
	for name, c := range map[string]struct {
		color yuv
		want  [3]int
	}{
		"white": {white, rgbWhite},
		"black": {black, rgbBlack},
		"red":   {red709, rgbRed},
		"blue":  {blue709, rgbBlue},
	} {
		still := sample(picture(1920, 1080, 1920*2, uniform(c.color)), 1920*2, 1920, 1080)
		for _, at := range [][2]int{{0, 0}, {299, 0}, {150, 84}, {0, 167}, {299, 167}} {
			expectPixel(t, still, at[0], at[1], c.want)
		}
		if t.Failed() {
			t.Fatalf("%s frame", name)
		}
	}
}

func TestStillKeepsLeftRightTopAndBottom(t *testing.T) {
	quarters := func(x, y int) yuv {
		switch {
		case x < 960 && y < 540:
			return white
		case x >= 960 && y < 540:
			return red709
		case x < 960:
			return blue709
		}
		return black
	}
	still := sample(picture(1920, 1080, 1920*2, quarters), 1920*2, 1920, 1080)
	expectPixel(t, still, 20, 10, rgbWhite)
	expectPixel(t, still, 148, 82, rgbWhite)
	expectPixel(t, still, 152, 10, rgbRed)
	expectPixel(t, still, 280, 82, rgbRed)
	expectPixel(t, still, 20, 86, rgbBlue)
	expectPixel(t, still, 148, 160, rgbBlue)
	expectPixel(t, still, 280, 160, rgbBlack)
}

func TestStillOfANarrowFrameHasBlackBarsAtTheSides(t *testing.T) {
	// 1024x768 is 224 pixels wide at 168 lines: 38 pixels of bar on each side.
	still := sample(picture(1024, 768, 1024*2, uniform(white)), 1024*2, 1024, 768)
	for _, x := range []int{0, 37, 262, 299} {
		expectPixel(t, still, x, 84, rgbBlack)
	}
	for _, x := range []int{38, 150, 261} {
		expectPixel(t, still, x, 0, rgbWhite)
		expectPixel(t, still, x, 167, rgbWhite)
	}
}

func TestStillOfAWideFrameHasBlackBarsAboveAndBelow(t *testing.T) {
	// 2560x1080 is 126 lines high at 300 pixels: 21 lines of bar above and below.
	still := sample(picture(2560, 1080, 2560*2, uniform(white)), 2560*2, 2560, 1080)
	for _, y := range []int{0, 20, 147, 167} {
		expectPixel(t, still, 150, y, rgbBlack)
	}
	for _, y := range []int{21, 84, 146} {
		expectPixel(t, still, 0, y, rgbWhite)
		expectPixel(t, still, 299, y, rgbWhite)
	}
}

func TestStillReadsRowsAtTheStrideOfTheCapture(t *testing.T) {
	// The bytes between the end of a row and the next row are white here;
	// none of them may reach the still.
	stride := 1080*2 + 64
	still := sample(picture(1080, 720, stride, uniform(black)), stride, 1080, 720)
	for i, pixel := range still {
		if pixel != 0 {
			t.Fatalf("pixel %d,%d is %#04x, want black", i%stillWidth, i/stillWidth, pixel)
		}
	}
}

func TestStillOfAFrameBelow720LinesUsesBT601(t *testing.T) {
	still := sample(picture(640, 480, 640*2, uniform(red601)), 640*2, 640, 480)
	expectPixel(t, still, 150, 84, rgbRed)
}

func TestStillOfAnOddWidthStaysInsideTheFrame(t *testing.T) {
	// The last pixel of an odd width has half a pixel pair. Each row
	// begins with red, so a read past the end of a row would color the
	// right edge, and the frame ends where memory cannot be read, so a
	// read past the last row stops the test.
	const width, height = 1365, 768
	frame := picture(width, height, width*2, func(x, _ int) yuv {
		if x < 2 {
			return red709
		}
		return black
	})
	still, ok := sampleGuarded(frame, width*2, width, height)
	if !ok {
		t.Fatal("the sampler refused a frame that fits")
	}
	for y := range stillHeight {
		if pixel := still[y*stillWidth+stillWidth-1]; pixel != 0 {
			t.Fatalf("pixel %d,%d is %#04x, want black", stillWidth-1, y, pixel)
		}
	}
	if pixel := still[84*stillWidth]; rgb(pixel)[0] == 0 {
		t.Fatalf("pixel 0,84 is %#04x, want some red", pixel)
	}
}

func TestStillReadsNoByteAfterTheLastPixel(t *testing.T) {
	// The capture buffer has rows of 1928 pixels for a width of 1920; the
	// last row ends with its last pixel.
	const width, height, stride = 1920, 1080, 1928 * 2
	whole := picture(width, height, stride, uniform(white))
	fits := whole[:(height-1)*stride+width*2]
	still, ok := sampleGuarded(fits, stride, width, height)
	if !ok {
		t.Fatal("the sampler refused a frame that fits")
	}
	expectPixel(t, still, 299, 167, rgbWhite)

	for name, short := range map[string][]byte{
		"one byte short":   fits[:len(fits)-1],
		"one row short":    fits[:len(fits)-stride],
		"half the picture": fits[:len(fits)/2],
		"one byte":         fits[:1],
	} {
		still, ok := sampleGuarded(short, stride, width, height)
		if ok {
			t.Errorf("%s: the sampler took a frame that does not fit", name)
		}
		for _, pixel := range still {
			if pixel != 0 {
				t.Fatalf("%s: the still is not black", name)
			}
		}
	}
}

func TestStillOfAFrameThatIsSmallerThanThePage(t *testing.T) {
	still := sample(picture(160, 90, 160*2, uniform(white)), 160*2, 160, 90)
	expectPixel(t, still, 0, 0, rgbWhite)
	expectPixel(t, still, 299, 167, rgbWhite)
}

func TestStillIsBlackForAFrameItCannotRead(t *testing.T) {
	frame := picture(1920, 1080, 1920*2, uniform(white))
	for name, still := range map[string][]uint16{
		"stride below the width": sample(frame, 1920, 1920, 1080),
		"no width":               sample(frame, 1920*2, 0, 1080),
		"no height":              sample(frame, 1920*2, 1920, 0),
	} {
		for _, pixel := range still {
			if pixel != 0 {
				t.Fatalf("%s: the still is not black", name)
			}
		}
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestStillGoesFromTheCaptureToTheCallerAndThenToTheDisplay(t *testing.T) {
	frame := picture(1280, 720, 1280*2, uniform(white))

	if got := take(20); got.ok {
		t.Fatal("a still came without a frame")
	}
	if wanted() {
		t.Fatal("a still is wanted after the caller gave up")
	}

	done := make(chan taken, 1)
	go func() { done <- take(5000) }()
	waitFor(t, "the caller never asked for a still", wanted)
	offer(frame, 1280*2, 1280, 720)
	first := <-done
	if !first.ok || first.id == 0 || first.width != 1280 || first.height != 720 {
		t.Fatalf("the caller got %+v, want a still of 1280x720 with a number", first)
	}

	// A frame that nobody asked for makes no still.
	offer(picture(1280, 720, 1280*2, uniform(red709)), 1280*2, 1280, 720)
	if _, ok := show(0); ok {
		t.Fatal("the display got a still without a number")
	}
	still, ok := show(first.id)
	if !ok {
		t.Fatal("the display got no still")
	}
	expectPixel(t, still, 150, 84, rgbWhite)

	// A later still replaces it: the display cannot show the old number.
	go func() { done <- take(5000) }()
	waitFor(t, "the caller never asked for a second still", wanted)
	offer(picture(1280, 720, 1280*2, uniform(red709)), 1280*2, 1280, 720)
	second := <-done
	if !second.ok || second.id == first.id {
		t.Fatalf("the second still is %+v, the first was %+v", second, first)
	}
	if _, ok := show(first.id); ok {
		t.Fatal("the display showed a still that a later one has replaced")
	}
	still, ok = show(second.id)
	if !ok {
		t.Fatal("the display got no second still")
	}
	expectPixel(t, still, 150, 84, rgbRed)
}

func TestStillOfAFrameThatDoesNotFitIsNotHandedOver(t *testing.T) {
	frame := picture(1280, 720, 1280*2, uniform(white))
	done := make(chan taken, 1)
	go func() { done <- take(300) }()
	waitFor(t, "the caller never asked for a still", wanted)
	offer(frame[:len(frame)-1], 1280*2, 1280, 720)
	if got := <-done; got.ok {
		t.Fatalf("the caller got %+v from a frame that does not fit", got)
	}
}

func TestStillIsForTheCallerThatWaitedWhenTheSamplingBegan(t *testing.T) {
	white720 := picture(1280, 720, 1280*2, uniform(white))
	red720 := picture(1280, 720, 1280*2, uniform(red709))

	// The capture thread samples a frame for a first caller and is held
	// before the hand-over. The first caller gives up meanwhile.
	holdOffers(true)
	t.Cleanup(func() { holdOffers(false) })
	first := make(chan taken, 1)
	go func() { first <- take(200) }()
	waitFor(t, "the first caller never asked for a still", wanted)
	offered := make(chan struct{})
	go func() {
		offer(white720, 1280*2, 1280, 720)
		close(offered)
	}()
	waitFor(t, "the capture never sampled", offerIsHeld)
	if got := <-first; got.ok {
		t.Fatalf("the first caller got %+v while the capture was held", got)
	}

	// A second caller comes. The frame that was sampled for the first
	// caller is older than its request and must not answer it.
	second := make(chan taken, 1)
	go func() { second <- take(5000) }()
	waitFor(t, "the second caller never asked for a still", wanted)
	holdOffers(false)
	<-offered
	select {
	case got := <-second:
		t.Fatalf("the second caller got %+v from the frame of the first", got)
	case <-time.After(50 * time.Millisecond):
	}
	if !wanted() {
		t.Fatal("the second caller no longer waits for a still")
	}

	offer(red720, 1280*2, 1280, 720)
	got := <-second
	if !got.ok {
		t.Fatal("the second caller got no still from the next frame")
	}
	still, ok := show(got.id)
	if !ok {
		t.Fatal("the display got no still")
	}
	expectPixel(t, still, 150, 84, rgbRed)
}

func TestZoomRegionIsAQuarterOfTheWidthAndHeightOfTheFrame(t *testing.T) {
	whole := rect{0, 0, 1920, 1080}
	for name, c := range map[string]struct {
		width, height int
		view          view
		want          rect
	}{
		"not zoomed":              {1920, 1080, view{false, 500, 500}, whole},
		"the middle":              {1920, 1080, view{true, 960, 540}, rect{720, 405, 480, 270}},
		"the first pixel":         {1920, 1080, view{true, 0, 0}, rect{0, 0, 480, 270}},
		"near the left and top":   {1920, 1080, view{true, 239, 134}, rect{0, 0, 480, 270}},
		"just free of the edges":  {1920, 1080, view{true, 241, 136}, rect{1, 1, 480, 270}},
		"the last pixel":          {1920, 1080, view{true, 1919, 1079}, rect{1440, 810, 480, 270}},
		"a point after the frame": {1920, 1080, view{true, 1 << 30, 1 << 30}, rect{1440, 810, 480, 270}},
		"the right edge only":     {1920, 1080, view{true, 1900, 540}, rect{1440, 405, 480, 270}},
		"the tallest frame":       {1920, 1200, view{true, 960, 600}, rect{720, 450, 480, 300}},
		"1280x720":                {1280, 720, view{true, 640, 360}, rect{480, 270, 320, 180}},
		"1024x768":                {1024, 768, view{true, 512, 384}, rect{384, 288, 256, 192}},
		"800x600":                 {800, 600, view{true, 400, 300}, rect{300, 225, 200, 150}},
		"640x480":                 {640, 480, view{true, 320, 240}, rect{240, 180, 160, 120}},
		"an odd size":             {1365, 767, view{true, 1364, 0}, rect{1024, 0, 341, 191}},
		"four pixels":             {4, 4, view{true, 3, 3}, rect{3, 3, 1, 1}},
		"too small to divide":     {3, 3, view{true, 2, 2}, rect{2, 2, 1, 1}},
		"one row":                 {1920, 1, view{true, 960, 0}, rect{720, 0, 480, 1}},
		"no frame":                {0, 0, view{true, 5, 5}, rect{0, 0, 0, 0}},
	} {
		if got := region(c.width, c.height, c.view); got != c.want {
			t.Errorf("%s: the view %+v of a %dx%d frame is %+v, want %+v", name, c.view, c.width, c.height, got, c.want)
		}
	}
}

func TestZoomDivisorIsTheOneOfTheApp(t *testing.T) {
	if zoomDivisor != native.ConsoleStillZoomDivisor {
		t.Fatalf("the sampler divides by %d, the app by %d", zoomDivisor, native.ConsoleStillZoomDivisor)
	}
}

// luma is the green of a gray pixel: 0 black, 63 white.
func luma(pixel uint16) int { return rgb(pixel)[1] }

func TestZoomedStillKeepsEveryThinLine(t *testing.T) {
	// Lines of one pixel, as the strokes of a console font, in a part that
	// is 1.6 times the picture. Each of them shows, wherever it falls on
	// the pixels of the still, and with the same amount of light: nearest
	// neighbour loses three of eight.
	part := rect{720, 405, 480, 270}
	for phase := range 8 {
		column := part.x + 200 + phase
		row := part.y + 100 + phase
		for name, line := range map[string]struct {
			lit      func(x, y int) bool
			light    int // the sum over the still across the line
			across   func(still []uint16, i int) int
			pixels   int
			accuracy int
		}{
			// A column of one pixel is 300/480 of a pixel of the still.
			"a column": {func(x, _ int) bool { return x == column }, 39, func(still []uint16, i int) int { return luma(still[84*stillWidth+i]) }, stillWidth, 3},
			// A row is 168/270.
			"a row": {func(_, y int) bool { return y == row }, 39, func(still []uint16, i int) int { return luma(still[i*stillWidth+150]) }, stillHeight, 3},
		} {
			frame := make([]byte, 1920*2*1080)
			for y := range 1080 {
				for x := range 1920 {
					frame[y*1920*2+x*2], frame[y*1920*2+x*2+1] = 16, 128
					if line.lit(x, y) {
						frame[y*1920*2+x*2] = 235
					}
				}
			}
			still, _, ok := sampleRegion(frame, 1920*2, 1920, 1080, part)
			if !ok {
				t.Fatal("the sampler refused a part of the frame")
			}
			sum, lit := 0, 0
			for i := range line.pixels {
				sum += line.across(still, i)
				if line.across(still, i) > 0 {
					lit++
				}
			}
			if sum < line.light-line.accuracy || sum > line.light+line.accuracy || lit > 2 {
				t.Errorf("%s at phase %d: %d pixels with a light of %d in all, want at most 2 with %d", name, phase, lit, sum, line.light)
			}
		}
	}
}

func TestZoomedStillWeighsEachPixelByWhatIsCovered(t *testing.T) {
	// 480 columns in 300: the first pixel of the still covers the column 0
	// and 0.6 of the column 1, the second the rest of 1, 2 and 0.2 of 3.
	frame := picture(1920, 1080, 1920*2, func(x, _ int) yuv {
		if x >= 2 && x < 4 {
			return white
		}
		return black
	})
	still, _, ok := sampleRegion(frame, 1920*2, 1920, 1080, rect{0, 0, 480, 270})
	if !ok {
		t.Fatal("the sampler refused a part of the frame")
	}
	for x, want := range []int{0, 1200 * 63 / 1600, 800 * 63 / 1600, 0} {
		if got := luma(still[x]); got < want-1 || got > want+1 {
			t.Errorf("pixel %d has a light of %d, want %d", x, got, want)
		}
	}
}

func TestZoomedStillOfAnyFrameReadsOnlyThePart(t *testing.T) {
	// Every size of frame, the part at its first and at its last corner:
	// black inside, white around, and the frame ends at memory that cannot
	// be read. Colors change on even columns only, so the check is on the
	// brightness, which each pixel has for itself.
	sizes := [][2]int{{2, 1}, {3, 3}, {5, 7}, {8, 8}, {13, 9}, {640, 480}, {800, 600}, {1024, 768},
		{1152, 864}, {1280, 1024}, {1365, 767}, {1440, 900}, {1680, 1050}, {1920, 1080}, {1920, 1200}}
	for w := 16; w < 64; w++ {
		sizes = append(sizes, [2]int{w, 64 - w/2})
	}
	for _, size := range sizes {
		width, height := size[0], size[1]
		for _, at := range []int{0, 1 << 20} {
			part := region(width, height, view{true, at, at})
			stride := width*2 + 6
			frame := make([]byte, stride*height)
			for y := range height {
				for x := range width {
					level := byte(235)
					if x >= part.x && x < part.x+part.width && y >= part.y && y < part.y+part.height {
						level = 16
					}
					frame[y*stride+x*2], frame[y*stride+x*2+1] = level, 128
				}
			}
			still, where, ok := sampleRegion(frame[:(height-1)*stride+width*2], stride, width, height, part)
			if !ok {
				t.Fatalf("%dx%d: the sampler refused the part %+v", width, height, part)
			}
			for y := where.y; y < where.y+where.height; y++ {
				for x := where.x; x < where.x+where.width; x++ {
					// A frame of odd width has half a pair at its end:
					// its color is that of the pair before.
					if got := luma(still[y*stillWidth+x]); got > 1 {
						t.Fatalf("%dx%d part %+v: pixel %d,%d has a light of %d", width, height, part, x, y, got)
					}
				}
			}
		}
	}
}

// quadrants colors the frame around the point x0, y0: white to the left
// above, red to the right above, blue to the left below, black to the
// right below.
func quadrants(x0, y0 int) func(x, y int) yuv {
	return func(x, y int) yuv {
		switch {
		case x < x0 && y < y0:
			return white
		case y < y0:
			return red709
		case x < x0:
			return blue709
		}
		return black
	}
}

func TestZoomedStillShowsThePixelsOfThePart(t *testing.T) {
	// The four colors meet at 1000, 600. The part around that point has
	// them meet in the middle of the still.
	frame := picture(1920, 1080, 1920*2, quadrants(1000, 600))
	part := region(1920, 1080, view{true, 1000, 600})
	still, where, ok := sampleRegion(frame, 1920*2, 1920, 1080, part)
	if !ok {
		t.Fatal("the sampler refused a part of the frame")
	}
	if where != (rect{0, 0, stillWidth, stillHeight}) {
		t.Fatalf("the part is at %+v of the still, want all of it", where)
	}
	expectPixel(t, still, 0, 0, rgbWhite)
	expectPixel(t, still, 149, 83, rgbWhite)
	expectPixel(t, still, 150, 83, rgbRed)
	expectPixel(t, still, 299, 0, rgbRed)
	expectPixel(t, still, 149, 84, rgbBlue)
	expectPixel(t, still, 0, 167, rgbBlue)
	expectPixel(t, still, 150, 84, rgbBlack)
	expectPixel(t, still, 299, 167, rgbBlack)
}

func TestZoomedStillReadsOnlyThePart(t *testing.T) {
	// The part is black and all around it is white: no white may reach
	// the still. The colors change on even columns, where a pixel pair
	// begins.
	const width, height, stride = 1920, 1080, 1928 * 2
	for name, part := range map[string]rect{
		"the middle":       {720, 404, 480, 270},
		"the first corner": {0, 0, 480, 270},
		"the last corner":  {1440, 810, 480, 270},
	} {
		frame := picture(width, height, stride, func(x, y int) yuv {
			if x >= part.x && x < part.x+part.width && y >= part.y && y < part.y+part.height {
				return black
			}
			return white
		})
		// The last row ends with its last pixel, and memory that cannot
		// be read follows.
		still, _, ok := sampleRegion(frame[:(height-1)*stride+width*2], stride, width, height, part)
		if !ok {
			t.Fatalf("%s: the sampler refused a part of the frame", name)
		}
		for i, pixel := range still {
			if pixel != 0 {
				t.Fatalf("%s: pixel %d,%d is %#04x, want black", name, i%stillWidth, i/stillWidth, pixel)
			}
		}
	}
}

func TestZoomedStillOfAnOddWidthStaysInsideTheFrame(t *testing.T) {
	// The part ends with the last pixel of an odd width, which has half a
	// pixel pair, in the last row of a frame that ends where memory cannot
	// be read.
	const width, height = 1365, 767
	frame := picture(width, height, width*2, uniform(white))
	part := region(width, height, view{true, width, height})
	if part != (rect{1024, 576, 341, 191}) {
		t.Fatalf("the part is %+v", part)
	}
	still, _, ok := sampleRegion(frame, width*2, width, height, part)
	if !ok {
		t.Fatal("the sampler refused a part of the frame")
	}
	expectPixel(t, still, 299, 167, rgbWhite)
	expectPixel(t, still, 0, 0, rgbWhite)
}

func TestZoomedStillUsesTheColorsOfTheFrameNotOfThePart(t *testing.T) {
	// 168 rows of a 1080p frame are still BT.709.
	frame := picture(1920, 1080, 1920*2, uniform(red709))
	still, _, ok := sampleRegion(frame, 1920*2, 1920, 1080, rect{810, 456, 300, 168})
	if !ok {
		t.Fatal("the sampler refused a part of the frame")
	}
	expectPixel(t, still, 150, 84, rgbRed)
}

func TestZoomedStillOfASmallFrameKeepsItsShape(t *testing.T) {
	// A part of a wide frame gets black bars as the whole frame does, and
	// the still says where the part is. It is enlarged here.
	frame := picture(640, 84, 640*2, uniform(white))
	part := region(640, 84, view{true, 320, 42})
	still, where, ok := sampleRegion(frame, 640*2, 640, 84, part)
	if !ok {
		t.Fatal("the sampler refused a part of the frame")
	}
	if part != (rect{240, 32, 160, 21}) || where != (rect{0, 64, 300, 39}) {
		t.Fatalf("the part %+v is at %+v of the still", part, where)
	}
	expectPixel(t, still, 150, 63, rgbBlack)
	expectPixel(t, still, 150, 64, rgbWhite)
	expectPixel(t, still, 150, 102, rgbWhite)
	expectPixel(t, still, 150, 103, rgbBlack)
}

func TestStillIsBlackForAPartThatIsNotInTheFrame(t *testing.T) {
	frame := picture(1920, 1080, 1920*2, uniform(white))
	for name, part := range map[string]rect{
		"one column too far": {1621, 912, 300, 168},
		"one row too far":    {1620, 913, 300, 168},
		"too wide":           {0, 0, 1921, 168},
		"no width":           {10, 10, 0, 168},
		"no height":          {10, 10, 300, 0},
		"far away":           {1 << 31, 1 << 31, 1 << 31, 1 << 31},
	} {
		still, where, ok := sampleRegion(frame, 1920*2, 1920, 1080, part)
		if ok || where != (rect{}) {
			t.Errorf("%s: the sampler took a part that is not in the frame (at %+v)", name, where)
		}
		for _, pixel := range still {
			if pixel != 0 {
				t.Fatalf("%s: the still is not black", name)
			}
		}
	}
	// A frame that does not fit in its bytes gives no part either.
	short := frame[:len(frame)-1]
	if _, _, ok := sampleRegion(short, 1920*2, 1920, 1080, rect{0, 0, 300, 168}); ok {
		t.Error("the sampler took a part of a frame that does not fit")
	}
}

func TestZoomedStillGoesFromTheCaptureToTheCaller(t *testing.T) {
	frame := picture(1920, 1080, 1920*2, quadrants(1000, 600))

	done := make(chan taken, 1)
	go func() { done <- takeView(5000, view{true, 1000, 600}) }()
	waitFor(t, "the caller never asked for a still", wanted)
	offer(frame, 1920*2, 1920, 1080)
	zoomed := <-done
	if !zoomed.ok || zoomed.width != 1920 || zoomed.height != 1080 {
		t.Fatalf("the caller got %+v, want a still of a 1920x1080 frame", zoomed)
	}
	if zoomed.region != (rect{760, 465, 480, 270}) || zoomed.picture != (rect{0, 0, 300, 168}) {
		t.Fatalf("the still shows %+v at %+v", zoomed.region, zoomed.picture)
	}
	still, ok := show(zoomed.id)
	if !ok {
		t.Fatal("the display did not get the still")
	}
	expectPixel(t, still, 149, 83, rgbWhite)
	expectPixel(t, still, 150, 84, rgbBlack)

	// The next caller asks for the whole frame and gets it: the view is
	// of the request, not kept.
	go func() { done <- take(5000) }()
	waitFor(t, "the caller never asked for a still", wanted)
	offer(frame, 1920*2, 1920, 1080)
	whole := <-done
	if !whole.ok || whole.region != (rect{0, 0, 1920, 1080}) || whole.picture != (rect{0, 0, 300, 168}) {
		t.Fatalf("the caller got %+v, want the whole frame", whole)
	}
	still, _ = show(whole.id)
	expectPixel(t, still, 10, 10, rgbWhite)
	expectPixel(t, still, 290, 10, rgbRed)
}

func TestPartAndPictureOfEachSize(t *testing.T) {
	// The table that the tests of the app take the sampler's answers from.
	data, err := os.ReadFile("../testdata/console_still_pictures.json")
	if err != nil {
		t.Fatal(err)
	}
	var table []struct {
		Width, Height int
		Part          [2]int
		Picture       [4]int
	}
	if err := json.Unmarshal(data, &table); err != nil {
		t.Fatal(err)
	}
	for _, row := range table {
		frame := picture(row.Width, row.Height, row.Width*2, uniform(white))
		want := rect{row.Picture[0], row.Picture[1], row.Picture[2], row.Picture[3]}
		zoomed := region(row.Width, row.Height, view{true, 0, 0})
		if zoomed != (rect{0, 0, row.Part[0], row.Part[1]}) {
			t.Errorf("%dx%d: the zoomed part is %+v, want %v", row.Width, row.Height, zoomed, row.Part)
		}
		for name, part := range map[string]rect{"whole": {0, 0, row.Width, row.Height}, "zoomed": zoomed} {
			if _, got, ok := sampleRegion(frame, row.Width*2, row.Width, row.Height, part); !ok || got != want {
				t.Errorf("%dx%d %s: the picture is %+v, want %+v", row.Width, row.Height, name, got, want)
			}
		}
	}
}

func TestZoomedStillOfATinyFrameIsOnePixelOfIt(t *testing.T) {
	frame := picture(3, 3, 6, uniform(black))
	for y := range 3 {
		frame[y*6+2] = 235 // the middle column is white
	}
	still, where, ok := sampleRegion(frame, 6, 3, 3, region(3, 3, view{true, 0, 0}))
	if !ok {
		t.Fatal("the sampler refused the part")
	}
	expectPixel(t, still, where.x+where.width/2, 84, rgbBlack)
}

func TestZoomedStillAveragesBeyondTwoToOne(t *testing.T) {
	// A white column of one pixel in a part that is more than twice its
	// picture shows with the share of the still's pixel that it covers.
	for _, c := range []struct {
		width, height, column, at, light int
	}{
		{3840, 2160, 13, 4, 63 * 5 / 16}, // 960 columns in 300
		{2560, 1080, 2, 0, 63 / 16},      // 640 columns in 300
	} {
		frame := picture(c.width, c.height, c.width*2, uniform(black))
		for y := range c.height {
			frame[y*c.width*2+c.column*2] = 235
		}
		still, where, ok := sampleRegion(frame, c.width*2, c.width, c.height, region(c.width, c.height, view{true, 0, 0}))
		if !ok {
			t.Fatal("the sampler refused the part")
		}
		if got := luma(still[(where.y+1)*stillWidth+c.at]); got < c.light-1 || got > c.light+1 {
			t.Errorf("%dx%d: the column %d has a light of %d in pixel %d, want %d", c.width, c.height, c.column, got, c.at, c.light)
		}
	}
}

// noise is a frame of fixed pseudo-random bytes.
func noise(width, height int) []byte {
	frame := make([]byte, width*height*2)
	x := uint32(1)
	for i := range frame {
		x = x*1103515245 + 12345
		frame[i] = byte(x >> 16)
	}
	return frame
}

func TestWholeStillIsSampledAsWithoutTheZoom(t *testing.T) {
	// The hashes of the stills that the sampler of the commit before the
	// quarter zoom made of these frames.
	for _, c := range []struct {
		width, height int
		want          uint64
	}{
		{320, 240, 0x1fbb9a3741964a57},
		{600, 336, 0xc62605cf6b3d27d7},
		{640, 480, 0xb90338befa1ccccc},
		{800, 600, 0xd07e1ed7026a5aa5},
		{1365, 767, 0x6893c8e982911e52},
		{1920, 1080, 0x4cba1416e0d7494f},
		{2560, 1080, 0xaa26c8889a78a71b},
	} {
		hash := fnv.New64a()
		if err := binary.Write(hash, binary.LittleEndian, sample(noise(c.width, c.height), c.width*2, c.width, c.height)); err != nil {
			t.Fatal(err)
		}
		if got := hash.Sum64(); got != c.want {
			t.Errorf("%dx%d: the still has the hash %#x, want %#x", c.width, c.height, got, c.want)
		}
	}
}
