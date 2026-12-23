package usbgadget

import (
	"errors"
	"os"
	"time"
)

// USB state strings as reported by the kernel via sysfs.
const (
	USBStateNotAttached = "not attached"
	USBStateUnknown     = "unknown"
	USBStateDefault     = "default"
)

const USBEnumerationGracePeriod = 15 * time.Second

// EnumerationRecovery permits one rebind for a stalled enumeration. The poller
// owns it; transient states during that rebind must not rearm the attempt.
type EnumerationRecovery struct {
	since     time.Time
	attempted bool
}

func (r *EnumerationRecovery) ShouldAttempt(state string, desired, hostPresent, hostKnown bool, lastRecovery, now time.Time) bool {
	if state == USBStateConfigured || (hostKnown && !hostPresent) {
		r.attempted = false
	}
	if state != USBStateDefault || !desired || !hostKnown || !hostPresent {
		r.since = time.Time{}
		return false
	}
	if r.since.IsZero() {
		r.since = now
	}
	if r.attempted || now.Sub(r.since) < USBEnumerationGracePeriod ||
		(!lastRecovery.IsZero() && now.Sub(lastRecovery) < USBEnumerationGracePeriod) {
		return false
	}
	r.attempted = true
	return true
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

// Every controller rebind costs kernel memory, so the rebinds that
// UnverifiedHostRecovery permits are few and far apart.
const (
	USBUnverifiedHostRebindInterval = 5 * time.Minute
	USBUnverifiedHostRebindLimit    = 3
	USBChargerHostGracePeriod       = 60 * time.Second
	// USBRebindRestorePeriod is how long the gadget must stay configured, or
	// a new cable reading must hold, before the rebinds are restored.
	USBRebindRestorePeriod = 60 * time.Second
	// usbObservationMaxGap is the longest pause between two polls that still
	// counts as continuous observation.
	usbObservationMaxGap = 5 * time.Second
)

const (
	USBRebindReasonPullupDown = "pull-up is still off after soft reconnect"
	USBRebindReasonCharger    = "no session while the cable reads as a charger"
)

// UnverifiedHostRecovery permits controller rebinds while the gadget is not
// attached and no data host is confirmed: after a soft reconnect that left
// the pull-up off, and after the cable has read as a charger for
// USBChargerHostGracePeriod, because that reading can hide a computer.
//
// It permits one rebind attempt per USBUnverifiedHostRebindInterval and
// USBUnverifiedHostRebindLimit controller binds in total, then gives up. The
// binds are restored when the gadget has been configured for
// USBRebindRestorePeriod, or when a cable reading that differs from the last
// steady one has held for that long. A read that fails or flickers restores
// nothing. The poller owns it.
type UnverifiedHostRecovery struct {
	lastObserved    time.Time
	configuredSince time.Time
	cable           USBCableReading // the last readable one
	cableSince      time.Time
	steadyCable     USBCableReading // the last one that held for USBRebindRestorePeriod
	chargerSince    time.Time
	lastRebind      time.Time
	binds           int
	gaveUp          bool
}

// heldFor starts the timer at now unless it is running, and returns how long
// it has run.
func heldFor(since *time.Time, now time.Time) time.Duration {
	if since.IsZero() {
		*since = now
	}
	return now.Sub(*since)
}

// Observe takes the state and the cable reading of every poll. The charger
// grace period runs only while every poll sees a charger, the "not attached"
// state and USB emulation on.
func (r *UnverifiedHostRecovery) Observe(state string, desired bool, cable USBCableReading, now time.Time) {
	if !r.lastObserved.IsZero() && now.Sub(r.lastObserved) > usbObservationMaxGap {
		// Nothing is known about the time in between.
		r.configuredSince, r.cableSince, r.chargerSince = time.Time{}, time.Time{}, time.Time{}
	}
	r.lastObserved = now

	if state != USBStateConfigured {
		r.configuredSince = time.Time{}
	} else if heldFor(&r.configuredSince, now) >= USBRebindRestorePeriod {
		r.restore()
	}

	if !cable.Known {
		r.cableSince = time.Time{}
	} else {
		if cable != r.cable {
			r.cable = cable
			r.cableSince = time.Time{}
		}
		if heldFor(&r.cableSince, now) >= USBRebindRestorePeriod && cable != r.steadyCable {
			// The first steady reading is not a change.
			if r.steadyCable.Known {
				r.restore()
			}
			r.steadyCable = cable
		}
	}

	if state == USBStateNotAttached && desired && cable.Charger {
		heldFor(&r.chargerSince, now)
	} else {
		r.chargerSince = time.Time{}
	}
}

// restore keeps lastRebind, so that no event can make rebinds more frequent.
func (r *UnverifiedHostRecovery) restore() {
	r.binds = 0
	r.gaveUp = false
}

// ShouldRebind is called after each soft reconnect that left the gadget "not
// attached". binds is how many controller binds the caller may make now, 0
// for none. gaveUp is true once, when the limit first withholds a rebind.
func (r *UnverifiedHostRecovery) ShouldRebind(pullupDown, mediumMounted bool, now time.Time) (reason string, binds int, gaveUp bool) {
	if mediumMounted {
		r.chargerSince = time.Time{}
		return "", 0, false
	}

	switch {
	case pullupDown:
		reason = USBRebindReasonPullupDown
	case !r.chargerSince.IsZero() && now.Sub(r.chargerSince) >= USBChargerHostGracePeriod:
		reason = USBRebindReasonCharger
	default:
		return "", 0, false
	}
	if r.gaveUp || (!r.lastRebind.IsZero() && now.Sub(r.lastRebind) < USBUnverifiedHostRebindInterval) {
		return "", 0, false
	}
	if r.binds >= USBUnverifiedHostRebindLimit {
		r.gaveUp = true
		return reason, 0, true
	}
	return reason, USBUnverifiedHostRebindLimit - r.binds, false
}

// RecordBinds charges the controller binds that a permitted rebind made,
// failed ones included.
func (r *UnverifiedHostRecovery) RecordBinds(binds int, now time.Time) {
	if binds < 1 {
		return
	}
	r.binds += binds
	r.lastRebind = now
	r.chargerSince = time.Time{}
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
	image, err := u.GetMassStorageImage()
	return err == nil && image != ""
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
