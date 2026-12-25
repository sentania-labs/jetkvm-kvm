package kvm

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/native"
)

// powerNative is the display as the power item sees it.
type powerNative struct {
	native.EmptyNativeInterface
	mu     sync.Mutex
	screen string
	labels map[string]string
	shown  bool
	calls  int
}

func (n *powerNative) UIObjShow(name string) (bool, error) { return n.visible(name, true) }
func (n *powerNative) UIObjHide(name string) (bool, error) { return n.visible(name, false) }

func (n *powerNative) visible(name string, shown bool) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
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

func (n *powerNative) state() (shown bool, item, button, hint, screen string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.shown, n.labels["menu_btn_advanced_power_label"], n.labels["power_button_label"], n.labels["power_label"], n.screen
}

func useDisplayPower(t *testing.T) *powerNative {
	t.Helper()
	display := &powerNative{labels: map[string]string{}, screen: "menu_advanced_screen"}
	originalNative, originalPower := nativeInstance, displayPower
	originalAnswer, originalMessage := displayPowerAnswerTimeout, displayPowerMessageTime
	nativeInstance, displayPower = display, &displayPowerState{}
	displayPowerAnswerTimeout, displayPowerMessageTime = 300*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() {
		eventually(t, "the end of the command", func() bool {
			displayPower.mu.Lock()
			defer displayPower.mu.Unlock()
			return !displayPower.busy && !displayPower.message
		})
		nativeInstance, displayPower = originalNative, originalPower
		displayPowerAnswerTimeout, displayPowerMessageTime = originalAnswer, originalMessage
	})
	return display
}

func dcOutputReading(t *testing.T, ext *fakeDCExtension, on bool) {
	t.Helper()
	line := "0;19420;0;0;1"
	if on {
		line = "1;19420;500;9710;1"
	}
	ext.reading(line)
	eventually(t, "the reading", func() bool {
		got, _, known := dcOutput()
		return known && got == on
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

			// A second hold while the first waits for its answer sends nothing.
			if !displayPowerEvent(event) || !displayPowerEvent(event) {
				t.Fatal("the event was not taken")
			}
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

	displayPowerEvent("dcPowerOff")
	// The output stays on.
	eventually(t, "the command", func() bool { return len(powerCommands(ext)) > 0 })
	dcOutputReading(t, ext, true)
	eventually(t, "the failure text", func() bool {
		_, _, _, hint, _ := display.state()
		return hint == displayPowerSilent
	})
	if _, _, _, _, screen := display.state(); screen != displayPowerScreen {
		t.Fatalf("the page was left for %s", screen)
	}
	eventually(t, "the hint", func() bool {
		_, _, _, hint, _ := display.state()
		return hint == displayPowerHint
	})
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

	displayPowerEvent("dcPowerOff")
	eventually(t, "the failure text", func() bool {
		_, _, _, hint, _ := display.state()
		return hint == "Power off failed"
	})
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
	displayPowerEvent("dcPowerOn")
	eventually(t, "the failure text", func() bool {
		_, _, _, hint, _ := display.state()
		return hint == "Power on failed"
	})
	if got := powerCommands(ext); len(got) != 0 {
		t.Fatalf("commands %q", got)
	}
}
