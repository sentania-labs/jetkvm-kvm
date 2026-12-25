package kvm

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/native"
	"github.com/rs/zerolog"
)

// consoleNative is the display and the capture as the console page sees
// them: which screen is up, what its labels say, and if a frame comes.
type consoleNative struct {
	native.EmptyNativeInterface
	mu     sync.Mutex
	screen string
	labels map[string]string
	hidden map[string]bool
	// running: the video runs, as it does for a viewer. signal: the
	// computer sends a picture.
	running bool
	signal  bool
	asks    []time.Duration
	stills  int
	starts  int
	stops   int
	// stillID is the number of the latest still; shown are the numbers
	// that came into the picture of the page.
	stillID uint32
	shown   []uint32
	// sleepSupported: the capture chip can sleep. sleeps counts how often
	// it was told to.
	sleepSupported bool
	sleeps         int
	// stillErr: the native process refuses the still with this error.
	stillErr error
	// views are the views that the page asked stills of, and states the
	// states that it gave to objects of the display. width and height are
	// the size of the frame, 1920 x 1080 when not set.
	views         []native.ConsoleStillView
	states        map[string]bool
	width, height int
	// picture is where the frame is in the picture of the page, all of it
	// when not set: a frame of another shape has black bars beside it.
	picture native.ConsoleStillRect

	// The hooks run without the lock of this type, where the real calls
	// take time: a test changes the mode, the backlight, the screen or
	// the owner of the video in them.
	//
	// duringStill runs while the page waits for the frame of its nth
	// request, afterStill when the frame is there or the wait is over.
	duringStill func(call int)
	afterStill  func(call int)
	// duringSwitch runs between the look at the screen and the switch.
	duringSwitch func(to string)
}

func (n *consoleNative) UIGetCurrentScreen() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.screen
}

func (n *consoleNative) setScreen(screen string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.screen = screen
}

// SwitchToScreenIf looks at the screen and switches in two steps, as the
// native process does.
func (n *consoleNative) SwitchToScreenIf(screen string, from []string) {
	n.mu.Lock()
	current := n.screen
	hook := n.duringSwitch
	n.mu.Unlock()
	if current == screen || (len(from) > 0 && !slices.Contains(from, current)) {
		return
	}
	if hook != nil {
		hook(screen)
		// The native process looks again under its own lock: a screen
		// that came up meanwhile stays.
		n.mu.Lock()
		current = n.screen
		n.mu.Unlock()
		if len(from) > 0 && !slices.Contains(from, current) {
			return
		}
	}
	n.setScreen(screen)
}

func (n *consoleNative) UpdateLabelIfChanged(name, text string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.labels[name] = text
}

func (n *consoleNative) UIObjHide(name string) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.hidden[name] = true
	return true, nil
}

func (n *consoleNative) UIObjShow(name string) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.hidden[name] = false
	return true, nil
}

func (n *consoleNative) UIObjAddState(name, state string) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.states == nil {
		n.states = map[string]bool{}
	}
	n.states[name+" "+state] = true
	return true, nil
}

func (n *consoleNative) UIObjClearState(name, state string) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.states, name+" "+state)
	return true, nil
}

// consoleStillPictures is where the sampler puts the still of a frame of each
// of these sizes, whole or zoomed. The tests of the sampler check the table.
var consoleStillPictures = sync.OnceValue(func() map[[2]int]native.ConsoleStillRect {
	data, err := os.ReadFile("internal/native/testdata/console_still_pictures.json")
	if err != nil {
		panic(err)
	}
	var table []struct {
		Width, Height int
		Picture       [4]int
	}
	if err := json.Unmarshal(data, &table); err != nil {
		panic(err)
	}
	pictures := map[[2]int]native.ConsoleStillRect{}
	for _, row := range table {
		p := row.Picture
		pictures[[2]int{row.Width, row.Height}] = native.ConsoleStillRect{X: p[0], Y: p[1], Width: p[2], Height: p[3]}
	}
	return pictures
})

// stillOf is what the capture makes of a view of a frame of this size: the
// part of the frame, moved to lie inside it, and its place in the picture.
// A size that is not in consoleStillPictures has the shape of the picture.
func stillOf(view native.ConsoleStillView, width, height int) (region, picture native.ConsoleStillRect) {
	region = native.ConsoleStillRect{Width: width, Height: height}
	if view.Zoom {
		region.Width = max(width/native.ConsoleStillZoomDivisor, 1)
		region.Height = max(height/native.ConsoleStillZoomDivisor, 1)
		region.X = min(max(view.X-region.Width/2, 0), width-region.Width)
		region.Y = min(max(view.Y-region.Height/2, 0), height-region.Height)
	}
	picture, ok := consoleStillPictures()[[2]int{width, height}]
	if !ok {
		picture = native.ConsoleStillRect{Width: 300, Height: 168}
	}
	return region, picture
}

func (n *consoleNative) VideoConsoleStill(timeout time.Duration, view native.ConsoleStillView) (*native.ConsoleStill, error) {
	n.mu.Lock()
	n.asks = append(n.asks, timeout)
	n.views = append(n.views, view)
	call := len(n.asks)
	during, after := n.duringStill, n.afterStill
	n.mu.Unlock()
	if during != nil {
		during(call)
	}

	n.mu.Lock()
	if n.stillErr != nil {
		defer n.mu.Unlock()
		return nil, n.stillErr
	}
	var still *native.ConsoleStill
	if n.running && n.signal {
		n.stills++
		n.stillID++
		width, height := 1920, 1080
		if n.width != 0 {
			width, height = n.width, n.height
		}
		still = &native.ConsoleStill{ID: n.stillID, SourceWidth: width, SourceHeight: height}
		still.Region, still.Picture = stillOf(view, width, height)
		if n.picture.Width != 0 {
			still.Picture = n.picture
		}
	}
	n.mu.Unlock()
	if after != nil {
		after(call)
	}
	if still == nil {
		return nil, native.ErrSnapshotNoFrame
	}
	return still, nil
}

func (n *consoleNative) UIConsoleStillShow(id uint32) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if id == 0 || id != n.stillID {
		return false, nil
	}
	n.shown = append(n.shown, id)
	return true, nil
}

func (n *consoleNative) VideoSleepModeSupported() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.sleepSupported
}

func (n *consoleNative) VideoSetSleepMode(enabled bool) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if enabled {
		n.sleeps++
	}
	return nil
}

func (n *consoleNative) VideoStart() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.running = true
	n.starts++
	return nil
}

func (n *consoleNative) VideoStop() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.running = false
	n.stops++
	return nil
}

func (n *consoleNative) VideoSetEDID(string) error { return nil }

func (n *consoleNative) label(name string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.labels[name]
}

func (n *consoleNative) counts() (stills, starts, stops int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.stills, n.starts, n.stops
}

type consoleTestTimer struct {
	at      time.Time
	f       func()
	stopped bool
	fired   bool
}

func (t *consoleTestTimer) Stop() bool {
	was := !t.stopped && !t.fired
	t.stopped = true
	return was
}

// consoleTest runs the console page on a clock that the test moves.
type consoleTest struct {
	t       *testing.T
	page    *consolePageState
	native  *consoleNative
	clock   time.Time
	timers  []*consoleTestTimer
	pending []func()
}

func useConsolePage(t *testing.T, mode string) *consoleTest {
	t.Helper()
	h := &consoleTest{
		t:      t,
		native: &consoleNative{screen: consoleHomeScreen, labels: map[string]string{}, hidden: map[string]bool{}, signal: true},
		clock:  time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	h.page = newConsolePage()
	h.page.now = func() time.Time { return h.clock }
	h.page.afterFunc = func(d time.Duration, f func()) consoleTimer {
		timer := &consoleTestTimer{at: h.clock.Add(d), f: f}
		h.timers = append(h.timers, timer)
		return timer
	}
	h.page.run = func(f func()) { h.pending = append(h.pending, f) }
	h.page.mainScreen = func() string { return consoleHomeScreen }

	originalPage, originalNative, originalConfig, originalServices := consolePage, nativeInstance, config, osServices
	originalLit := consoleDisplayLit.Load()
	hostDisplayAdvertiseLock.Lock()
	originalAdvertised := hostDisplayAdvertised
	hostDisplayAdvertised = true
	hostDisplayAdvertiseLock.Unlock()
	consolePage, nativeInstance = h.page, h.native
	config = &Config{VideoSleepAfterSec: -1, DisplayMaxBrightness: 64, ConsolePage: mode}
	osServices = nil
	consoleDisplayLit.Store(true)
	t.Cleanup(func() {
		screenshotMu.Lock()
		if screenshotTimer != nil {
			screenshotTimer.Stop()
		}
		screenshotUntil = time.Time{}
		screenshotMu.Unlock()
		hostDisplayAdvertiseLock.Lock()
		hostDisplayAdvertised = originalAdvertised
		hostDisplayAdvertiseLock.Unlock()
		stopVideoSleepModeTicker()
		consoleDisplayLit.Store(originalLit)
		consolePage, nativeInstance, config, osServices = originalPage, originalNative, originalConfig, originalServices
	})

	h.page.setMode(mode)
	return h
}

func (h *consoleTest) drain() {
	for len(h.pending) > 0 {
		f := h.pending[0]
		h.pending = h.pending[1:]
		f()
	}
}

// advance moves the clock and runs the timers that come due, in order.
func (h *consoleTest) advance(d time.Duration) {
	h.t.Helper()
	h.drain()
	end := h.clock.Add(d)
	for {
		var next *consoleTestTimer
		for _, timer := range h.timers {
			if timer.stopped || timer.fired || timer.at.After(end) {
				continue
			}
			if next == nil || timer.at.Before(next.at) {
				next = timer
			}
		}
		if next == nil {
			break
		}
		h.clock = next.at
		next.fired = true
		next.f()
		h.drain()
	}
	h.clock = end
}

func (h *consoleTest) swipeRight() {
	h.page.touched()
	h.page.open()
	h.drain()
}

// tap is a tap on the picture of the page that is up, at x, y of it.
func (h *consoleTest) tap(x, y int) {
	h.page.touched()
	h.page.tap(x, y, uint32(h.clock.UnixMilli()))
	h.drain()
}

// doubleTap is two taps at one place, 150 ms apart.
func (h *consoleTest) doubleTap(x, y int) {
	h.tap(x, y)
	h.advance(150 * time.Millisecond)
	h.tap(x, y)
}

// dragBy is a touch that moved by dx, dy and was lifted.
func (h *consoleTest) dragBy(dx, dy int) {
	h.page.touched()
	h.page.drag(dx, dy)
	h.drain()
}

// swipeLeft is the gesture that the display handles itself.
func (h *consoleTest) swipeLeft() {
	h.page.touched()
	h.native.setScreen(consoleHomeScreen)
}

func (h *consoleTest) backlight(level int) {
	consolePageBacklight(level, 64)
	h.drain()
}

func (h *consoleTest) expectScreen(want string) {
	h.t.Helper()
	if got := h.native.UIGetCurrentScreen(); got != want {
		h.t.Fatalf("the display shows %s, want %s", got, want)
	}
}

func (h *consoleTest) expectCounts(stills, starts, stops int) {
	h.t.Helper()
	gotStills, gotStarts, gotStops := h.native.counts()
	if gotStills != stills || gotStarts != starts || gotStops != stops {
		h.t.Fatalf("%d stills, %d video starts, %d video stops; want %d, %d, %d", gotStills, gotStarts, gotStops, stills, starts, stops)
	}
}

// expectShown: this many stills came into the picture of the page.
func (h *consoleTest) expectShown(want int) {
	h.t.Helper()
	h.native.mu.Lock()
	defer h.native.mu.Unlock()
	if len(h.native.shown) != want {
		h.t.Fatalf("%d stills came into the picture, want %d", len(h.native.shown), want)
	}
}

func (h *consoleTest) asks() int {
	h.native.mu.Lock()
	defer h.native.mu.Unlock()
	return len(h.native.asks)
}

// ownVideo is OS Services taking the video, or giving it back.
func (h *consoleTest) ownVideo(owned bool) {
	if osServices == nil {
		osServices = &osServicesService{}
		osServices.video.edid.Store("")
	}
	osServices.video.owned.Store(owned)
	consolePageVideoOwnerChanged()
	h.drain()
}

func (h *consoleTest) expectLabel(name, want string) {
	h.t.Helper()
	if got := h.native.label(name); got != want {
		h.t.Fatalf("%s says %q, want %q", name, got, want)
	}
}

func (h *consoleTest) expectPicture() {
	h.t.Helper()
	h.native.mu.Lock()
	defer h.native.mu.Unlock()
	if h.native.hidden["console_image"] || !h.native.hidden["console_message"] {
		h.t.Fatalf("the page shows a message, want the still (hidden: %v)", h.native.hidden)
	}
}

func (h *consoleTest) expectMessage(title string) {
	h.t.Helper()
	h.expectLabel("console_message_title", title)
	h.expectLabel("console_resolution", "")
	h.native.mu.Lock()
	defer h.native.mu.Unlock()
	if !h.native.hidden["console_image"] || h.native.hidden["console_message"] {
		h.t.Fatalf("the page shows the still, want the message (hidden: %v)", h.native.hidden)
	}
}

func TestConsolePageOffDoesNotExist(t *testing.T) {
	h := useConsolePage(t, ConsolePageOff)

	h.swipeRight()
	h.advance(5 * time.Minute)

	h.expectScreen(consoleHomeScreen)
	h.expectCounts(0, 0, 0)
	if len(h.native.asks) != 0 || len(h.timers) != 0 {
		t.Fatalf("the page asked for %d stills and set %d timers while it is off", len(h.native.asks), len(h.timers))
	}
}

func TestConsolePageOpensOnSwipeAndStaysUp(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true

	h.advance(5 * time.Minute)
	h.expectScreen(consoleHomeScreen)
	h.expectCounts(0, 0, 0)

	h.swipeRight()
	h.expectScreen(consoleScreen)
	h.expectCounts(1, 0, 0)
	h.expectPicture()
	h.expectLabel("console_resolution", "1920 x 1080")

	// It is a still: the page takes no other frame while it stays up.
	h.advance(5 * time.Minute)
	h.expectScreen(consoleScreen)
	h.expectCounts(1, 0, 0)
}

func TestConsolePageRotatesWithTheHomePage(t *testing.T) {
	h := useConsolePage(t, ConsolePageRotate)
	h.native.running = true
	backlightLock.Lock()
	wokeAt, touchedAt := backlightWokeAt, backlightTouchedAt
	backlightLock.Unlock()

	h.advance(consoleRotateInterval - time.Second)
	h.expectScreen(consoleHomeScreen)
	h.advance(time.Second)
	h.expectScreen(consoleScreen)
	h.expectCounts(1, 0, 0)
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleHomeScreen)
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleScreen)
	// A viewer is connected: each showing has a fresh frame, and the video
	// is neither started nor stopped for it.
	h.expectCounts(2, 0, 0)

	// Rotation is no activity: it does not keep the backlight awake.
	backlightLock.Lock()
	defer backlightLock.Unlock()
	if !backlightWokeAt.Equal(wokeAt) || !backlightTouchedAt.Equal(touchedAt) {
		t.Fatal("the rotation woke the backlight")
	}
}

func TestConsolePageStopsWhileTheBacklightIsDimOrOff(t *testing.T) {
	for name, level := range map[string]int{"dim": 32, "off": 0} {
		t.Run(name, func(t *testing.T) {
			h := useConsolePage(t, ConsolePageRotate)
			h.native.running = true

			h.advance(10 * time.Second)
			h.backlight(level)
			h.advance(10 * time.Minute)
			h.expectScreen(consoleHomeScreen)
			h.expectCounts(0, 0, 0)

			// The interval starts again when the backlight is lit.
			h.backlight(64)
			h.advance(consoleRotateInterval - time.Second)
			h.expectScreen(consoleHomeScreen)
			h.advance(time.Second)
			h.expectScreen(consoleScreen)
			h.expectCounts(1, 0, 0)

			// The display does not rest on the console page: it goes back
			// to the home page, and nothing is captured.
			h.advance(5 * time.Second)
			h.backlight(level)
			h.expectScreen(consoleHomeScreen)
			h.advance(10 * time.Minute)
			h.expectScreen(consoleHomeScreen)
			h.expectCounts(1, 0, 0)

			// Lit again it starts on the home page, with a whole interval.
			h.backlight(64)
			h.expectScreen(consoleHomeScreen)
			h.expectCounts(1, 0, 0)
			h.advance(consoleRotateInterval - time.Second)
			h.expectScreen(consoleHomeScreen)
			h.advance(time.Second)
			h.expectScreen(consoleScreen)
			h.expectCounts(2, 0, 0)
		})
	}
}

// In swipe mode too a display that dims leaves the console page, and it
// stays on the home page when it is lit again.
func TestConsolePageOpenedByASwipeGoesHomeWhenTheBacklightDims(t *testing.T) {
	for name, level := range map[string]int{"dim": 32, "off": 0} {
		t.Run(name, func(t *testing.T) {
			h := useConsolePage(t, ConsolePageSwipe)
			h.native.running = true
			h.swipeRight()
			h.expectScreen(consoleScreen)
			h.expectCounts(1, 0, 0)

			h.advance(time.Minute)
			h.backlight(level)
			h.expectScreen(consoleHomeScreen)

			h.backlight(64)
			h.advance(10 * time.Minute)
			h.expectScreen(consoleHomeScreen)
			h.expectCounts(1, 0, 0)

			// The next swipe is a new showing with a new still.
			h.swipeRight()
			h.expectScreen(consoleScreen)
			h.expectCounts(2, 0, 0)
		})
	}
}

// The main screen is the page without a network when the network is down.
func TestConsolePageGoesToTheMainScreenWhenTheBacklightDims(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()
	h.page.mainScreen = func() string { return "no_network_screen" }
	h.backlight(32)
	h.expectScreen("no_network_screen")
}

// Another screen is left alone when the backlight dims.
func TestConsolePageLeavesOtherScreensAloneWhenTheBacklightDims(t *testing.T) {
	h := useConsolePage(t, ConsolePageRotate)
	h.native.setScreen("menu_screen")
	h.backlight(32)
	h.expectScreen("menu_screen")
}

func TestConsolePageDoesNothingOnADimDisplay(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.backlight(32)

	// The mode changes while the display is dim: nothing starts to rotate.
	h.page.setMode(ConsolePageRotate)
	h.advance(10 * time.Minute)
	h.expectScreen(consoleHomeScreen)

	// The page comes up on a dim display: it takes no frame.
	h.page.open()
	h.drain()
	h.expectScreen(consoleScreen)
	h.advance(10 * time.Minute)
	h.expectScreen(consoleScreen)
	h.expectCounts(0, 0, 0)
	if len(h.native.asks) != 0 {
		t.Fatalf("the page asked for %d stills on a dim display", len(h.native.asks))
	}

	h.backlight(64)
	h.expectCounts(1, 0, 0)
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleHomeScreen)
}

func TestConsolePageTouchRestartsTheInterval(t *testing.T) {
	h := useConsolePage(t, ConsolePageRotate)
	h.native.running = true

	h.advance(10 * time.Second)
	h.page.touched()
	h.advance(consoleRotateInterval - time.Second)
	h.expectScreen(consoleHomeScreen)
	h.advance(time.Second)
	h.expectScreen(consoleScreen)

	// Swipes still work, and they are touches.
	h.advance(10 * time.Second)
	h.swipeLeft()
	h.expectScreen(consoleHomeScreen)
	h.advance(10 * time.Second)
	h.swipeRight()
	h.expectScreen(consoleScreen)
	h.advance(consoleRotateInterval - time.Second)
	h.expectScreen(consoleScreen)
	h.advance(time.Second)
	h.expectScreen(consoleHomeScreen)
}

func TestConsolePageRotationWaitsOnOtherScreens(t *testing.T) {
	for _, screen := range []string{"menu_screen", "local_access_screen", "no_network_screen", "rebooting_screen"} {
		t.Run(screen, func(t *testing.T) {
			h := useConsolePage(t, ConsolePageRotate)
			h.native.running = true

			h.native.setScreen(screen)
			h.advance(10 * time.Minute)
			h.expectScreen(screen)
			h.expectCounts(0, 0, 0)

			// The swipe event arrives late, when another screen is up.
			h.swipeRight()
			h.expectScreen(screen)
			h.expectCounts(0, 0, 0)

			// Back on the home page the rotation goes on.
			h.native.setScreen(consoleHomeScreen)
			h.advance(consoleRotateInterval)
			h.expectScreen(consoleScreen)
		})
	}
}

func TestConsolePageWakesAStoppedCaptureOncePerInterval(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)

	// Nobody is connected and the video is stopped: it is started for the
	// frame and released at once.
	h.swipeRight()
	h.expectCounts(1, 1, 1)
	if want := []time.Duration{screenshotFrameTimeout, screenshotStartTimeout}; !slices.Equal(h.native.asks, want) {
		t.Fatalf("the page waited %v for a frame, want %v", h.native.asks, want)
	}
	h.expectPicture()

	// Within the interval the last still comes up again.
	h.swipeLeft()
	h.advance(20 * time.Second)
	h.swipeRight()
	h.expectCounts(1, 1, 1)
	h.expectPicture()
	h.expectLabel("console_resolution", "1920 x 1080")

	h.swipeLeft()
	h.advance(consoleWakeInterval - 20*time.Second - time.Nanosecond)
	h.swipeRight()
	h.expectCounts(1, 1, 1)

	// Exactly one interval after the showing that woke the capture.
	h.swipeLeft()
	h.advance(time.Nanosecond)
	h.swipeRight()
	h.expectCounts(2, 2, 2)
}

func TestConsolePageRotationGetsAFreshStillEachTimeWithNobodyConnected(t *testing.T) {
	h := useConsolePage(t, ConsolePageRotate)

	for showing := 1; showing <= 4; showing++ {
		h.advance(consoleRotateInterval)
		h.expectScreen(consoleScreen)
		h.expectCounts(showing, showing, showing)
		h.advance(consoleRotateInterval)
		h.expectScreen(consoleHomeScreen)
	}
}

func TestConsolePageTakesAFreshFrameEachTimeWhileAViewerIsConnected(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true

	for showing := 1; showing <= 3; showing++ {
		h.swipeRight()
		h.expectCounts(showing, 0, 0)
		h.swipeLeft()
		h.advance(2 * time.Second)
	}
}

func TestConsolePageSaysNoSignal(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.signal = false

	h.swipeRight()
	h.expectScreen(consoleScreen)
	h.expectMessage("No signal")
	// The video was started for the try and is released.
	h.expectCounts(0, 1, 1)

	// The limit holds for a try without a picture too.
	h.swipeLeft()
	h.advance(10 * time.Second)
	h.swipeRight()
	h.expectCounts(0, 1, 1)
	h.expectMessage("No signal")

	// The picture is back.
	h.native.signal = true
	h.swipeLeft()
	h.advance(consoleWakeInterval)
	h.swipeRight()
	h.expectCounts(1, 2, 2)
	h.expectPicture()
	h.expectLabel("console_resolution", "1920 x 1080")
}

func TestConsolePageIsNotAvailableWhileOSServicesOwnsTheVideo(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()
	h.expectPicture()
	h.swipeLeft()

	osServices = &osServicesService{}
	osServices.video.edid.Store("")
	osServices.video.owned.Store(true)
	h.swipeRight()
	h.expectScreen(consoleScreen)
	h.expectMessage("Not available")
	// It asks the capture for nothing meanwhile.
	h.expectCounts(1, 0, 0)
	if len(h.native.asks) != 1 {
		t.Fatalf("the page asked the capture %d times, want 1", len(h.native.asks))
	}

	// The capture has the picture again.
	osServices.video.owned.Store(false)
	h.swipeLeft()
	h.swipeRight()
	h.expectCounts(2, 0, 0)
	h.expectPicture()
}

func TestConsolePageKeepsItsStillWhileAPersonPausedTheVideo(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.swipeRight()
	h.expectCounts(1, 1, 1)
	h.swipeLeft()

	videoPauseMu.Lock()
	videoPausedBy, videoPauseForHiddenTab = &Session{}, false
	videoPauseMu.Unlock()
	t.Cleanup(func() {
		videoPauseMu.Lock()
		videoPausedBy = nil
		videoPauseMu.Unlock()
	})

	h.advance(time.Minute)
	h.swipeRight()
	// The video is not started against the pause.
	h.expectCounts(1, 1, 1)
	h.expectPicture()
}

func TestConsolePageRunsNoTimerWhenItIsGone(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true

	// The page does not follow the screen while it stays up.
	h.swipeRight()
	h.advance(2 * time.Hour)
	h.expectCounts(1, 0, 0)

	h.swipeLeft()
	h.advance(time.Hour)
	for _, timer := range h.timers {
		if !timer.stopped && !timer.fired {
			t.Fatal("a timer runs while the page is not up")
		}
	}
}

func TestConsolePageTurnedOffLeavesThePage(t *testing.T) {
	h := useConsolePage(t, ConsolePageRotate)
	h.native.running = true
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleScreen)

	h.page.setMode(ConsolePageOff)
	h.expectScreen(consoleHomeScreen)
	h.advance(10 * time.Minute)
	h.expectScreen(consoleHomeScreen)
	h.expectCounts(1, 0, 0)

	// From rotate to swipe: the page stays where it is and stops rotating.
	h.page.setMode(ConsolePageRotate)
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleScreen)
	h.page.setMode(ConsolePageSwipe)
	h.advance(10 * time.Minute)
	h.expectScreen(consoleScreen)
}

func TestConsolePageForgetsItsStillWhenTheNativeProcessRestarts(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.swipeRight()
	h.expectCounts(1, 1, 1)
	h.swipeLeft()

	// The new process has no still, and no signal comes: the page must not
	// say that it shows a 1920 x 1080 picture.
	h.page.nativeRestarted()
	h.native.signal = false
	h.advance(time.Second)
	h.swipeRight()
	h.expectCounts(1, 2, 2)
	h.expectMessage("No signal")
}

func TestConsolePageSetting(t *testing.T) {
	h := useConsolePage(t, ConsolePageOff)
	previousPath := configPath
	configPath = filepath.Join(t.TempDir(), "kvm_config.json")
	t.Cleanup(func() { configPath = previousPath })

	if mode := getDefaultConfig().ConsolePage; mode != ConsolePageOff {
		t.Fatalf("the console page is %q out of the box, want off", mode)
	}
	config.ConsolePage = ""
	if settings, err := rpcGetConsolePage(); err != nil || settings.Mode != ConsolePageOff {
		t.Fatalf("a config without the setting reads as %+v, %v; want off", settings, err)
	}

	if err := rpcSetConsolePage(ConsolePageSettings{Mode: "always"}); err == nil {
		t.Fatal("an unknown mode was accepted")
	}
	if config.ConsolePage != "" {
		t.Fatalf("a refused mode changed the config to %q", config.ConsolePage)
	}

	if err := rpcSetConsolePage(ConsolePageSettings{Mode: ConsolePageRotate}); err != nil {
		t.Fatal(err)
	}
	if settings, _ := rpcGetConsolePage(); settings.Mode != ConsolePageRotate {
		t.Fatalf("the mode reads as %q after it was set to rotate", settings.Mode)
	}
	h.native.running = true
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleScreen)

	LoadConfig()
	if config.ConsolePage != ConsolePageRotate {
		t.Fatalf("the stored mode is %q, want rotate", config.ConsolePage)
	}
}

func TestVideoForAStillStopsAtOnceUnlessAScreenshotHoldsIt(t *testing.T) {
	h := useConsolePage(t, ConsolePageOff)
	held := func() bool {
		screenshotMu.Lock()
		defer screenshotMu.Unlock()
		return !screenshotUntil.IsZero()
	}

	release, ok := startVideoForStill()
	if !ok || !held() {
		t.Fatal("the video did not start for a still")
	}
	release()
	h.expectCounts(0, 1, 1)
	if held() {
		t.Fatal("the hold of the still stayed")
	}

	// A screenshot held the video first: its hold stays.
	if !startScreenshotVideo() {
		t.Fatal("the video did not start for a screenshot")
	}
	release, ok = startVideoForStill()
	if !ok {
		t.Fatal("the video did not start for a still")
	}
	release()
	h.expectCounts(0, 3, 1)
	if !held() {
		t.Fatal("the still ended the hold of a screenshot")
	}
	screenshotMu.Lock()
	screenshotTimer.Stop()
	screenshotUntil = time.Time{}
	screenshotMu.Unlock()

	// A screenshot used the video after the still started it: the hold stays.
	release, _ = startVideoForStill()
	time.Sleep(time.Millisecond)
	extendScreenshotVideo()
	release()
	h.expectCounts(0, 4, 1)
	if !held() {
		t.Fatal("the still ended a hold that a screenshot uses")
	}
}

// --- Changes while a request for a still is on its way ----------------------

func TestConsolePageTurnedOffBeforeTheCaptureAsksNothing(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.page.touched()
	h.page.open()
	h.expectScreen(consoleScreen)

	// The request waits for its worker when the mode goes off.
	h.page.setMode(ConsolePageOff)
	h.drain()
	h.expectScreen(consoleHomeScreen)
	h.expectCounts(0, 0, 0)
	if asks := h.asks(); asks != 0 {
		t.Fatalf("the page asked the capture %d times with the mode off", asks)
	}
}

func TestConsolePageLeftBeforeTheCaptureAsksNothing(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.page.touched()
	h.page.open()
	h.expectScreen(consoleScreen)

	// A swipe leaves the page while the request waits for its worker.
	h.swipeLeft()
	h.drain()
	h.expectCounts(0, 0, 0)
	if asks := h.asks(); asks != 0 {
		t.Fatalf("the page asked the capture %d times after it was left", asks)
	}
}

func TestConsolePageStartsNoVideoForAShowingThatEndedDuringTheFirstWait(t *testing.T) {
	for name, end := range map[string]func(h *consoleTest){
		"the mode goes off":       func(h *consoleTest) { h.page.setMode(ConsolePageOff) },
		"the backlight dims":      func(h *consoleTest) { h.backlight(32) },
		"the backlight turns off": func(h *consoleTest) { h.backlight(0) },
		"a swipe leaves the page": func(h *consoleTest) { h.swipeLeft() },
		"the menu comes up":       func(h *consoleTest) { h.native.setScreen("menu_screen") },
		"OS Services takes over":  func(h *consoleTest) { h.ownVideo(true) },
		"the native process restarts": func(h *consoleTest) {
			h.page.nativeRestarted()
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := useConsolePage(t, ConsolePageSwipe)
			h.native.duringStill = func(call int) {
				if call == 1 {
					end(h)
				}
			}
			h.swipeRight()
			if asks := h.asks(); asks != 1 {
				t.Fatalf("the page asked the capture %d times, want once", asks)
			}
			// The video was stopped and stays stopped.
			h.expectCounts(0, 0, 0)
			h.expectShown(0)
		})
	}
}

func TestConsolePageShowsNoStillOfAShowingThatEnded(t *testing.T) {
	for name, end := range map[string]func(h *consoleTest){
		"the mode goes off":           func(h *consoleTest) { h.page.setMode(ConsolePageOff) },
		"the backlight dims":          func(h *consoleTest) { h.backlight(32) },
		"the menu comes up":           func(h *consoleTest) { h.native.setScreen("menu_screen") },
		"OS Services takes over":      func(h *consoleTest) { h.ownVideo(true) },
		"the native process restarts": func(h *consoleTest) { h.page.nativeRestarted() },
	} {
		t.Run(name+" while a viewer is connected", func(t *testing.T) {
			h := useConsolePage(t, ConsolePageSwipe)
			h.native.running = true
			h.native.afterStill = func(call int) {
				if call == 1 {
					end(h)
				}
			}
			h.swipeRight()
			// The capture made the still; it does not come into the picture
			// and the page does not say that it has one.
			h.expectCounts(1, 0, 0)
			h.expectShown(0)
			h.expectLabel("console_resolution", "")
		})
		t.Run(name+" while the video starts", func(t *testing.T) {
			h := useConsolePage(t, ConsolePageSwipe)
			h.native.afterStill = func(call int) {
				if call == 2 {
					end(h)
				}
			}
			h.swipeRight()
			// The video that was started for the still is released.
			h.expectCounts(1, 1, 1)
			h.expectShown(0)
			h.expectLabel("console_resolution", "")
		})
	}
}

// The backlight dims while the frame is on its way: the page is left, and
// the frame comes into no picture, also when the display is lit again.
func TestConsolePageDropsTheStillWhenTheBacklightDimsDuringTheCapture(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.native.duringStill = func(call int) {
		if call == 1 {
			h.backlight(32)
		}
	}
	h.swipeRight()
	h.expectShown(0)
	h.expectScreen(consoleHomeScreen)

	h.backlight(64)
	h.advance(time.Minute)
	h.expectShown(0)
	h.expectScreen(consoleHomeScreen)
	if asks := h.asks(); asks != 1 {
		t.Fatalf("the page asked for %d stills, want 1", asks)
	}
}

// A page that is up on a display that is lit again takes a still. The page
// leaves when the display dims, so this is a page that came up while dim.
func TestConsolePageTakesAStillWhenTheBacklightLightsItAgain(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.backlight(32)
	h.page.open()
	h.drain()
	h.expectScreen(consoleScreen)
	h.expectShown(0)

	h.backlight(64)
	h.expectCounts(1, 0, 0)
	h.expectShown(1)
	h.expectPicture()
}

func TestConsolePageAsksNothingWhenAnotherScreenComesUpFirst(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	// The menu comes up after the page saw the home page and before the
	// display switches.
	h.native.duringSwitch = func(to string) {
		if to == consoleScreen {
			h.native.setScreen("menu_screen")
		}
	}
	h.swipeRight()
	h.expectScreen("menu_screen")
	h.expectCounts(0, 0, 0)
	if asks := h.asks(); asks != 0 {
		t.Fatalf("the page asked the capture %d times for a showing that did not happen", asks)
	}
	h.advance(time.Hour)
	if asks := h.asks(); asks != 0 {
		t.Fatalf("the page asked the capture %d times from the menu", asks)
	}
}

func TestConsolePageKeepsTheStillOfAnEarlierShowingWhenTheNextGetsNone(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	pause := func(paused bool) {
		videoPauseMu.Lock()
		defer videoPauseMu.Unlock()
		if paused {
			videoPausedBy, videoPauseForHiddenTab = &Session{}, false
		} else {
			videoPausedBy = nil
		}
	}
	t.Cleanup(func() { pause(false) })

	// The page goes away and comes up again while its first request waits
	// for the frame. Then the video stops, so the second showing gets no
	// frame of its own.
	h.native.afterStill = func(call int) {
		if call != 1 {
			return
		}
		h.swipeLeft()
		h.page.open()
		h.native.mu.Lock()
		h.native.running = false
		h.native.mu.Unlock()
		pause(true)
	}
	h.swipeRight()
	h.expectScreen(consoleScreen)

	// The second showing asked for itself, and the still of the first
	// showing is up as the last still.
	if asks := h.asks(); asks != 2 {
		t.Fatalf("the page asked the capture %d times, want once for each showing", asks)
	}
	h.expectCounts(1, 0, 0)
	h.expectShown(1)
	h.expectPicture()
}

func TestConsolePageEachShowingGetsItsOwnStill(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.native.afterStill = func(call int) {
		if call == 1 {
			h.swipeLeft()
			h.page.open()
		}
	}
	h.swipeRight()
	h.expectCounts(2, 0, 0)
	h.expectShown(2)
	h.expectPicture()
}

func TestConsolePageFollowsTheOwnerOfTheVideoWhileItIsUp(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.swipeRight()
	h.expectPicture()
	h.advance(10 * time.Second)

	// OS Services takes the video while the picture is up.
	h.ownVideo(true)
	h.expectMessage("Not available")
	h.advance(time.Minute)
	h.expectMessage("Not available")
	h.expectCounts(1, 0, 0)

	// It gives the video back: the last still is up, and a
	// new one comes when the computer has had its time.
	h.ownVideo(false)
	h.expectPicture()
	h.expectCounts(1, 0, 0)
	h.advance(hardwareCaptureRestartDelay)
	h.expectCounts(2, 0, 0)
	h.expectShown(2)
	h.expectPicture()
}

func TestConsolePageThatCameUpWithoutTheVideoGetsItsStillLater(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.ownVideo(true)
	h.swipeRight()
	h.expectMessage("Not available")

	h.ownVideo(false)
	h.advance(hardwareCaptureRestartDelay)
	h.expectCounts(1, 0, 0)
	h.expectPicture()

	// A takeover that ends before the time is over starts no capture.
	h.ownVideo(true)
	h.ownVideo(false)
	h.ownVideo(true)
	h.advance(time.Minute)
	h.expectCounts(1, 0, 0)
	h.expectMessage("Not available")
}

func TestConsolePageADeniedVideoStartUsesNoWakeInterval(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	videoPauseMu.Lock()
	videoPausedBy, videoPauseForHiddenTab = &Session{}, false
	videoPauseMu.Unlock()
	t.Cleanup(func() {
		videoPauseMu.Lock()
		videoPausedBy = nil
		videoPauseMu.Unlock()
	})

	h.swipeRight()
	h.expectCounts(0, 0, 0)
	h.swipeLeft()

	// The upload is over five seconds later. The page never started the
	// video, so it may start it now.
	videoPauseMu.Lock()
	videoPausedBy = nil
	videoPauseMu.Unlock()
	h.advance(5 * time.Second)
	h.swipeRight()
	h.expectCounts(1, 1, 1)
	h.expectPicture()
}

func TestConsolePageSettingIsSavedAndAppliedInOneStep(t *testing.T) {
	h := useConsolePage(t, ConsolePageOff)
	entered, proceed := make(chan struct{}), make(chan struct{})
	originalSave := consolePageSave
	t.Cleanup(func() { consolePageSave = originalSave })
	// The change to rotate is held after its save and before it is applied.
	consolePageSave = func() error {
		if config.ConsolePage == ConsolePageRotate {
			close(entered)
			<-proceed
		}
		return nil
	}

	first := make(chan error, 1)
	go func() { first <- rpcSetConsolePage(ConsolePageSettings{Mode: ConsolePageRotate}) }()
	<-entered
	second := make(chan error, 1)
	go func() { second <- rpcSetConsolePage(ConsolePageSettings{Mode: ConsolePageOff}) }()
	select {
	case <-second:
		t.Fatal("a second change went through while the first was saved and not yet applied")
	case <-time.After(100 * time.Millisecond):
	}
	close(proceed)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}

	settings, err := rpcGetConsolePage()
	if err != nil {
		t.Fatal(err)
	}
	h.page.mu.Lock()
	applied := h.page.mode
	h.page.mu.Unlock()
	if settings.Mode != ConsolePageOff || applied != ConsolePageOff {
		t.Fatalf("the setting reads %q and the display has %q; want off for both", settings.Mode, applied)
	}
}

func TestVideoForAStillIsNotStartedAgainstAPauseOrOSServices(t *testing.T) {
	h := useConsolePage(t, ConsolePageOff)
	pause := func(session *Session, hiddenTab bool) {
		videoPauseMu.Lock()
		defer videoPauseMu.Unlock()
		videoPausedBy, videoPauseForHiddenTab = session, hiddenTab
	}
	t.Cleanup(func() { pause(nil, false) })

	// A browser paused the video for a hidden tab. A screenshot may start
	// it; a still of the display must not, because the encoder's frames
	// go to that browser.
	pause(&Session{}, true)
	if _, ok := startVideoForStill(); ok {
		t.Fatal("the video started for a still against the pause of a hidden tab")
	}
	h.expectCounts(0, 0, 0)
	if !startScreenshotVideo() {
		t.Fatal("the video did not start for a screenshot during the pause of a hidden tab")
	}
	screenshotMu.Lock()
	screenshotTimer.Stop()
	screenshotUntil = time.Time{}
	screenshotMu.Unlock()
	h.expectCounts(0, 1, 0)

	pause(&Session{}, false)
	if _, ok := startVideoForStill(); ok {
		t.Fatal("the video started for a still against a pause")
	}

	pause(nil, false)
	osServices = &osServicesService{}
	osServices.video.edid.Store("")
	osServices.video.owned.Store(true)
	if _, ok := startVideoForStill(); ok {
		t.Fatal("the video started for a still while OS Services owns it")
	}
	h.expectCounts(0, 1, 0)
}

func TestVideoForAStillDoesNotPutOffTheHDMISleep(t *testing.T) {
	h := useConsolePage(t, ConsolePageOff)
	h.native.sleepSupported = true
	config.VideoSleepAfterSec = 3600

	// The sleep is due in an hour. A still in between leaves it there.
	startVideoSleepModeTicker()
	due, running := videoSleepModeDeadline()
	if !running {
		t.Fatal("the sleep ticker does not run")
	}
	time.Sleep(5 * time.Millisecond)
	release, ok := startVideoForStill()
	if !ok {
		t.Fatal("the video did not start for a still")
	}
	release()
	h.expectCounts(0, 1, 1)
	if after, running := videoSleepModeDeadline(); !running || !after.Equal(due) {
		t.Fatalf("the sleep is due at %v (running %v) after a still, it was due at %v", after, running, due)
	}

	// A screenshot is a use of the video by a person: the time starts again.
	time.Sleep(5 * time.Millisecond)
	if !startScreenshotVideo() {
		t.Fatal("the video did not start for a screenshot")
	}
	// The hold of the screenshot ends now, as its timer would end it.
	screenshotMu.Lock()
	screenshotTimer.Stop()
	screenshotUntil = time.Now()
	screenshotMu.Unlock()
	releaseScreenshotVideo()
	if after, running := videoSleepModeDeadline(); !running || !after.After(due) {
		t.Fatalf("the sleep is due at %v (running %v) after a screenshot, want later than %v", after, running, due)
	}

	// The chip has slept for a minute. A still wakes it, and it sleeps
	// again at once.
	videoSleepModeLock.Lock()
	videoSleepModeAt = time.Now().Add(-time.Minute)
	videoSleepModeLock.Unlock()
	release, _ = startVideoForStill()
	release()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.native.mu.Lock()
		sleeps := h.native.sleeps
		h.native.mu.Unlock()
		if sleeps == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the chip was told to sleep %d times after the still, want once", sleeps)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestVideoForAStillStartsNoSleepTickerWhereNoneRan(t *testing.T) {
	h := useConsolePage(t, ConsolePageOff)
	h.native.sleepSupported = true
	// The sleep is turned off in the settings.
	release, ok := startVideoForStill()
	if !ok {
		t.Fatal("the video did not start for a still")
	}
	release()
	if at, running := videoSleepModeDeadline(); running {
		t.Fatalf("a sleep is due at %v after a still, with the sleep turned off", at)
	}
}

// After a start the display is on the boot screen, and the home page comes
// up when the network does. The rotation must not replace a home page that
// has just appeared: the console page was seen before the home page.
func TestConsolePageRotationGivesALateHomePageAWholeInterval(t *testing.T) {
	h := useConsolePage(t, ConsolePageOff)
	h.native.running = true
	h.native.setScreen("boot_screen")
	h.backlight(0)

	// The start: the mode of the config, then the backlight.
	h.page.setMode(ConsolePageRotate)
	h.backlight(64)

	// The home page comes up a second before the first interval ends.
	h.advance(consoleRotateInterval - time.Second)
	h.native.setScreen(consoleHomeScreen)
	h.advance(time.Second)
	h.expectScreen(consoleHomeScreen)
	h.expectCounts(0, 0, 0)

	// It has a whole interval, then the rotation is as always.
	h.advance(consoleRotateInterval - time.Second)
	h.expectScreen(consoleHomeScreen)
	h.advance(time.Second)
	h.expectScreen(consoleScreen)
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleHomeScreen)
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleScreen)
}

// A native process that starts again shows its boot screen, then the home
// page. The time of the rotation that ran before must not bring the console
// page up on that new home page at once.
func TestConsolePageRotationStartsAgainWhenTheNativeProcessRestarts(t *testing.T) {
	h := useConsolePage(t, ConsolePageRotate)
	h.native.running = true

	h.advance(10 * time.Second)
	h.native.setScreen("boot_screen")
	h.page.nativeRestarted()
	h.advance(4 * time.Second)
	h.native.setScreen(consoleHomeScreen)

	// The old interval would end here.
	h.advance(time.Second)
	h.expectScreen(consoleHomeScreen)

	// The new one ends on a home page that was not up when it started.
	h.advance(10 * time.Second)
	h.expectScreen(consoleHomeScreen)
	h.advance(consoleRotateInterval - time.Second)
	h.expectScreen(consoleHomeScreen)
	h.advance(time.Second)
	h.expectScreen(consoleScreen)
}

// A touch that leaves the home page up starts a whole interval for it.
func TestConsolePageRotationAfterATouchWaitsOneInterval(t *testing.T) {
	h := useConsolePage(t, ConsolePageRotate)
	h.native.running = true
	h.native.setScreen("menu_screen")

	h.advance(20 * time.Second)
	// The swipe back to the home page: the touch comes first.
	h.page.touched()
	h.native.setScreen(consoleHomeScreen)
	h.advance(consoleRotateInterval - time.Second)
	h.expectScreen(consoleHomeScreen)
	h.advance(time.Second)
	h.expectScreen(consoleScreen)
}

// consoleLog takes the log of the console page for a test.
func consoleLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	original := consoleLogger
	logger := zerolog.New(&out)
	consoleLogger = &logger
	t.Cleanup(func() { consoleLogger = original })
	return &out
}

func expectLogged(t *testing.T, out *bytes.Buffer, want ...string) {
	t.Helper()
	for _, line := range want {
		if !strings.Contains(out.String(), line) {
			t.Fatalf("the log has no %q:\n%s", line, out.String())
		}
	}
}

// A tester reads from the log what the page did: one video start in the
// interval, and none against a viewer that paused the video.
func TestConsolePageLogsItsVideoStarts(t *testing.T) {
	out := consoleLog(t)
	h := useConsolePage(t, ConsolePageSwipe)

	h.swipeRight()
	h.expectCounts(1, 1, 1)
	expectLogged(t, out,
		`"level":"debug","showing":1,"lit":true,"os_services":false,"message":"showing begins"`,
		`"level":"debug","showing":1,"message":"video started for a still"`,
		`"message":"frame taken after the video start, video released"`,
		`"for_this_showing":true,"width":1920,"height":1080,"message":"still shown"`)

	out.Reset()
	h.swipeLeft()
	h.advance(20 * time.Second)
	h.swipeRight()
	h.expectCounts(1, 1, 1)
	expectLogged(t, out, `"since_last_start":20000,"limit":30000,"message":"no video start: one start for a still in this time, the page keeps what it shows"`)
	if strings.Contains(out.String(), "video started for a still") {
		t.Fatalf("the log says that the video was started inside the interval:\n%s", out.String())
	}

	out.Reset()
	h.swipeLeft()
	videoPauseMu.Lock()
	videoPausedBy, videoPauseForHiddenTab = &Session{}, false
	videoPauseMu.Unlock()
	t.Cleanup(func() {
		videoPauseMu.Lock()
		videoPausedBy = nil
		videoPauseMu.Unlock()
	})
	h.advance(time.Minute)
	h.swipeRight()
	h.expectCounts(1, 1, 1)
	expectLogged(t, out, `"level":"info","showing":3,"message":"no video start: a viewer paused the video, or OS Services has it"`)
}

func TestConsolePageLogsARefusedStillAsAWarning(t *testing.T) {
	out := consoleLog(t)
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true
	h.native.stillErr = errors.New("the frame has no usable size")

	h.swipeRight()
	h.expectShown(0)
	expectLogged(t, out, `"level":"warn","showing":1,"error":"the frame has no usable size","message":"the native process refused the still"`)
}
