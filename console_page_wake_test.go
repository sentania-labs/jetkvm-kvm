package kvm

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/usbgadget"
)

// consoleWakeTest lets the page wake the screen of the computer, and counts
// how often it does.
type consoleWakeTest struct {
	*consoleTest
	actions []consoleWakeAction
	busy    string
	unready string
}

func useConsoleWake(t *testing.T, mode string) *consoleWakeTest {
	t.Helper()
	w := &consoleWakeTest{consoleTest: useConsolePage(t, mode)}
	w.page.wake = func(action consoleWakeAction) error {
		w.actions = append(w.actions, action)
		return nil
	}
	w.page.wakeBusy = func() string { return w.busy }
	w.page.wakeUnready = func(consoleWakeAction) string { return w.unready }
	return w
}

func (w *consoleWakeTest) expectActions(want int) {
	w.t.Helper()
	w.drain()
	if len(w.actions) != want {
		w.t.Fatalf("%d wake actions, want %d", len(w.actions), want)
	}
	for _, action := range w.actions {
		if action != consoleWakeKey {
			w.t.Fatalf("the wake action was %d, want the key", action)
		}
	}
}

// touch is a touch on the page that is up.
func (w *consoleWakeTest) touch() {
	w.page.touched()
	w.drain()
}

func TestConsolePageWakesTheScreenWhenAPersonOpensIt(t *testing.T) {
	w := useConsoleWake(t, ConsolePageSwipe)

	w.swipeRight()
	w.expectScreen(consoleScreen)
	w.expectActions(1)
	// No still of the screen that is still blank, and no "No signal".
	if asks := w.asks(); asks != 0 {
		t.Fatalf("the page asked for %d stills before the screen had time to wake", asks)
	}
	w.expectMessage("Waking...")

	// The first still when the screen had time to wake.
	w.advance(consoleWakeSettle - time.Millisecond)
	w.expectCounts(0, 0, 0)
	w.advance(time.Millisecond)
	w.expectCounts(1, 1, 1)
	w.expectPicture()
	w.expectLabel("console_age", "")

	// One more, for a screen that was not ready at the first.
	w.advance(consoleWakeRefresh - time.Millisecond)
	w.expectCounts(1, 1, 1)
	w.advance(time.Millisecond)
	w.expectCounts(2, 2, 2)
	w.expectPicture()

	// And no third.
	w.advance(time.Minute)
	w.expectCounts(2, 2, 2)
	w.expectActions(1)
}

func TestConsolePageWakesTheScreenWhenAPersonTouchesIt(t *testing.T) {
	w := useConsoleWake(t, ConsolePageSwipe)
	w.native.running = true
	w.swipeRight()
	w.advance(2 * time.Minute)
	w.expectActions(1)
	w.expectCounts(2, 0, 0)

	// The touch is on the page when the page is still up a moment later.
	w.touch()
	w.expectActions(1)
	w.advance(consoleTouchSettle)
	w.expectActions(2)
	// The last still stays up, with its age, until the new one.
	w.expectPicture()
	w.expectLabel("console_age", "1 min ago")
	w.expectCounts(2, 0, 0)

	w.advance(consoleWakeSettle)
	w.expectCounts(3, 0, 0)
	w.advance(consoleWakeRefresh)
	w.expectCounts(4, 0, 0)
	w.advance(time.Minute)
	w.expectCounts(4, 0, 0)
	w.expectActions(2)
}

func TestConsolePageASwipeAwayWakesNothing(t *testing.T) {
	w := useConsoleWake(t, ConsolePageSwipe)
	w.native.running = true
	w.swipeRight()
	w.advance(time.Minute)
	w.expectActions(1)

	// The swipe to the left is a touch on the page, and then it is gone.
	w.swipeLeft()
	w.advance(time.Minute)
	w.expectActions(1)
	w.expectCounts(2, 0, 0)

	// A touch on the home page wakes nothing either.
	w.touch()
	w.advance(time.Minute)
	w.expectActions(1)
}

func TestConsolePageRotationNeverWakesTheScreen(t *testing.T) {
	w := useConsoleWake(t, ConsolePageRotate)

	for range 6 {
		w.advance(consoleRotateInterval)
	}
	w.expectScreen(consoleHomeScreen)
	w.expectActions(0)
	// The rotation took its stills as always, one video start for each.
	w.expectCounts(3, 3, 3)
}

// Without the wake action the page does what it did before: its still at
// once.
func TestConsolePageWakesNoScreenItMustLeaveAlone(t *testing.T) {
	for name, set := range map[string]func(w *consoleWakeTest){
		"a session is connected":       func(w *consoleWakeTest) { w.busy = "a session is connected" },
		"USB is not configured":        func(w *consoleWakeTest) { w.unready = "USB is not configured by the computer" },
		"the action is none":           func(w *consoleWakeTest) { w.page.wakeAction = consoleWakeNone },
		"the backlight is not lit yet": func(w *consoleWakeTest) { consoleDisplayLit.Store(false) },
	} {
		t.Run(name, func(t *testing.T) {
			w := useConsoleWake(t, ConsolePageSwipe)
			w.native.running = true
			set(w)

			w.swipeRight()
			w.expectScreen(consoleScreen)
			w.expectActions(0)
			consoleDisplayLit.Store(true)
			w.touch()
			w.advance(consoleTouchSettle)
			if name != "the backlight is not lit yet" {
				w.expectActions(0)
				w.expectCounts(1, 0, 0)
				w.expectPicture()
			}
		})
	}
}

func TestConsolePageOffWakesNothing(t *testing.T) {
	w := useConsoleWake(t, ConsolePageOff)
	w.swipeRight()
	w.touch()
	// The page is up against the mode, as if the display were asked from
	// elsewhere: a touch still wakes nothing.
	w.native.setScreen(consoleScreen)
	w.touch()
	w.advance(time.Minute)
	w.expectActions(0)
	w.expectCounts(0, 0, 0)
}

func TestConsolePageWakesTheScreenAtMostOnceInTheInterval(t *testing.T) {
	w := useConsoleWake(t, ConsolePageSwipe)
	w.native.running = true
	w.swipeRight()
	w.expectActions(1)

	// Touches, and a swipe away and back, inside the interval.
	for range 20 {
		w.advance(400 * time.Millisecond)
		w.touch()
	}
	w.swipeLeft()
	w.swipeRight()
	w.expectActions(1)

	// The page that was opened again without the action has its still at
	// once, as a page always had.
	w.expectScreen(consoleScreen)
	w.expectPicture()

	w.advance(consoleWakeActionInterval)
	w.touch()
	w.advance(consoleTouchSettle)
	w.expectActions(2)
}

// A person asked: the two stills are taken also when a showing of the
// rotation has just used the one video start of its interval. The wake
// action is done at most once in its own interval, which bounds them.
func TestConsolePageStillsAfterAWakeActionAreNotHeldBackByTheWakeLimit(t *testing.T) {
	w := useConsoleWake(t, ConsolePageRotate)

	w.advance(consoleRotateInterval)
	w.expectScreen(consoleScreen)
	w.expectCounts(1, 1, 1)

	w.advance(5 * time.Second)
	w.touch()
	w.advance(consoleTouchSettle)
	w.expectActions(1)
	w.advance(consoleWakeSettle)
	w.expectCounts(2, 2, 2)
	w.advance(consoleWakeRefresh)
	w.expectCounts(3, 3, 3)

	// More touches inside the interval of the action start nothing.
	for range 10 {
		w.advance(500 * time.Millisecond)
		w.touch()
	}
	w.expectActions(1)
	w.expectCounts(3, 3, 3)
}

func TestConsolePageShowsNoSignalOnlyAfterTheWait(t *testing.T) {
	w := useConsoleWake(t, ConsolePageSwipe)
	w.native.signal = false

	w.swipeRight()
	w.expectMessage("Waking...")
	w.advance(consoleWakeSettle - time.Millisecond)
	w.expectMessage("Waking...")
	w.advance(time.Millisecond)
	w.expectMessage("No signal")

	// The screen wakes late: the second still has it.
	w.native.signal = true
	w.advance(consoleWakeRefresh)
	w.expectPicture()

	// A touch on a page that says "No signal" does not say it again
	// before the wait is over.
	w.native.signal = false
	w.swipeLeft()
	w.advance(time.Minute)
	w.swipeRight()
	w.advance(consoleWakeSettle + consoleWakeRefresh)
	w.expectMessage("No signal")
	w.advance(time.Minute)
	w.touch()
	w.advance(consoleTouchSettle)
	w.expectMessage("Waking...")
}

// The stills after the wake action are for the showing that it was done
// for, on a lit display.
func TestConsolePageStillsAfterAWakeActionKeepTheRulesOfTheShowing(t *testing.T) {
	for name, leave := range map[string]func(w *consoleWakeTest){
		"the page was left":   func(w *consoleWakeTest) { w.swipeLeft() },
		"the backlight dims":  func(w *consoleWakeTest) { w.backlight(32) },
		"the mode goes off":   func(w *consoleWakeTest) { w.page.setMode(ConsolePageOff) },
		"the native restarts": func(w *consoleWakeTest) { w.page.nativeRestarted() },
	} {
		t.Run(name, func(t *testing.T) {
			w := useConsoleWake(t, ConsolePageSwipe)
			w.swipeRight()
			w.expectActions(1)
			w.advance(time.Second)
			leave(w)
			w.advance(time.Minute)
			w.expectCounts(0, 0, 0)
			if asks := w.asks(); asks != 0 {
				t.Fatalf("the page asked for %d stills", asks)
			}
		})
	}
}

// A video start that is refused leaves the page with what it had, not with
// the text of the wait.
func TestConsolePageStopsWaitingWhenTheVideoIsNotStarted(t *testing.T) {
	w := useConsoleWake(t, ConsolePageSwipe)
	videoPauseMu.Lock()
	videoPausedBy, videoPauseForHiddenTab = &Session{}, false
	videoPauseMu.Unlock()
	t.Cleanup(func() {
		videoPauseMu.Lock()
		videoPausedBy = nil
		videoPauseMu.Unlock()
	})

	w.swipeRight()
	w.expectMessage("Waking...")
	w.advance(consoleWakeSettle)
	w.expectCounts(0, 0, 0)
	w.native.mu.Lock()
	defer w.native.mu.Unlock()
	if !w.native.hidden["console_message"] {
		t.Fatal("the page still says that it waits")
	}
}

func useConsoleWakeKeys(t *testing.T, report func(key byte, press bool) error) *[]string {
	t.Helper()
	var events []string
	originalKey, originalMouse, originalSleep := consoleWakeKeypress, consoleWakeMoveMouse, consoleWakeSleep
	consoleWakeKeypress = func(key byte, press bool) error {
		events = append(events, fmt.Sprintf("key %#x %v", key, press))
		return report(key, press)
	}
	consoleWakeMoveMouse = func(dx, dy int8) error {
		events = append(events, fmt.Sprintf("mouse %d %d", dx, dy))
		return nil
	}
	consoleWakeSleep = func(d time.Duration) { events = append(events, "hold "+d.String()) }
	t.Cleanup(func() {
		consoleWakeKeypress, consoleWakeMoveMouse, consoleWakeSleep = originalKey, originalMouse, originalSleep
	})
	return &events
}

func TestConsoleWakeActionIsOneEscapePressAndRelease(t *testing.T) {
	events := useConsoleWakeKeys(t, func(byte, bool) error { return nil })
	if consoleWakeDefault != consoleWakeKey {
		t.Fatalf("the wake action in use is %d, want the key", consoleWakeDefault)
	}
	if err := performConsoleWake(consoleWakeDefault); err != nil {
		t.Fatal(err)
	}
	if want := []string{"key 0x29 true", "hold 50ms", "key 0x29 false"}; !slices.Equal(*events, want) {
		t.Fatalf("the wake action did %v, want %v", *events, want)
	}
}

func TestConsoleWakeActionNoneDoesNothingAndMouseSendsNoKey(t *testing.T) {
	events := useConsoleWakeKeys(t, func(byte, bool) error { return nil })
	if err := performConsoleWake(consoleWakeNone); err != nil || len(*events) != 0 {
		t.Fatalf("no action did %v (%v)", *events, err)
	}
	if err := performConsoleWake(consoleWakeMouse); err != nil {
		t.Fatal(err)
	}
	if want := []string{"mouse 2 2", "mouse -2 -2"}; !slices.Equal(*events, want) {
		t.Fatalf("the mouse action did %v, want %v", *events, want)
	}
}

// Whatever fails, the release is sent: the key is not left down.
func TestConsoleWakeKeyIsReleasedWhateverFails(t *testing.T) {
	t.Run("the press fails", func(t *testing.T) {
		events := useConsoleWakeKeys(t, func(_ byte, press bool) error {
			if press {
				return errors.New("write failed")
			}
			return nil
		})
		if err := performConsoleWake(consoleWakeKey); err == nil {
			t.Fatal("no error for a press that failed")
		}
		if want := []string{"key 0x29 true", "key 0x29 false"}; !slices.Equal(*events, want) {
			t.Fatalf("the wake action did %v, want %v", *events, want)
		}
	})
	t.Run("the release fails twice", func(t *testing.T) {
		releases := 0
		events := useConsoleWakeKeys(t, func(_ byte, press bool) error {
			if press {
				return nil
			}
			releases++
			if releases < 3 {
				return errors.New("write failed")
			}
			return nil
		})
		if err := performConsoleWake(consoleWakeKey); err != nil {
			t.Fatalf("the release went through at the third try: %v", err)
		}
		if want := []string{"key 0x29 true", "hold 50ms", "key 0x29 false", "key 0x29 false", "key 0x29 false"}; !slices.Equal(*events, want) {
			t.Fatalf("the wake action did %v, want %v", *events, want)
		}
	})
	t.Run("the release always fails", func(t *testing.T) {
		events := useConsoleWakeKeys(t, func(_ byte, press bool) error {
			if press {
				return nil
			}
			return errors.New("write failed")
		})
		if err := performConsoleWake(consoleWakeKey); err == nil {
			t.Fatal("no error for a release that failed")
		}
		if got := strings.Count(strings.Join(*events, ";"), "key 0x29 false"); got != consoleWakeReleaseTries {
			t.Fatalf("%d releases were sent, want %d", got, consoleWakeReleaseTries)
		}
	})
	t.Run("the hold panics", func(t *testing.T) {
		events := useConsoleWakeKeys(t, func(byte, bool) error { return nil })
		consoleWakeSleep = func(time.Duration) { panic("stopped") }
		func() {
			defer func() { _ = recover() }()
			_ = performConsoleWake(consoleWakeKey)
		}()
		if want := []string{"key 0x29 true", "key 0x29 false"}; !slices.Equal(*events, want) {
			t.Fatalf("the wake action did %v, want %v", *events, want)
		}
	})
}

type consoleWakeUSBState struct {
	state     string
	suspended bool
	keyboard  bool
}

func (u consoleWakeUSBState) GetUsbState() string  { return u.state }
func (u consoleWakeUSBState) IsBusSuspended() bool { return u.suspended }
func (u consoleWakeUSBState) HasKeyboard() bool    { return u.keyboard }

func TestConsoleWakeActionNeedsAConfiguredUSBDevice(t *testing.T) {
	ready := consoleWakeUSBState{state: usbgadget.USBStateConfigured, keyboard: true}
	for name, tc := range map[string]struct {
		usb    consoleWakeUSBState
		action consoleWakeAction
		mouse  bool
		ready  bool
	}{
		"configured, keyboard on":          {usb: ready, action: consoleWakeKey, ready: true},
		"not attached":                     {usb: consoleWakeUSBState{state: usbgadget.USBStateNotAttached, keyboard: true}, action: consoleWakeKey},
		"the computer has not set it up":   {usb: consoleWakeUSBState{state: usbgadget.USBStateDefault, keyboard: true}, action: consoleWakeKey},
		"the bus is suspended":             {usb: consoleWakeUSBState{state: usbgadget.USBStateConfigured, suspended: true, keyboard: true}, action: consoleWakeKey},
		"the keyboard is turned off":       {usb: consoleWakeUSBState{state: usbgadget.USBStateConfigured}, action: consoleWakeKey},
		"mouse action, mouse turned off":   {usb: ready, action: consoleWakeMouse},
		"mouse action, mouse turned on":    {usb: ready, action: consoleWakeMouse, mouse: true, ready: true},
		"mouse action needs no keyboard":   {usb: consoleWakeUSBState{state: usbgadget.USBStateConfigured}, action: consoleWakeMouse, mouse: true, ready: true},
		"key action needs no mouse":        {usb: ready, action: consoleWakeKey, mouse: false, ready: true},
		"unknown state":                    {usb: consoleWakeUSBState{state: usbgadget.USBStateUnknown, keyboard: true}, action: consoleWakeKey},
		"suspended and keyboard off":       {usb: consoleWakeUSBState{state: usbgadget.USBStateConfigured, suspended: true}, action: consoleWakeKey},
		"not attached with mouse action":   {usb: consoleWakeUSBState{state: usbgadget.USBStateNotAttached, keyboard: true}, action: consoleWakeMouse, mouse: true},
		"addressed but not yet configured": {usb: consoleWakeUSBState{state: "addressed", keyboard: true}, action: consoleWakeKey},
	} {
		t.Run(name, func(t *testing.T) {
			reason := consoleWakeUnreadyOn(tc.usb, tc.action, tc.mouse)
			if (reason == "") != tc.ready {
				t.Fatalf("the reason is %q, want ready %v", reason, tc.ready)
			}
		})
	}
}

func TestConsoleWakeActionLeavesAComputerAloneThatSomeoneWorksOn(t *testing.T) {
	originalVNC, originalSession, originalServices := consoleVNCViewers, currentSession, osServices
	viewers := 0
	consoleVNCViewers = func() int { return viewers }
	currentSession, osServices = nil, nil
	t.Cleanup(func() {
		consoleVNCViewers, currentSession, osServices = originalVNC, originalSession, originalServices
	})

	if reason := consoleWakeBusy(); reason != "" {
		t.Fatalf("nobody is connected, the reason is %q", reason)
	}

	viewers = 1
	if reason := consoleWakeBusy(); reason != "a VNC viewer is connected" {
		t.Fatalf("a VNC viewer is connected, the reason is %q", reason)
	}
	viewers = 0

	currentSession = &Session{}
	if reason := consoleWakeBusy(); reason != "a session is connected" {
		t.Fatalf("a session is connected, the reason is %q", reason)
	}
	currentSession = nil

	activeSessionsMutex.Lock()
	actionSessions++
	activeSessionsMutex.Unlock()
	t.Cleanup(func() {
		activeSessionsMutex.Lock()
		actionSessions--
		activeSessionsMutex.Unlock()
	})
	if reason := consoleWakeBusy(); reason != "a session is connected" {
		t.Fatalf("a cloud session is counted, the reason is %q", reason)
	}
}
