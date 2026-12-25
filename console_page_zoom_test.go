package kvm

import (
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
		{"the first pixel", 0, 0, zoomedAt(3, 3), 150, 84},
		{"the last pixel", 299, 167, zoomedAt(1916, 1076), 1770, 996},
		// A tap beside the picture is a tap on its edge.
		{"outside", -30, 400, zoomedAt(3, 1076), 150, 996},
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

func TestConsolePageADoubleTapWithoutAPictureIsATap(t *testing.T) {
	w := useConsoleWake(t, ConsolePageSwipe)
	w.busy = "a session is connected"
	w.native.signal = false
	w.swipeRight()
	w.expectMessage("No signal")
	w.busy = ""

	w.doubleTap(150, 84)
	w.expectZoomed(false)
	w.expectActions(1)
}

func TestConsolePageDragMovesTheZoomedPart(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()
	h.doubleTap(150, 84)
	h.expectCounts(2, 0, 0)

	// The picture goes with the finger: to the left and up shows what is
	// to the right and below. One pixel of the picture is one of the frame.
	h.dragBy(-100, -50)
	h.expectView(zoomedAt(1063, 593))
	h.expectCounts(3, 0, 0)
	h.expectZoomed(true)

	// The part stops at the edges of the frame.
	h.dragBy(5000, 5000)
	h.expectView(zoomedAt(150, 84))
	h.dragBy(40, 40)
	h.expectView(zoomedAt(150, 84))
	h.dragBy(-5000, -5000)
	h.expectView(zoomedAt(1770, 996))
	h.dragBy(-1, -1)
	h.expectView(zoomedAt(1770, 996))
	h.dragBy(10, 0)
	h.expectView(zoomedAt(1760, 996))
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
	// 300 of the 640 columns, and all of the 100 rows.
	if got, want := h.page.stillRegion, (native.ConsoleStillRect{X: 171, Y: 0, Width: 300, Height: 100}); got != want {
		t.Fatalf("the still shows %+v, want %+v", got, want)
	}
	h.dragBy(-1000, -1000)
	h.expectView(zoomedAt(490, 50))
	h.dragBy(1000, 1000)
	h.expectView(zoomedAt(150, 50))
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
	h.expectView(zoomedAt(993, 543))

	// After a second a move starts the video at once.
	h.advance(time.Second)
	h.dragBy(0, -10)
	h.expectCounts(4, 4, 4)
	h.expectView(zoomedAt(993, 553))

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
	h.expectView(zoomedAt(996, 526))
}
