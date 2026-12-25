//go:build cgo

package stilltest

import (
	"testing"
	"time"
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

func TestZoomRegionIsOneFramePixelForEachPixelOfTheStill(t *testing.T) {
	whole := rect{0, 0, 1920, 1080}
	for name, c := range map[string]struct {
		width, height int
		view          view
		want          rect
	}{
		"not zoomed":              {1920, 1080, view{false, 500, 500}, whole},
		"the middle":              {1920, 1080, view{true, 960, 540}, rect{810, 456, 300, 168}},
		"the first pixel":         {1920, 1080, view{true, 0, 0}, rect{0, 0, 300, 168}},
		"near the left and top":   {1920, 1080, view{true, 149, 83}, rect{0, 0, 300, 168}},
		"just free of the edges":  {1920, 1080, view{true, 151, 85}, rect{1, 1, 300, 168}},
		"the last pixel":          {1920, 1080, view{true, 1919, 1079}, rect{1620, 912, 300, 168}},
		"a point after the frame": {1920, 1080, view{true, 1 << 30, 1 << 30}, rect{1620, 912, 300, 168}},
		"the right edge only":     {1920, 1080, view{true, 1900, 540}, rect{1620, 456, 300, 168}},
		"an odd size":             {1365, 767, view{true, 1364, 0}, rect{1065, 0, 300, 168}},
		"a frame of the part":     {300, 168, view{true, 10, 10}, rect{0, 0, 300, 168}},
		"one pixel more":          {301, 169, view{true, 300, 168}, rect{1, 1, 300, 168}},
		"smaller than the part":   {160, 90, view{true, 80, 45}, rect{0, 0, 160, 90}},
		"narrow":                  {200, 1080, view{true, 100, 540}, rect{0, 456, 200, 168}},
		"low":                     {1920, 100, view{true, 960, 50}, rect{810, 0, 300, 100}},
		"one row":                 {1920, 1, view{true, 960, 0}, rect{810, 0, 300, 1}},
	} {
		if got := region(c.width, c.height, c.view); got != c.want {
			t.Errorf("%s: the view %+v of a %dx%d frame is %+v, want %+v", name, c.view, c.width, c.height, got, c.want)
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
	// them meet in the middle of the still, pixel for pixel.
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
		"the middle":       {810, 456, 300, 168},
		"the first corner": {0, 0, 300, 168},
		"the last corner":  {1620, 912, 300, 168},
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
	if part != (rect{1065, 599, 300, 168}) {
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
	// A part that is lower than the still gets black bars as a whole frame
	// does, and the still says where the part is.
	frame := picture(640, 84, 640*2, uniform(white))
	part := region(640, 84, view{true, 320, 42})
	still, where, ok := sampleRegion(frame, 640*2, 640, 84, part)
	if !ok {
		t.Fatal("the sampler refused a part of the frame")
	}
	if part != (rect{170, 0, 300, 84}) || where != (rect{0, 42, 300, 84}) {
		t.Fatalf("the part %+v is at %+v of the still", part, where)
	}
	expectPixel(t, still, 150, 41, rgbBlack)
	expectPixel(t, still, 150, 42, rgbWhite)
	expectPixel(t, still, 150, 125, rgbWhite)
	expectPixel(t, still, 150, 126, rgbBlack)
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
	if zoomed.region != (rect{850, 516, 300, 168}) || zoomed.picture != (rect{0, 0, 300, 168}) {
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
