package kvm

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/native"
)

func (h *consoleTest) lastView() native.ConsoleStillView {
	h.native.mu.Lock()
	defer h.native.mu.Unlock()
	if len(h.native.views) == 0 {
		h.t.Fatal("the page asked for no still")
	}
	return h.native.views[len(h.native.views)-1]
}

func (h *consoleTest) expectView(want native.ConsoleStillView) {
	h.t.Helper()
	if got := h.lastView(); got != want {
		h.t.Fatalf("the last still was asked of %+v, want %+v", got, want)
	}
}

// expectZoomed: the page is zoomed or not, and the display holds a swipe
// back exactly then.
func (h *consoleTest) expectZoomed(want bool) {
	h.t.Helper()
	h.page.mu.Lock()
	zoomed := h.page.zoomed
	h.page.mu.Unlock()
	h.native.mu.Lock()
	state := h.native.states["console_image "+consoleZoomedState]
	h.native.mu.Unlock()
	if zoomed != want || state != want {
		h.t.Fatalf("zoomed %v, the picture has the state %v; want %v", zoomed, state, want)
	}
}

var wholeScreen = native.ConsoleStillView{}

func zoomedAt(x, y int) native.ConsoleStillView {
	return native.ConsoleStillView{Zoom: true, X: x, Y: y}
}

func TestConsolePageDoubleTapZoomsInAndOut(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()
	h.expectCounts(1, 0, 0)
	h.expectView(wholeScreen)
	h.expectZoomed(false)

	// The middle of the picture is the middle of the frame: the pixel 150
	// of 300 has its middle at 963 of 1920.
	h.doubleTap(150, 84)
	h.expectZoomed(true)
	h.expectCounts(2, 0, 0)
	h.expectView(zoomedAt(963, 543))
	h.expectPicture()
	// The footer says the size of the frame as before.
	h.expectLabel("console_resolution", "1920 x 1080")

	h.doubleTap(20, 20)
	h.expectZoomed(false)
	h.expectCounts(3, 0, 0)
	h.expectView(wholeScreen)

	// Nothing more follows.
	h.advance(time.Minute)
	h.expectCounts(3, 0, 0)
}

func TestConsolePageZoomsAtThePlaceOfTheTap(t *testing.T) {
	for _, c := range []struct {
		name           string
		x, y           int
		want           native.ConsoleStillView
		afterX, afterY int
	}{
		// A pixel of the picture is 6.4 pixels of a 1080p frame.
		{"a place", 75, 42, zoomedAt(483, 273), 483, 273},
		// At a corner the part lies inside the frame, and the page takes
		// its middle from the still.
		{"the first pixel", 0, 0, zoomedAt(3, 3), 240, 135},
		{"the last pixel", 299, 167, zoomedAt(1916, 1076), 1680, 945},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := useConsolePage(t, ConsolePageSwipe)
			h.native.running = true
			h.swipeRight()
			h.doubleTap(c.x, c.y)
			h.expectView(c.want)
			h.expectZoomed(true)
			if h.page.zoomX != c.afterX || h.page.zoomY != c.afterY {
				t.Fatalf("the middle of the part is %d, %d; want %d, %d", h.page.zoomX, h.page.zoomY, c.afterX, c.afterY)
			}
		})
	}
}

func TestConsolePageDoubleTapIsTwoTapsCloseInTimeAndPlace(t *testing.T) {
	for _, c := range []struct {
		name   string
		apart  time.Duration
		dx     int
		zoomed bool
	}{
		{"at once", 0, 0, true},
		{"at the end of the time", consoleDoubleTap, 0, true},
		{"a millisecond late", consoleDoubleTap + time.Millisecond, 0, false},
		{"near", 100 * time.Millisecond, consoleDoubleTapSlop, true},
		{"too far", 100 * time.Millisecond, consoleDoubleTapSlop + 1, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := useConsoleWake(t, ConsolePageSwipe)
			w.native.running = true
			w.swipeRight()
			w.advance(time.Minute)
			w.expectActions(1)
			stills, _, _ := w.native.counts()

			w.tap(100, 80)
			w.advance(c.apart)
			w.tap(100+c.dx, 80)
			w.expectZoomed(c.zoomed)
			w.advance(time.Minute)
			if c.zoomed {
				// A double tap sends no key, and takes one still.
				w.expectActions(1)
				w.expectCounts(stills+1, 0, 0)
				return
			}
			// Two taps are one wake action, with its two stills.
			w.expectActions(2)
			w.expectCounts(stills+2, 0, 0)
		})
	}
}

func TestConsolePageTheTapsOfADoubleTapMayArriveInEitherOrder(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()
	at := uint32(h.clock.UnixMilli())
	h.page.tap(150, 84, at+200)
	h.page.tap(150, 84, at)
	h.drain()
	h.expectZoomed(true)
}

func TestConsolePageASingleTapStillWakesTheScreen(t *testing.T) {
	w := useConsoleWake(t, ConsolePageSwipe)
	w.native.running = true
	w.swipeRight()
	w.advance(time.Minute)
	w.expectActions(1)

	w.tap(150, 84)
	w.advance(consoleTapSettle - time.Millisecond)
	w.expectActions(1)
	w.advance(time.Millisecond)
	w.expectActions(2)
	w.expectZoomed(false)

	// Zoomed too, and the stills after it are of the zoomed part.
	w.advance(time.Minute)
	w.doubleTap(150, 84)
	w.expectZoomed(true)
	stills, _, _ := w.native.counts()
	w.tap(150, 84)
	w.advance(consoleTapSettle)
	w.expectActions(3)
	w.advance(consoleWakeSettle + consoleWakeRefresh)
	w.expectCounts(stills+2, 0, 0)
	w.expectView(zoomedAt(963, 543))
	w.expectZoomed(true)
}

func TestConsolePageADoubleTapNeverWakesTheScreen(t *testing.T) {
	// Without a picture there is nothing to zoom into. The two taps are
	// not a tap: the key is for one tap only.
	w := useConsoleWake(t, ConsolePageSwipe)
	w.busy = "a session is connected"
	w.native.signal = false
	w.swipeRight()
	w.expectMessage("No signal")
	w.busy = ""

	w.doubleTap(150, 84)
	w.advance(time.Minute)
	w.expectZoomed(false)
	w.expectActions(0)

	// One tap still does.
	w.tap(150, 84)
	w.advance(consoleTapSettle)
	w.expectActions(1)
}

func TestConsolePageADoubleTapBesideThePictureDoesNotZoom(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	// A frame of 4:3 is 224 wide in the picture, with bars of 38 beside it.
	h.native.width, h.native.height = 1024, 768
	h.native.picture = native.ConsoleStillRect{X: 38, Y: 0, Width: 224, Height: 168}
	h.swipeRight()
	h.expectCounts(1, 0, 0)

	for name, place := range map[string][2]int{
		// The picture starts 36 pixels below the top of the page.
		"the header of the page": {150, -16},
		"below the picture":      {150, 168},
		"the left bar":           {37, 84},
		"the right bar":          {262, 84},
	} {
		h.doubleTap(place[0], place[1])
		h.advance(time.Second)
		h.expectZoomed(false)
		if stills, _, _ := h.native.counts(); stills != 1 {
			t.Fatalf("%s: a double tap there took a still", name)
		}
	}
	// One tap on the picture and one beside it are not on the picture,
	// whichever comes first.
	for _, taps := range [][2]int{{40, 30}, {30, 40}} {
		h.tap(taps[0], 84)
		h.advance(100 * time.Millisecond)
		h.tap(taps[1], 84)
		h.expectZoomed(false)
		h.advance(time.Second)
	}

	// The first and the last pixel of the picture are on it.
	h.doubleTap(38, 0)
	h.expectZoomed(true)
	h.expectView(zoomedAt(2, 2))
	h.advance(time.Second)
	// Zoomed, the header does not take the zoom away either.
	h.doubleTap(150, -16)
	h.expectZoomed(true)
	h.expectCounts(2, 0, 0)
}

func TestConsolePageDragMovesTheZoomedPart(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()
	h.doubleTap(150, 84)
	h.expectCounts(2, 0, 0)

	// The picture goes with the finger: to the left and up shows what is
	// to the right and below. The part is 480 by 270 pixels of the frame
	// in a picture of 300 by 168: a move of 100 by 50 is one of 160 by 80.
	h.dragBy(-100, -50)
	h.expectView(zoomedAt(1123, 623))
	h.expectCounts(3, 0, 0)
	h.expectZoomed(true)

	// The part stops at the edges of the frame.
	h.dragBy(5000, 5000)
	h.expectView(zoomedAt(240, 135))
	h.dragBy(40, 40)
	h.expectView(zoomedAt(240, 135))
	h.dragBy(-5000, -5000)
	h.expectView(zoomedAt(1680, 945))
	h.dragBy(-1, -1)
	h.expectView(zoomedAt(1680, 945))
	h.dragBy(10, 0)
	h.expectView(zoomedAt(1664, 945))
	h.expectCounts(8, 0, 0)
}

func TestConsolePageDragDoesNothingWhenNotZoomed(t *testing.T) {
	w := useConsoleWake(t, ConsolePageSwipe)
	w.native.running = true
	w.swipeRight()
	w.advance(time.Minute)
	stills, _, _ := w.native.counts()

	w.dragBy(0, 80)
	w.advance(time.Minute)
	w.expectCounts(stills, 0, 0)
	w.expectActions(1)
	w.expectZoomed(false)

	// A tap and then a drag are not a double tap, and the drag takes the
	// tap with it.
	w.tap(150, 84)
	w.dragBy(60, 0)
	w.tap(150, 84)
	w.expectZoomed(false)
}

func TestConsolePageZoomedInASmallFrameShowsWhatFits(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.native.width, h.native.height = 640, 100
	h.swipeRight()
	h.doubleTap(150, 84)
	h.expectZoomed(true)
	// A quarter of the 640 columns and of the 100 rows.
	if got, want := h.page.stillRegion, (native.ConsoleStillRect{X: 241, Y: 39, Width: 160, Height: 25}); got != want {
		t.Fatalf("the still shows %+v, want %+v", got, want)
	}
	h.dragBy(-1000, -1000)
	h.expectView(zoomedAt(560, 87))
	h.dragBy(1000, 1000)
	h.expectView(zoomedAt(80, 12))
}

func TestConsolePageDragMovesAPartByItsSizeInThePicture(t *testing.T) {
	// The finger's move in the picture, in pixels of the frame: a quarter
	// of the frame is in the picture that the sampler gives for its size.
	for _, c := range []struct{ width, height, dx, dy int }{
		{1920, 1080, 48, 33}, // 480/300 and 270/168 of 30 and 21
		{1280, 720, 32, 22},  // 320/300 and 180/168
		{800, 600, 26, 18},   // 200/224 and 150/168: bars at the sides
		{1365, 767, 34, 23},  // 341/300 and 191/168
	} {
		h := useConsolePage(t, ConsolePageSwipe)
		h.native.running = true
		h.native.width, h.native.height = c.width, c.height
		h.swipeRight()
		h.doubleTap(150, 84)
		x, y := h.page.zoomX, h.page.zoomY
		h.dragBy(-30, -21)
		h.expectView(zoomedAt(x+c.dx, y+c.dy))
	}
}

func TestConsolePageDragsThatAddUpToNothingEndWhereTheyBegan(t *testing.T) {
	// 13 pixels of the picture are 20.8 of the frame.
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()
	h.doubleTap(150, 84)
	for range 20 {
		for _, move := range [][2]int{{-13, -13}, {-13, -13}, {26, 26}} {
			h.advance(consoleForcedStartInterval)
			h.dragBy(move[0], move[1])
		}
	}
	h.expectView(zoomedAt(963, 543))

	// What is left of a move does not push on from an edge.
	h.dragBy(5000, 5000)
	h.dragBy(13, 13)
	h.dragBy(-13, -13)
	h.expectView(zoomedAt(260, 155))
}

func TestConsolePageADragBeforeTheFirstZoomedStillMovesAsFarAsAfterIt(t *testing.T) {
	moved := func(before bool) (int, int) {
		h := useConsolePage(t, ConsolePageSwipe)
		h.native.width, h.native.height = 641, 479
		h.native.running = before == false
		h.swipeRight()
		h.advance(100 * time.Millisecond)
		h.doubleTap(150, 84)
		x, y := h.page.zoomX, h.page.zoomY
		h.dragBy(-14, -14)
		h.advance(consoleForcedStartInterval)
		return h.page.zoomX - x, h.page.zoomY - y
	}
	beforeX, beforeY := moved(true)
	afterX, afterY := moved(false)
	if beforeX != afterX || beforeY != afterY {
		t.Fatalf("a drag moves %d, %d before the first zoomed still and %d, %d after it", beforeX, beforeY, afterX, afterY)
	}
}

func TestConsolePageRotationWaitsWhileZoomed(t *testing.T) {
	h := useConsolePage(t, ConsolePageRotate)
	h.native.running = true
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleScreen)

	h.doubleTap(150, 84)
	h.expectZoomed(true)
	h.advance(10 * consoleRotateInterval)
	h.expectScreen(consoleScreen)
	h.expectZoomed(true)
	// The page does not follow the screen while it waits.
	h.expectCounts(2, 0, 0)

	// Back at the whole screen the rotation goes on, one interval after
	// the touch.
	h.doubleTap(150, 84)
	h.expectZoomed(false)
	h.advance(consoleRotateInterval - time.Second)
	h.expectScreen(consoleScreen)
	h.advance(time.Second)
	h.expectScreen(consoleHomeScreen)
}

func TestConsolePageZoomEndsWhenTheDisplayDims(t *testing.T) {
	for _, mode := range []string{ConsolePageSwipe, ConsolePageRotate} {
		t.Run(mode, func(t *testing.T) {
			h := useConsolePage(t, mode)
			h.native.running = true
			if mode == ConsolePageRotate {
				h.advance(consoleRotateInterval)
			} else {
				h.swipeRight()
			}
			h.doubleTap(150, 84)
			h.expectZoomed(true)

			h.backlight(32)
			h.expectZoomed(false)
			h.expectScreen(consoleHomeScreen)

			// The next showing is of the whole screen, and it does not
			// show the zoomed still while it waits for its own.
			h.backlight(64)
			h.native.duringStill = func(int) {
				h.native.mu.Lock()
				defer h.native.mu.Unlock()
				if !h.native.hidden["console_image"] {
					t.Error("the zoomed still is up as the whole screen")
				}
			}
			h.page.open()
			h.drain()
			h.expectScreen(consoleScreen)
			h.expectView(wholeScreen)
			h.expectPicture()
			h.expectZoomed(false)
		})
	}
}

func TestConsolePageZoomEndsWhenThePageIsTurnedOff(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()
	h.doubleTap(150, 84)
	h.expectZoomed(true)

	h.page.setMode(ConsolePageOff)
	h.expectZoomed(false)
	h.expectScreen(consoleHomeScreen)
	for _, timer := range h.timers {
		if !timer.stopped && !timer.fired {
			t.Fatal("a timer runs while the page is off")
		}
	}
}

func TestConsolePageZoomEndsWhenAnotherScreenTakesTheDisplay(t *testing.T) {
	h := useConsolePage(t, ConsolePageRotate)
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleScreen)
	h.expectCounts(1, 1, 1)
	h.advance(2 * time.Second)
	h.doubleTap(150, 84)
	h.expectZoomed(true)
	h.expectCounts(2, 2, 2)

	// Another screen comes up, as the page of an enrollment does. Taps and
	// drags that arrive late do nothing.
	h.native.setScreen("other_screen")
	h.page.tap(150, 84, 1)
	h.page.tap(150, 84, 2)
	h.page.drag(50, 50)
	h.drain()
	h.advance(4 * consoleRotateInterval)
	h.expectScreen("other_screen")
	h.expectCounts(2, 2, 2)

	// The home page comes back and the rotation goes on. The page comes up
	// with the whole screen: the zoomed still is not shown as it, and the
	// video is started for a new one inside the time of one start.
	h.native.setScreen(consoleHomeScreen)
	h.page.touched()
	h.page.mu.Lock()
	h.page.lastWake = h.clock
	h.page.mu.Unlock()
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleScreen)
	h.expectZoomed(false)
	h.expectView(wholeScreen)
	h.expectCounts(3, 3, 3)
	h.expectPicture()
	// And the rotation leaves it again.
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleHomeScreen)
}

func TestConsolePageZoomEndsWhenTheNativeProcessRestarts(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()
	h.doubleTap(150, 84)
	h.expectZoomed(true)

	h.page.nativeRestarted()
	h.native.setScreen(consoleHomeScreen)
	h.expectZoomed(false)
	h.swipeRight()
	h.expectView(wholeScreen)
	h.expectZoomed(false)
}

func TestConsolePageZoomEndsWhenNoZoomedStillComes(t *testing.T) {
	t.Run("no signal", func(t *testing.T) {
		h := useConsolePage(t, ConsolePageSwipe)
		h.swipeRight()
		h.expectPicture()
		h.advance(2 * time.Second)
		h.native.signal = false
		h.doubleTap(150, 84)
		h.expectMessage("No signal")
		h.expectZoomed(false)
	})
	t.Run("a paused viewer", func(t *testing.T) {
		h := useConsolePage(t, ConsolePageSwipe)
		h.swipeRight()
		h.expectCounts(1, 1, 1)
		h.advance(2 * time.Second)
		videoPauseMu.Lock()
		videoPausedBy, videoPauseForHiddenTab = &Session{}, false
		videoPauseMu.Unlock()
		t.Cleanup(func() {
			videoPauseMu.Lock()
			videoPausedBy = nil
			videoPauseMu.Unlock()
		})
		h.doubleTap(150, 84)
		// The video is not started against the pause: the whole screen
		// stays up and the page is not zoomed.
		h.expectCounts(1, 1, 1)
		h.expectPicture()
		h.expectZoomed(false)
	})
	t.Run("OS Services", func(t *testing.T) {
		h := useConsolePage(t, ConsolePageSwipe)
		h.native.running = true
		h.swipeRight()
		h.doubleTap(150, 84)
		h.expectZoomed(true)
		h.ownVideo(true)
		h.expectMessage("Not available")
		h.expectZoomed(false)
		h.doubleTap(150, 84)
		h.expectZoomed(false)
	})
}

func TestConsolePageZoomStartsTheVideoAtMostOnceASecond(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)

	// Nobody is connected: each still starts the video and stops it.
	h.swipeRight()
	h.expectCounts(1, 1, 1)

	// A zoom right after the start waits for the rest of the second. It is
	// not held by the time of one start for a showing.
	h.advance(100 * time.Millisecond)
	h.tap(150, 84)
	h.advance(100 * time.Millisecond)
	h.tap(150, 84)
	h.expectZoomed(true)
	h.expectCounts(1, 1, 1)
	h.advance(consoleForcedStartInterval - 200*time.Millisecond - time.Millisecond)
	h.expectCounts(1, 1, 1)
	h.advance(time.Millisecond)
	h.expectCounts(2, 2, 2)
	h.expectView(zoomedAt(963, 543))

	// Three moves in a second are one start, of the last place.
	h.dragBy(-10, 0)
	h.advance(200 * time.Millisecond)
	h.dragBy(-10, 0)
	h.advance(200 * time.Millisecond)
	h.dragBy(-10, 0)
	h.expectCounts(2, 2, 2)
	h.advance(consoleForcedStartInterval)
	h.expectCounts(3, 3, 3)
	h.expectView(zoomedAt(1011, 543))

	// After a second a move starts the video at once.
	h.advance(time.Second)
	h.dragBy(0, -10)
	h.expectCounts(4, 4, 4)
	h.expectView(zoomedAt(1011, 559))

	// So does the way back to the whole screen.
	h.advance(time.Second)
	h.doubleTap(150, 84)
	h.expectCounts(5, 5, 5)
	h.expectView(wholeScreen)

	// Nobody touches the page: the video stays stopped.
	h.advance(time.Hour)
	h.expectCounts(5, 5, 5)
}

func TestConsolePageAZoomThatWaitsIsDroppedWhenThePageGoes(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.swipeRight()
	h.expectCounts(1, 1, 1)
	h.advance(100 * time.Millisecond)
	h.doubleTap(150, 84)
	h.expectZoomed(true)

	h.backlight(0)
	h.expectZoomed(false)
	h.advance(time.Minute)
	h.expectCounts(1, 1, 1)
}

func TestConsolePageTouchEvents(t *testing.T) {
	// The events are read here and not sent: consolePageTouch runs each
	// in a goroutine of its own, which would outlive the test.
	for event, want := range map[string]struct{ ok, acts bool }{
		"consoleTap 150 84 1000": {true, true},
		"consoleDrag -20 30":     {true, true},
		"consoleTap":             {true, false},
		"consoleTap 1 2":         {true, false},
		"consoleDrag x y":        {true, false},
		"openConsolePage":        {false, false},
		"consoleTapped 1 2 3":    {false, false},
		"":                       {false, false},
	} {
		touch, ok := parseConsoleTouch(event)
		if ok != want.ok || (touch != nil) != want.acts {
			t.Errorf("the event %q: of the console page %v, acts %v; want %v, %v", event, ok, touch != nil, want.ok, want.acts)
		}
	}

	// What was read reaches the page: two taps zoom in at the place of
	// the second, a drag moves.
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()
	for _, event := range []string{"consoleTap 150 84 1000", "consoleTap 152 86 1200"} {
		touch, _ := parseConsoleTouch(event)
		touch(h.page)
		h.drain()
	}
	h.expectZoomed(true)
	h.expectView(zoomedAt(976, 556))
	touch, _ := parseConsoleTouch("consoleDrag -20 30")
	touch(h.page)
	h.drain()
	h.expectView(zoomedAt(1008, 508))
}

// tapsDuring makes a double tap while the page waits for the frame of its
// nth request: the taps reach the page before the frame does.
func (h *consoleTest) doubleTapDuring(call int) {
	h.native.duringStill = func(n int) {
		if n != call {
			return
		}
		at := uint32(h.clock.UnixMilli())
		h.page.tap(150, 84, at)
		h.page.tap(150, 84, at+150)
	}
}

func (h *consoleTest) expectShownStills(want ...uint32) {
	h.t.Helper()
	h.native.mu.Lock()
	defer h.native.mu.Unlock()
	if fmt.Sprint(h.native.shown) != fmt.Sprint(want) {
		h.t.Fatalf("the stills %v came into the picture, want %v", h.native.shown, want)
	}
}

func TestConsolePageAStillOfAnEarlierViewIsNotShown(t *testing.T) {
	t.Run("a move that ends after the double tap for the whole screen", func(t *testing.T) {
		h := useConsolePage(t, ConsolePageSwipe)
		h.native.running = true
		h.swipeRight()
		h.doubleTap(150, 84)
		h.expectShownStills(1, 2)

		// The third still is of the move. The double tap comes while the
		// page waits for it, and the fourth is of the whole screen.
		h.doubleTapDuring(3)
		h.dragBy(-100, 0)
		h.expectCounts(4, 0, 0)
		h.expectShownStills(1, 2, 4)
		h.expectView(wholeScreen)
		h.expectZoomed(false)
		h.expectPicture()
	})
	t.Run("the whole screen that ends after a double tap to zoom", func(t *testing.T) {
		h := useConsolePage(t, ConsolePageSwipe)
		h.native.running = true
		h.swipeRight()
		h.advance(time.Minute)
		h.doubleTap(150, 84)
		h.doubleTap(150, 84)
		h.expectShownStills(1, 2, 3)
		h.expectZoomed(false)

		// A still of the whole screen is under way, as after a wake
		// action, when the double tap comes.
		h.doubleTapDuring(4)
		h.page.mu.Lock()
		h.page.requestStillLocked(h.clock, true)
		h.page.mu.Unlock()
		h.drain()
		h.expectShownStills(1, 2, 3, 5)
		h.expectView(zoomedAt(963, 543))
		h.expectZoomed(true)
	})
	t.Run("a zoom that ends after the page went and came back", func(t *testing.T) {
		h := useConsolePage(t, ConsolePageSwipe)
		h.native.running = true
		h.swipeRight()
		h.advance(time.Minute)

		// While the page waits for the zoomed still the display dims and
		// is lit again, and a swipe opens the page again.
		h.native.duringStill = func(call int) {
			if call != 2 {
				return
			}
			consoleDisplayLit.Store(false)
			h.page.backlightChanged()
			consoleDisplayLit.Store(true)
			h.page.backlightChanged()
			h.page.open()
		}
		h.doubleTap(150, 84)
		h.expectScreen(consoleScreen)
		// The zoomed still does not come up as the whole screen of the new
		// showing. The still of that showing does.
		h.expectShownStills(1, 3)
		h.expectView(wholeScreen)
		h.expectZoomed(false)
		h.expectPicture()
	})
}

func TestConsolePageStaysZoomedUntilTheWholeScreenIsUp(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()
	h.doubleTap(150, 84)
	h.expectZoomed(true)
	h.expectShownStills(1, 2)

	// The still of the whole screen does not come. The part stays up, and
	// the page stays zoomed with it: a swipe does not leave it.
	h.native.stillErr = errors.New("the frame has no usable size")
	h.doubleTap(150, 84)
	h.expectView(wholeScreen)
	h.expectZoomed(true)
	h.expectPicture()
	h.expectShownStills(1, 2)
	if !h.page.stillZoomed {
		t.Fatal("the page takes the part of the screen for the whole screen")
	}

	// A second double tap asks again.
	h.native.stillErr = nil
	h.doubleTap(150, 84)
	h.expectView(wholeScreen)
	h.expectZoomed(false)
	h.expectShownStills(1, 2, 3)
	if h.page.stillZoomed {
		t.Fatal("the page takes the whole screen for a part of it")
	}
}

func TestConsolePageADragAfterTheDoubleTapForTheWholeScreenKeepsTheZoom(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()
	h.doubleTap(150, 84)
	h.native.stillErr = errors.New("the frame has no usable size")
	h.doubleTap(150, 84)
	h.expectZoomed(true)

	h.native.stillErr = nil
	h.dragBy(-10, 0)
	h.expectView(zoomedAt(979, 543))
	h.expectZoomed(true)
	// The stills after it are of the part again.
	h.dragBy(0, -10)
	h.expectView(zoomedAt(979, 559))
}

func TestConsolePageAMoveWithoutAStillLeavesThePageWhereThePictureIs(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()
	h.doubleTap(150, 84)

	h.native.stillErr = errors.New("the frame has no usable size")
	h.dragBy(-100, 0)
	h.expectView(zoomedAt(1123, 543))
	h.expectZoomed(true)

	// The part that is up is still the one around 963, and the next move
	// starts there.
	h.native.stillErr = nil
	h.dragBy(-10, 0)
	h.expectView(zoomedAt(979, 543))
}

func TestConsolePageAPartOfTheScreenNeverComesBackAsTheWholeScreen(t *testing.T) {
	w := useConsoleWake(t, ConsolePageSwipe)
	w.native.running = true
	w.swipeRight()
	w.advance(time.Minute)
	w.doubleTap(150, 84)
	w.expectZoomed(true)
	w.expectPicture()

	// The computer stops to send a picture: the zoom ends.
	w.native.signal = false
	w.dragBy(-10, 0)
	w.expectMessage("No signal")
	w.expectZoomed(false)

	// A tap wakes the screen, and the stills after it do not come. The
	// page has no picture then: the last one was a part of the screen.
	w.native.stillErr = errors.New("the frame has no usable size")
	w.tap(150, 84)
	w.advance(consoleTapSettle)
	w.expectActions(2)
	w.advance(consoleWakeSettle + consoleWakeRefresh)
	w.native.mu.Lock()
	hidden := w.native.hidden["console_image"]
	w.native.mu.Unlock()
	if !hidden {
		t.Fatal("the part of the screen is up again, and the page is not zoomed")
	}

	// The next still is of the whole screen.
	w.native.stillErr = nil
	w.native.signal = true
	w.advance(consoleWakeActionInterval)
	w.tap(150, 84)
	w.advance(consoleTapSettle + consoleWakeSettle)
	w.expectView(wholeScreen)
	w.expectPicture()
}

func TestConsolePageADragBeforeTheFirstZoomedStillMovesIt(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)

	// Nobody is connected, and the video was started a moment ago: the
	// zoomed still waits for the end of the second.
	h.swipeRight()
	h.expectCounts(1, 1, 1)
	h.advance(100 * time.Millisecond)
	h.doubleTap(150, 84)
	h.expectZoomed(true)
	h.expectCounts(1, 1, 1)

	// The first zoomed still is not there yet. The drag moves the part by
	// what it will be in it: 480 of the 1920 columns in 300.
	h.dragBy(-40, 0)
	h.expectCounts(1, 1, 1)
	h.advance(consoleForcedStartInterval)
	h.expectCounts(2, 2, 2)
	h.expectView(zoomedAt(1027, 543))
	h.expectZoomed(true)
	if h.page.zoomX != 1027 || h.page.zoomY != 543 {
		t.Fatalf("the middle of the part is %d, %d; want 1027, 543", h.page.zoomX, h.page.zoomY)
	}
}

func TestConsolePageADragBeforeTheFirstZoomedStillStartsAtThePartThatWillBeShown(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.swipeRight()
	h.advance(100 * time.Millisecond)

	// A double tap in the corner: the part around it lies inside the
	// frame, with its middle at 240, 135. The drag moves it from there.
	h.doubleTap(0, 0)
	h.expectCounts(1, 1, 1)
	h.dragBy(-40, -40)
	h.advance(consoleForcedStartInterval)
	h.expectView(zoomedAt(304, 199))
}

func TestConsolePageAZoomTakesTheStillsOfAnEarlierWakeAction(t *testing.T) {
	w := useConsoleWake(t, ConsolePageSwipe)

	// Nobody is connected. The swipe wakes the screen, and the first of
	// the two stills after it starts the video.
	w.swipeRight()
	w.expectActions(1)
	w.advance(consoleWakeSettle)
	w.expectCounts(1, 1, 1)

	// The zoom takes its own still. The second still of the wake action
	// would be one more video start for a page that nobody touches.
	w.advance(time.Second)
	w.doubleTap(150, 84)
	w.expectZoomed(true)
	w.expectCounts(2, 2, 2)
	w.advance(time.Minute)
	w.expectCounts(2, 2, 2)
	w.expectZoomed(true)
	w.expectActions(1)
}

func TestConsolePageTakesTouchesInTheOrderOfTheDisplay(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()

	// A tap, a drag and a tap in 350 ms: the drag is between the taps, so
	// they are not a double tap.
	for _, event := range []string{"consoleTap 150 84 1000", "consoleDrag 40 0", "consoleTap 150 84 1350"} {
		if !h.page.touchEvent(event) {
			t.Fatalf("%s is not an event of the page", event)
		}
	}
	// One worker takes them all, and the caller did not wait for it.
	if len(h.pending) != 1 {
		t.Fatalf("%d workers were started for three touches, want 1", len(h.pending))
	}
	h.expectZoomed(false)
	h.drain()
	h.expectZoomed(false)
	h.expectCounts(1, 0, 0)

	// A second tap makes the double tap, and the worker starts again.
	h.page.touchEvent("consoleTap 150 84 1500")
	h.drain()
	h.expectZoomed(true)
	h.expectView(zoomedAt(963, 543))

	// Touches that the page cannot keep up with are dropped, not kept
	// without end.
	for range 3 * consoleTouchQueue {
		h.page.touchEvent("consoleDrag -1 0")
	}
	if len(h.page.touches) != consoleTouchQueue || len(h.pending) != 1 {
		t.Fatalf("%d touches wait with %d workers, want %d and 1", len(h.page.touches), len(h.pending), consoleTouchQueue)
	}
	h.drain()
	h.expectView(zoomedAt(963+consoleTouchQueue*480/300, 543))
	if len(h.page.touches) != 0 {
		t.Fatal("touches are left")
	}
}
