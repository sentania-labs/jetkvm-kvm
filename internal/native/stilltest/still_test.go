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
