package kvm

import (
	"errors"
	"time"

	"github.com/jetkvm/kvm/internal/usbgadget"
)

// A computer that has blanked its screen sends a black picture or none, and
// a still of that says nothing. When a person opens the console page, or
// touches it, the page does one small thing to wake the screen and takes
// its stills after that. The rotation never does.

// consoleWakeAction is what the page does to wake the screen.
type consoleWakeAction int

const (
	consoleWakeNone consoleWakeAction = iota
	// consoleWakeMouse moves the pointer a little and back.
	consoleWakeMouse
	// consoleWakeKey presses and releases the Escape key.
	consoleWakeKey
)

// consoleWakeDefault is the action in use. There is no setting for it.
const consoleWakeDefault = consoleWakeKey

const (
	// consoleWakeKeyCode is the Escape key in the USB HID keyboard page.
	consoleWakeKeyCode byte = 0x29
	// consoleWakeKeyHold is the time between the press and the release.
	consoleWakeKeyHold = 50 * time.Millisecond
	// consoleWakeReleaseTries: a release that failed is sent again.
	consoleWakeReleaseTries = 3
	// consoleWakeMouseStep is how far the pointer moves, and moves back.
	consoleWakeMouseStep int8 = 2

	// consoleWakeSettle is the time from the wake action to the first
	// still: a monitor that wakes needs a moment to have a picture.
	consoleWakeSettle = 1500 * time.Millisecond
	// consoleWakeRefresh is the time from the first still to the second,
	// for a screen that was not ready at the first.
	consoleWakeRefresh = 2 * time.Second
	// consoleWakeActionInterval: at most one wake action in this time, so
	// touches do not fill the computer with input, and at most two video
	// starts in this time come from it.
	consoleWakeActionInterval = 10 * time.Second
	// consoleTouchSettle is the time from a touch on the page to its wake
	// action. A swipe that leaves the page is a touch on it too, and by
	// then the page is gone.
	consoleTouchSettle = 500 * time.Millisecond
)

// Tests replace these.
var (
	// consoleWakeKeypress is the path of a key press of a web session.
	consoleWakeKeypress  = rpcKeypressReport
	consoleWakeMoveMouse = moveMouse
	consoleWakeSleep     = time.Sleep
	consoleVNCViewers    = vncViewers
)

// performConsoleWake is the one place that does the wake action.
func performConsoleWake(action consoleWakeAction) error {
	switch action {
	case consoleWakeMouse:
		// The way back is made also when the way out failed.
		out := consoleWakeMoveMouse(consoleWakeMouseStep, consoleWakeMouseStep)
		back := consoleWakeMoveMouse(-consoleWakeMouseStep, -consoleWakeMouseStep)
		return errors.Join(out, back)
	case consoleWakeKey:
		return consoleWakeTapKey(consoleWakeKeyCode)
	}
	return nil
}

// consoleWakeTapKey presses the key and releases it. The release is sent
// whatever happened to the press, and again when it failed, so the key is
// not left down. The USB gadget releases a key by itself as well when no
// report for it follows in 100 ms.
func consoleWakeTapKey(key byte) (err error) {
	defer func() {
		var released error
		for range consoleWakeReleaseTries {
			if released = consoleWakeKeypress(key, false); released == nil {
				break
			}
		}
		err = errors.Join(err, released)
	}()
	if err := consoleWakeKeypress(key, true); err != nil {
		return err
	}
	consoleWakeSleep(consoleWakeKeyHold)
	return nil
}

// consoleWakeBusy says why the computer must be left alone: someone works
// on it through this device, and input under their hands is not wanted.
// Empty means nobody does.
func consoleWakeBusy() string {
	switch {
	case getActiveSessions() > 0 || currentSession != nil:
		return "a session is connected"
	case consoleVNCViewers() > 0:
		return "a VNC viewer is connected"
	case osServicesOwnsVideo():
		return "OS Services has the video"
	}
	return ""
}

// consoleWakeUSB is the USB side of the wake action.
type consoleWakeUSB interface {
	GetUsbState() string
	IsBusSuspended() bool
	HasKeyboard() bool
}

// consoleWakeUnready says why the action cannot reach the computer. Empty
// means it can.
func consoleWakeUnready(action consoleWakeAction) string {
	if gadget == nil {
		return "no USB gadget"
	}
	mouse := config != nil && config.UsbDevices != nil && (config.UsbDevices.RelativeMouse || config.UsbDevices.AbsoluteMouse)
	return consoleWakeUnreadyOn(gadget, action, mouse)
}

func consoleWakeUnreadyOn(usb consoleWakeUSB, action consoleWakeAction, mouse bool) string {
	switch {
	case usb.GetUsbState() != usbgadget.USBStateConfigured:
		// Not attached, or the computer has not set the device up yet.
		return "USB is not configured by the computer"
	case usb.IsBusSuspended():
		// A report would time out, or wake a computer that sleeps. The
		// page wakes a screen, not a computer.
		return "the computer has suspended the USB bus"
	case action == consoleWakeKey && !usb.HasKeyboard():
		return "the USB keyboard is turned off"
	case action == consoleWakeMouse && !mouse:
		return "the USB mouse is turned off"
	}
	return ""
}
