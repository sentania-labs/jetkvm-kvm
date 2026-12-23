package usbgadget

import (
	"errors"
	"io/fs"
	"os"
	"sync"
	"time"
)

// USB state strings as reported by the kernel via sysfs.
const (
	USBStateNotAttached = "not attached"
	USBStateUnknown     = "unknown"
	USBStateDefault     = "default"
)

// USBStuckThreshold is how long a host may leave the gadget in a state before
// "configured" until the poller reconnects it. A normal boot of the host
// passes through these states well within it.
const USBStuckThreshold = 60 * time.Second

// usbStuckRetryGaps is the wait after each attempt. The last one ends in
// giving up instead of a fourth attempt.
var usbStuckRetryGaps = [...]time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute}

// USBStuckAttempts is the number of reconnects for one stuck enumeration.
const USBStuckAttempts = len(usbStuckRetryGaps)

type StuckRecoveryAction int

const (
	StuckRecoveryNone StuckRecoveryAction = iota
	StuckRecoverySoftReconnect
	StuckRecoveryRebind
	// StuckRecoveryGiveUp is returned once, when the last attempt has failed.
	StuckRecoveryGiveUp
)

// USBStuckRearmAfter is how long a session must last, or the host's power
// must stay away, before the attempts are available again. One observation of
// either proves nothing: a port that flaps passes through both.
const USBStuckRearmAfter = 60 * time.Second

// StuckRecovery reconnects a gadget that a host has left between "attached"
// and "configured": a soft reconnect first, then controller rebinds. It acts
// only for a host that is known to be there; without an answer from the host
// detection the gadget may be on a charger. Transient states during an
// attempt do not rearm it.
type StuckRecovery struct {
	since           time.Time // start of the unbroken stuck period
	configuredSince time.Time
	hostGoneSince   time.Time
	last            time.Time
	attempts        int
	gaveUp          bool
}

// IsUSBStateStuck reports a state that a host passes through on its way to
// "configured" and should not stay in.
func IsUSBStateStuck(state string) bool {
	switch state {
	case USBStateDefault, "powered", "attached", "addressed":
		return true
	}
	return false
}

// keepSince tracks the start of an unbroken period.
func keepSince(since time.Time, holds bool, now time.Time) time.Time {
	if !holds {
		return time.Time{}
	}
	if since.IsZero() {
		return now
	}
	return since
}

// Observe records one poll of the USB state. The rule needs every poll: a
// missed one can hide the break in a session or in a stuck period.
func (r *StuckRecovery) Observe(state string, desired, hostPresent, hostKnown bool, now time.Time) {
	r.configuredSince = keepSince(r.configuredSince, state == USBStateConfigured, now)
	r.hostGoneSince = keepSince(r.hostGoneSince, hostKnown && !hostPresent, now)
	for _, since := range []time.Time{r.configuredSince, r.hostGoneSince} {
		if !since.IsZero() && now.Sub(since) >= USBStuckRearmAfter {
			r.attempts = 0
			r.gaveUp = false
		}
	}
	r.since = keepSince(r.since, IsUSBStateStuck(state) && desired && hostKnown && hostPresent, now)
}

// Next reports what the observations so far call for. lastDisturbance is the
// last time something else took the gadget off the bus. Next does not count
// the action: the caller reports an attempt that acted with Attempted, so a
// step that was refused at the last moment costs nothing.
func (r *StuckRecovery) Next(lastDisturbance, now time.Time) StuckRecoveryAction {
	if r.since.IsZero() || r.gaveUp || now.Sub(r.since) < USBStuckThreshold ||
		(!lastDisturbance.IsZero() && now.Sub(lastDisturbance) < USBStuckThreshold) {
		return StuckRecoveryNone
	}
	if r.attempts > 0 && now.Sub(r.last) < usbStuckRetryGaps[r.attempts-1] {
		return StuckRecoveryNone
	}
	if r.attempts >= USBStuckAttempts {
		r.gaveUp = true
		return StuckRecoveryGiveUp
	}
	if r.attempts == 0 {
		return StuckRecoverySoftReconnect
	}
	return StuckRecoveryRebind
}

// Attempted counts a reconnect that acted on the gadget.
func (r *StuckRecovery) Attempted(now time.Time) {
	if r.attempts < USBStuckAttempts {
		r.attempts++
	}
	r.last = now
}

// Attempts is the number of reconnects made since the last rearm.
func (r *StuckRecovery) Attempts() int {
	return r.attempts
}

// USBRecoveryRetryInterval is the minimum interval between USB recovery attempts.
const USBRecoveryRetryInterval = 5 * time.Second

func IsUSBStateAttached(state string) bool {
	return state != USBStateNotAttached && state != USBStateUnknown
}

// ShouldAttemptUSBRecovery returns true if a USB gadget recovery should be attempted,
// based on the current USB state, whether emulation is desired, and rate limiting.
func ShouldAttemptUSBRecovery(state string, desired bool, lastAttempt time.Time, now time.Time) bool {
	if state != USBStateNotAttached || !desired {
		return false
	}

	return lastAttempt.IsZero() || now.Sub(lastAttempt) >= USBRecoveryRetryInterval
}

const USBStateConfigured = "configured"

const HidWriteTimeoutEscalationThreshold = 3

const HidWriteRecoveryRetryInterval = 30 * time.Second

func ShouldEscalateHidWriteRecovery(state string, desired bool, consecutiveTimeouts int, lastAttempt time.Time, now time.Time) bool {
	if state != USBStateConfigured || !desired {
		return false
	}

	if consecutiveTimeouts < HidWriteTimeoutEscalationThreshold {
		return false
	}

	return lastAttempt.IsZero() || now.Sub(lastAttempt) >= HidWriteRecoveryRetryInterval
}

var (
	ErrHidWriteRecoveryTried    = errors.New("keyboard reconnect already tried for this stall; keeping USB connected")
	ErrHostReadsNoHIDWithMedium = errors.New("host reads no HID report and a virtual medium is mounted; keeping USB connected")
)

func (u *UsbGadget) TakeHidWriteRecoveryAttempt() error {
	u.hidWriteStreakLock.Lock()
	attempted := u.hidWriteRecoveryAttempted
	u.hidWriteStreakLock.Unlock()
	if attempted {
		return ErrHidWriteRecoveryTried
	}
	if u.virtualMediumMounted() && u.mouseReportsTimeOut() {
		return ErrHostReadsNoHIDWithMedium
	}

	u.hidWriteStreakLock.Lock()
	defer u.hidWriteStreakLock.Unlock()
	u.hidWriteRecoveryAttempted = true
	return nil
}

func (u *UsbGadget) virtualMediumMounted() bool {
	return mediumMounted(u.GetMassStorageImage())
}

// mediumMounted treats an image that cannot be read as mounted: a reconnect
// takes the drive away from a host that may be using it. Without the LUN
// there is nothing to take away.
func mediumMounted(image string, err error) bool {
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	return image != ""
}

// Recovery may rebind the controller USBRebindBudget times per
// USBRebindBudgetWindow. Each rebind leaks kernel memory until the device
// restarts, so the bound holds for every recovery path together.
const (
	USBRebindBudget       = 6
	USBRebindBudgetWindow = time.Hour
)

// RebindBudget counts the controller rebinds of the last USBRebindBudgetWindow.
type RebindBudget struct {
	mu    sync.Mutex
	times []time.Time
}

// Allow reports whether one more rebind fits.
func (b *RebindBudget) Allow(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expire(now)
	return len(b.times) < USBRebindBudget
}

// Record counts rebinds that happened, however many one call made.
func (b *RebindBudget) Record(now time.Time, rebinds int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.expire(now)
	for range rebinds {
		b.times = append(b.times, now)
	}
}

func (b *RebindBudget) expire(now time.Time) {
	kept := b.times[:0]
	for _, t := range b.times {
		if now.Sub(t) < USBRebindBudgetWindow {
			kept = append(kept, t)
		}
	}
	b.times = kept
}

func (u *UsbGadget) mouseReportsTimeOut() bool {
	u.hidLifecycle.RLock()
	defer u.hidLifecycle.RUnlock()

	probed := false
	if u.enabledDevices.RelativeMouse {
		u.relMouseLock.Lock()
		timedOut := u.twoReportsTimeOut(&u.relMouseHidFile, "relative_mouse", []byte{u.relMouseButtons, 0, 0, 0, 0})
		u.relMouseLock.Unlock()
		if !timedOut {
			return false
		}
		probed = true
	}
	if u.enabledDevices.AbsoluteMouse {
		u.absMouseLock.Lock()
		report := []byte{2, 0, 0}
		if !u.hasAbsoluteWheel() {
			report, _ = encodePointer(u.pointerType, u.absMouseX, u.absMouseY, u.absMouseButtons, u.absMousePressed)
		}
		timedOut := u.twoReportsTimeOut(&u.absMouseHidFile, "absolute_mouse", report)
		u.absMouseLock.Unlock()
		if !timedOut {
			return false
		}
		probed = true
	}
	return probed
}

func (u *UsbGadget) twoReportsTimeOut(file **os.File, itemKey string, report []byte) bool {
	if *file == nil {
		path, err := u.hidDevicePath(itemKey)
		if err != nil {
			return false
		}
		if *file, err = u.openWithTimeout(path, os.O_RDWR, 0666, 3*time.Second); err != nil {
			*file = nil
			return false
		}
	}

	for range 2 {
		n, err := u.writeWithTimeout(*file, report)
		if err != nil {
			(*file).Close()
			*file = nil
			return false
		}
		if n != len(report) {
			return true
		}
	}
	return false
}

func (u *UsbGadget) keyboardReportWritten() {
	u.hidWriteStreakLock.Lock()
	defer u.hidWriteStreakLock.Unlock()

	if u.keyboardReportQueued {
		u.hidWriteRecoveryAttempted = false
	}
	u.keyboardReportQueued = true
}
