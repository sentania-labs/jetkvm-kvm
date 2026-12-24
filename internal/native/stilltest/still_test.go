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
	// The last pixel of an odd width has half a pixel pair; the bytes
	// after it are white and must not color it.
	still := sample(picture(1365, 768, 1365*2, uniform(black)), 1365*2, 1365, 768)
	for i, pixel := range still {
		if pixel != 0 {
			t.Fatalf("pixel %d,%d is %#04x, want black", i%stillWidth, i/stillWidth, pixel)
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

func TestStillGoesFromTheCaptureToTheCallerAndThenToTheDisplay(t *testing.T) {
	frame := picture(1280, 720, 1280*2, uniform(white))

	if _, _, ok := take(20); ok {
		t.Fatal("a still came without a frame")
	}
	if wanted() {
		t.Fatal("a still is wanted after the caller gave up")
	}
	offer(frame, 1280*2, 1280, 720)
	if _, ok := fetch(); ok {
		t.Fatal("the display got a still that nobody asked for")
	}

	type taken struct {
		width, height int
		ok            bool
	}
	done := make(chan taken, 1)
	go func() {
		width, height, ok := take(5000)
		done <- taken{width, height, ok}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !wanted() {
		if time.Now().After(deadline) {
			t.Fatal("the caller never asked for a still")
		}
		time.Sleep(time.Millisecond)
	}
	offer(frame, 1280*2, 1280, 720)
	if got := <-done; got != (taken{1280, 720, true}) {
		t.Fatalf("the caller got %+v, want a still of 1280x720", got)
	}

	still, ok := fetch()
	if !ok {
		t.Fatal("the display got no still")
	}
	expectPixel(t, still, 150, 84, rgbWhite)
	if _, ok := fetch(); ok {
		t.Fatal("the display got the same still twice")
	}
}
