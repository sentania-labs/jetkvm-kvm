package kvm

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/native"
	"go.bug.st/serial"
)

// powerNative is the display as the power item sees it.
type powerNative struct {
	native.EmptyNativeInterface
	mu     sync.Mutex
	screen string
	labels map[string]string
	shown  bool
	calls  int
	hidden map[string]bool
	dim    bool
}

func (n *powerNative) UIObjAddState(name, state string) (bool, error)   { return n.lit(name, true) }
func (n *powerNative) UIObjClearState(name, state string) (bool, error) { return n.lit(name, false) }

func (n *powerNative) lit(name string, dim bool) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if name == "power_button" {
		n.dim = dim
	}
	return true, nil
}

func (n *powerNative) UIObjShow(name string) (bool, error) { return n.visible(name, true) }
func (n *powerNative) UIObjHide(name string) (bool, error) { return n.visible(name, false) }

func (n *powerNative) visible(name string, shown bool) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.hidden[name] = !shown
	if name == "menu_btn_advanced_power" {
		n.shown = shown
		n.calls++
	}
	return true, nil
}

func (n *powerNative) UIObjSetLabelText(name, text string) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.labels[name] = text
	n.calls++
	return true, nil
}

func (n *powerNative) SwitchToScreenIf(to string, from []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if slices.Contains(from, n.screen) {
		n.screen = to
	}
}

func (n *powerNative) setScreen(screen string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.screen = screen
}

func (n *powerNative) state() (shown bool, item, button, message, screen string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	// message is what the page says in the place of the prompt.
	if !n.hidden["power_message"] {
		message = n.labels["power_message"]
	}
	return n.shown, n.labels["menu_btn_advanced_power_label"], n.labels["power_button_label"], message, n.screen
}

func useDisplayPower(t *testing.T) *powerNative {
	t.Helper()
	display := &powerNative{labels: map[string]string{}, hidden: map[string]bool{"power_message": true}, screen: "menu_advanced_screen"}
	originalNative, originalPower := nativeInstance, displayPower
	originalAnswer, originalMessage := displayPowerAnswerTimeout, displayPowerMessageTime
	nativeInstance, displayPower = display, &displayPowerState{}
	displayPowerAnswerTimeout, displayPowerMessageTime = 300*time.Millisecond, 100*time.Millisecond
	state := displayPower
	t.Cleanup(func() {
		// No timer and no command of this test reads what is put back here,
		// or what the next test puts in its place.
		state.close()
		nativeInstance, displayPower = originalNative, originalPower
		displayPowerAnswerTimeout, displayPowerMessageTime = originalAnswer, originalMessage
	})
	return display
}

// dcOutputReading sends a new reading and waits until it is in.
func dcOutputReading(t *testing.T, ext *fakeDCExtension, on bool) {
	t.Helper()
	link := extPort.dcPower()
	_, before := dcOutput(link)
	line := "0;19420;0;0;1"
	if on {
		line = "1;19420;500;9710;1"
	}
	time.Sleep(time.Millisecond)
	ext.reading(line)
	awaitReading(t, link, on, before)
}

func awaitReading(t *testing.T, link *dcPowerLink, on bool, before time.Time) {
	t.Helper()
	want := displayPowerOutputOff
	if on {
		want = displayPowerOutputOn
	}
	eventually(t, "the reading", func() bool {
		view, at := dcOutput(link)
		return view == want && at.After(before)
	})
}

// completeHold is a hold on the page as the native process reports it, with the
// readings that come in during it.
func completeHold(t *testing.T, ext *fakeDCExtension, on bool, event string) {
	t.Helper()
	displayPowerEvent("dcPowerHold")
	dcOutputReading(t, ext, on)
	displayPowerEvent(event)
}

// replaceDCLink puts another DC extension in the place of the active one. It
// returns its port and what it was sent.
func replaceDCLink(t *testing.T) (*fakeSerialPort, *fakeDCExtension) {
	t.Helper()
	port := newFakeSerialPort()
	other := &fakeDCExtension{port: port, out: make(chan string, 16), failAtOffset: -1, ignoreOffset: -1}
	if err := extPort.activate(""); err != nil {
		t.Fatal(err)
	}
	extPort.open = func(*serial.Mode) (serial.Port, error) {
		return fakeDCPort{fakeSerialPort: port, ext: other}, nil
	}
	if err := extPort.activate("dc-power"); err != nil {
		t.Fatal(err)
	}
	return port, other
}

func failureShown(t *testing.T, display *powerNative, text string) {
	t.Helper()
	eventually(t, "the failure text "+text, func() bool {
		_, _, _, message, _ := display.state()
		return message == text
	})
}

func powerCommands(ext *fakeDCExtension) []string {
	var got []string
	for _, command := range ext.received() {
		if strings.HasPrefix(command, "PWR_") {
			got = append(got, command)
		}
	}
	return got
}

func TestDisplayPowerItemIsHiddenWithoutTheDCExtension(t *testing.T) {
	ext := useFakeDCExtension(t, nil)
	display := useDisplayPower(t)
	dcOutputReading(t, ext, true)
	displayPower.refresh()
	if shown, _, _, _, _ := display.state(); !shown {
		t.Fatal("the item is not there with the DC extension and a reading")
	}

	display.setScreen(displayPowerScreen)
	for _, extension := range []string{"atx-power", ""} {
		if err := extPort.activate(extension); err != nil {
			t.Fatal(err)
		}
		displayPower.refresh()
		if shown, _, _, _, screen := display.state(); shown || screen != "menu_advanced_screen" {
			t.Fatalf("extension %q: shown %v on %s", extension, shown, screen)
		}
	}
}

func TestDisplayPowerItemIsHiddenWithoutAKnownState(t *testing.T) {
	ext := useFakeDCExtension(t, nil)
	display := useDisplayPower(t)
	displayPower.refresh()
	if shown, _, _, _, _ := display.state(); shown {
		t.Fatal("the item is there before the first reading")
	}

	dcOutputReading(t, ext, true)
	displayPower.refresh()
	display.setScreen(displayPowerScreen)

	// The readings stop.
	link := extPort.dcPower()
	link.mu.Lock()
	link.timeouts.silence = time.Millisecond
	link.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	displayPower.refresh()
	if shown, _, _, _, screen := display.state(); shown || screen != "menu_advanced_screen" {
		t.Fatalf("after the silence: shown %v on %s", shown, screen)
	}
}

func TestDisplayPowerLabelFollowsTheState(t *testing.T) {
	ext := useFakeDCExtension(t, nil)
	display := useDisplayPower(t)
	for _, on := range []bool{true, false, true} {
		dcOutputReading(t, ext, on)
		displayPower.refresh()
		want, wantButton := "Power off", "Hold to power off"
		if !on {
			want, wantButton = "Power on", "Hold to power on"
		}
		shown, item, button, _, _ := display.state()
		if !shown || item != want || button != wantButton {
			t.Fatalf("output on %v: shown %v, item %q, button %q", on, shown, item, button)
		}
	}

	// An unchanged state is not sent again; a new native process is told.
	calls := display.calls
	displayPower.refresh()
	if display.calls != calls {
		t.Fatalf("%d calls for an unchanged state", display.calls-calls)
	}
	displayPower.nativeRestarted()
	displayPower.refresh()
	if display.calls == calls {
		t.Fatal("a new native process was not told")
	}
}

func TestDisplayPowerConfirmSendsOneCommandAndLeavesThePage(t *testing.T) {
	for event, tc := range map[string]struct {
		on      bool
		command string
	}{
		"dcPowerOff": {on: false, command: "PWR_OFF"},
		"dcPowerOn":  {on: true, command: "PWR_ON"},
	} {
		t.Run(event, func(t *testing.T) {
			ext := useFakeDCExtension(t, nil)
			display := useDisplayPower(t)
			dcOutputReading(t, ext, !tc.on)
			displayPower.refresh()
			display.setScreen(displayPowerScreen)

			completeHold(t, ext, !tc.on, event)
			// A second hold while the first waits for its answer sends nothing.
			completeHold(t, ext, !tc.on, event)
			eventually(t, "the command", func() bool { return len(powerCommands(ext)) > 0 })
			dcOutputReading(t, ext, tc.on)
			eventually(t, "the menu", func() bool {
				_, _, _, _, screen := display.state()
				return screen == "menu_advanced_screen"
			})
			if got := powerCommands(ext); !slices.Equal(got, []string{tc.command}) {
				t.Fatalf("commands %q, want %s once", got, tc.command)
			}
		})
	}
}

func TestDisplayPowerSaysThatTheExtensionDidNotAnswer(t *testing.T) {
	ext := useFakeDCExtension(t, nil)
	display := useDisplayPower(t)
	dcOutputReading(t, ext, true)
	displayPower.refresh()
	display.setScreen(displayPowerScreen)

	completeHold(t, ext, true, "dcPowerOff")
	// The output stays on.
	eventually(t, "the command", func() bool { return len(powerCommands(ext)) > 0 })
	dcOutputReading(t, ext, true)
	failureShown(t, display, displayPowerSilent)
	if _, _, _, _, screen := display.state(); screen != displayPowerScreen {
		t.Fatalf("the page was left for %s", screen)
	}
	// No hold is good while the page says so.
	displayPowerEvent("dcPowerHold")
	if displayPower.armed != nil {
		t.Fatal("armed while the message is up")
	}
	failureShown(t, display, "")
	if got := powerCommands(ext); len(got) != 1 {
		t.Fatalf("commands %q, want one", got)
	}
}

func TestDisplayPowerIsRefusedWhileTheFirmwareIsInstalled(t *testing.T) {
	gate := make(chan struct{})
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.applyGate = gate })
	probeDCExtension(t, ext)
	display := useDisplayPower(t)
	displayPower.refresh()
	display.setScreen(displayPowerScreen)

	startDCFirmwareUpdate(t, dcFirmwareImage(3000))
	eventually(t, "the install", func() bool { return dcFirmwareState(t).Update.Phase == dcFirmwarePhaseApplying })

	completeHold(t, ext, true, "dcPowerOff")
	failureShown(t, display, "Power off failed")
	if got := powerCommands(ext); len(got) != 0 {
		t.Fatalf("commands %q during the install", got)
	}
	close(gate)
	waitDCFirmwareUpdate(t)
}

func TestDisplayPowerFailsWithoutTheExtension(t *testing.T) {
	ext := useFakeDCExtension(t, nil)
	display := useDisplayPower(t)
	if err := extPort.activate(""); err != nil {
		t.Fatal(err)
	}
	displayPowerEvent("dcPowerHold")
	displayPowerEvent("dcPowerOn")
	failureShown(t, display, "Power on failed")
	if got := powerCommands(ext); len(got) != 0 {
		t.Fatalf("commands %q", got)
	}
}

func TestDisplayPowerSendsOnlyForWhatThePersonSaw(t *testing.T) {
	for name, tc := range map[string]struct {
		// during happens between the start of the hold and its end.
		during func(t *testing.T, ext *fakeDCExtension)
	}{
		"the last reading expired": {func(t *testing.T, ext *fakeDCExtension) {
			dcOutputReading(t, ext, true)
			link := extPort.dcPower()
			link.mu.Lock()
			link.timeouts.silence = time.Millisecond
			link.mu.Unlock()
			time.Sleep(5 * time.Millisecond)
		}},
		"no reading during the hold": {func(*testing.T, *fakeDCExtension) {}},
		"the output changed": {func(t *testing.T, ext *fakeDCExtension) {
			dcOutputReading(t, ext, false)
		}},
		"the display dimmed and was lit again": {func(t *testing.T, ext *fakeDCExtension) {
			displayPower.backlight(false)
			displayPower.backlight(true)
			dcOutputReading(t, ext, true)
		}},
		"the native process restarted": {func(t *testing.T, ext *fakeDCExtension) {
			displayPower.nativeRestarted()
			dcOutputReading(t, ext, true)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ext := useFakeDCExtension(t, nil)
			display := useDisplayPower(t)
			dcOutputReading(t, ext, true)
			displayPower.refresh()

			displayPowerEvent("dcPowerHold")
			tc.during(t, ext)
			displayPowerEvent("dcPowerOff")

			failureShown(t, display, "Power off failed")
			if got := powerCommands(ext); len(got) != 0 {
				t.Fatalf("commands %q, want none", got)
			}
		})
	}
}

func TestDisplayPowerSendsNothingToAReplacementLink(t *testing.T) {
	// Replaced before and after the page was brought up to the new link.
	for name, refreshed := range map[string]bool{"before the refresh": false, "after the refresh": true} {
		t.Run(name, func(t *testing.T) {
			ext := useFakeDCExtension(t, nil)
			display := useDisplayPower(t)
			dcOutputReading(t, ext, true)
			displayPower.refresh()
			displayPowerEvent("dcPowerHold")

			port, other := replaceDCLink(t)
			if refreshed {
				port.rx <- []byte("1;19420;500;9710;1\n")
				awaitReading(t, extPort.dcPower(), true, time.Time{})
				displayPower.refresh()
			}
			displayPowerEvent("dcPowerOff")

			failureShown(t, display, "Power off failed")
			if got := append(powerCommands(ext), powerCommands(other)...); len(got) != 0 {
				t.Fatalf("commands %q, want none", got)
			}
		})
	}
}

func TestDisplayPowerTakesNoAnswerFromAReplacementLink(t *testing.T) {
	ext := useFakeDCExtension(t, nil)
	display := useDisplayPower(t)
	dcOutputReading(t, ext, true)
	displayPower.refresh()
	display.setScreen(displayPowerScreen)
	completeHold(t, ext, true, "dcPowerOff")
	eventually(t, "the command", func() bool { return len(powerCommands(ext)) > 0 })

	port, other := replaceDCLink(t)
	port.rx <- []byte("0;19420;0;0;1\n")
	failureShown(t, display, displayPowerSilent)
	if _, _, _, _, screen := display.state(); screen != displayPowerScreen {
		t.Fatalf("the page was left for %s, as if the command had worked", screen)
	}
	if got := powerCommands(other); len(got) != 0 {
		t.Fatalf("the replacement was sent %q", got)
	}
}

func TestDisplayPowerTellsThePageOfADimDisplay(t *testing.T) {
	useFakeDCExtension(t, nil)
	display := useDisplayPower(t)
	for _, lit := range []bool{false, true, false} {
		displayPower.backlight(lit)
		if display.dim == lit {
			t.Fatalf("lit %v: the page has dim %v", lit, display.dim)
		}
	}
	// A new native process is told again.
	display.dim = false
	displayPower.nativeRestarted()
	displayPower.refresh()
	if !display.dim {
		t.Fatal("a new native process was not told")
	}
}

func TestDisplayPowerMessageEndsWithItsLinkAndItsState(t *testing.T) {
	for name, end := range map[string]func(t *testing.T){
		"another link": func(t *testing.T) {
			replaceDCLink(t)
			displayPower.refresh()
		},
		"a new native process": func(*testing.T) { displayPower.nativeRestarted() },
		"the end of the state": func(*testing.T) { displayPower.close() },
	} {
		t.Run(name, func(t *testing.T) {
			ext := useFakeDCExtension(t, nil)
			display := useDisplayPower(t)
			displayPowerMessageTime = time.Hour
			dcOutputReading(t, ext, true)
			displayPower.refresh()
			displayPowerEvent("dcPowerOff")
			failureShown(t, display, "Power off failed")
			// The same link keeps it.
			displayPower.refresh()
			failureShown(t, display, "Power off failed")

			timer := displayPower.messageTimer
			end(t)
			displayPower.mu.Lock()
			defer displayPower.mu.Unlock()
			if displayPower.message || displayPower.messageTimer != nil || timer.Stop() {
				t.Fatalf("message %v, its timer is left", displayPower.message)
			}
		})
	}
}
