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
