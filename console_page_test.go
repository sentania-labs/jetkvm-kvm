package kvm

import (
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/native"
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

func (n *consoleNative) SwitchToScreenIf(screen string, from []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(from) == 0 || slices.Contains(from, n.screen) {
		n.screen = screen
	}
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

func (n *consoleNative) VideoConsoleStill(timeout time.Duration) (*native.ConsoleStill, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.asks = append(n.asks, timeout)
	if !n.running || !n.signal {
		return nil, native.ErrSnapshotNoFrame
	}
	n.stills++
	return &native.ConsoleStill{SourceWidth: 1920, SourceHeight: 1080}, nil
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

func (h *consoleTest) expectMessage(title, text string) {
	h.t.Helper()
	h.expectLabel("console_message_title", title)
	h.expectLabel("console_message_text", text)
	h.expectLabel("console_resolution", "")
	h.expectLabel("console_age", "")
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
	h.expectLabel("console_age", "")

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
	h.expectLabel("console_age", "")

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

			// On the console page nothing is captured either.
			h.backlight(level)
			h.advance(10 * time.Minute)
			h.expectScreen(consoleScreen)
			h.expectCounts(1, 0, 0)

			// The page is lit again: it takes a fresh still.
			h.backlight(64)
			h.expectCounts(2, 0, 0)
			h.expectLabel("console_age", "")
		})
	}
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
	h.expectLabel("console_age", "")

	// Within the interval the last still comes up again, with its age.
	h.swipeLeft()
	h.advance(20 * time.Second)
	h.swipeRight()
	h.expectCounts(1, 1, 1)
	h.expectPicture()
	h.expectLabel("console_age", "20 s ago")
	h.expectLabel("console_resolution", "1920 x 1080")

	// The age follows the clock while the page is up.
	h.advance(consoleAgeInterval)
	h.expectLabel("console_age", "25 s ago")

	h.swipeLeft()
	h.advance(consoleWakeInterval - 25*time.Second - time.Nanosecond)
	h.swipeRight()
	h.expectCounts(1, 1, 1)
	h.expectLabel("console_age", "29 s ago")

	// Exactly one interval after the showing that woke the capture.
	h.swipeLeft()
	h.advance(time.Nanosecond)
	h.swipeRight()
	h.expectCounts(2, 2, 2)
	h.expectLabel("console_age", "")
}

func TestConsolePageRotationGetsAFreshStillEachTimeWithNobodyConnected(t *testing.T) {
	h := useConsolePage(t, ConsolePageRotate)

	for showing := 1; showing <= 4; showing++ {
		h.advance(consoleRotateInterval)
		h.expectScreen(consoleScreen)
		h.expectCounts(showing, showing, showing)
		h.expectLabel("console_age", "")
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
		h.expectLabel("console_age", "")
		h.swipeLeft()
		h.advance(2 * time.Second)
	}
}

func TestConsolePageSaysNoSignal(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.signal = false

	h.swipeRight()
	h.expectScreen(consoleScreen)
	h.expectMessage("No signal", "The computer is sending no picture")
	// The video was started for the try and is released.
	h.expectCounts(0, 1, 1)

	// The limit holds for a try without a picture too.
	h.swipeLeft()
	h.advance(10 * time.Second)
	h.swipeRight()
	h.expectCounts(0, 1, 1)
	h.expectMessage("No signal", "The computer is sending no picture")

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
	h.expectMessage("Not available", "OS Services is using the video")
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
	h.expectLabel("console_age", "")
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
	h.expectLabel("console_age", "1 min ago")
}

func TestConsolePageShowsTheAgeOfAStillThatStaysUp(t *testing.T) {
	h := useConsolePage(t, ConsolePageSwipe)
	h.native.running = true

	h.swipeRight()
	h.advance(consoleStillFresh - time.Second)
	h.expectLabel("console_age", "")
	h.advance(consoleAgeInterval)
	h.expectLabel("console_age", "1 min ago")
	h.advance(2 * time.Hour)
	h.expectLabel("console_age", "2 h ago")
	h.expectCounts(1, 0, 0)

	// Nothing follows the clock when the page is gone.
	h.swipeLeft()
	h.advance(time.Hour)
	h.expectLabel("console_age", "2 h ago")
	for _, timer := range h.timers {
		if !timer.stopped && !timer.fired {
			t.Fatal("a timer runs while the page is not up")
		}
	}
}

func TestConsolePageAgeText(t *testing.T) {
	for age, want := range map[time.Duration]string{
		0:                       "1 s ago",
		20 * time.Second:        "20 s ago",
		59*time.Second + 999999: "59 s ago",
		time.Minute:             "1 min ago",
		59 * time.Minute:        "59 min ago",
		time.Hour:               "1 h ago",
		49 * time.Hour:          "49 h ago",
	} {
		if got := consoleAgeText(age); got != want {
			t.Errorf("a still of %v is %q, want %q", age, got, want)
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
	h.expectMessage("No signal", "The computer is sending no picture")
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
