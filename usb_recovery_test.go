package kvm

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/usbgadget"
)

// fakeRecoveryTarget is a gadget that stays "not attached" behind a bound
// controller.
type fakeRecoveryTarget struct {
	state       string
	cable       usbgadget.USBCableReading
	softErr     error
	onSoft      func()
	medium      bool
	keyboard    bool
	bindsPerTry int
	rebindErr   error
	onRebind    func()

	maxBinds []int // of each RebindUsbIfIdle call
	binds    int
	calls    []string
}

func (f *fakeRecoveryTarget) HasFunction() bool                   { return true }
func (f *fakeRecoveryTarget) HasKeyboard() bool                   { return f.keyboard }
func (f *fakeRecoveryTarget) UsbCable() usbgadget.USBCableReading { return f.cable }
func (f *fakeRecoveryTarget) IsUDCBound() (bool, error)           { return true, nil }
func (f *fakeRecoveryTarget) IsGadgetAttachedToUDC() bool         { return true }
func (f *fakeRecoveryTarget) GetUsbState() string                 { return f.state }
func (f *fakeRecoveryTarget) MassStorageInUse() bool              { return f.medium }
func (f *fakeRecoveryTarget) VerifyKeyboardWritable() error       { return nil }

func (f *fakeRecoveryTarget) SoftReconnect() error {
	f.calls = append(f.calls, "soft reconnect")
	if f.onSoft != nil {
		f.onSoft()
	}
	return f.softErr
}

func (f *fakeRecoveryTarget) RebindUsbIfIdle(maxBinds int) (int, error) {
	f.calls = append(f.calls, "rebind if idle")
	f.maxBinds = append(f.maxBinds, maxBinds)
	if f.onRebind != nil {
		f.onRebind()
	}
	if errors.Is(f.rebindErr, usbgadget.ErrUSBInUse) {
		return 0, f.rebindErr
	}
	binds := min(max(f.bindsPerTry, 1), maxBinds)
	f.binds += binds
	return binds, f.rebindErr
}

func (f *fakeRecoveryTarget) RebindUsb(bool) error {
	f.calls = append(f.calls, "rebind")
	return nil
}

func (f *fakeRecoveryTarget) UpdateGadgetConfig() error {
	f.calls = append(f.calls, "reconfigure")
	return nil
}

func (f *fakeRecoveryTarget) ResetHIDFiles() { f.calls = append(f.calls, "reset HID files") }

func (f *fakeRecoveryTarget) ReopenKeyboardHidFile() error {
	f.calls = append(f.calls, "reopen keyboard")
	return nil
}

var (
	usbCableNone    = usbgadget.USBCableReading{Known: true}
	usbCableCharger = usbgadget.USBCableReading{Known: true, Charger: true}
)

// newUSBRecoveryTest resets the poller state and returns a target and the
// time of the first poll. The clock is the time passed to each poll.
func newUSBRecoveryTest(t *testing.T) (*fakeRecoveryTarget, time.Time) {
	t.Helper()
	origDelays := usbRecoveryReopenDelays
	reset := func() {
		usbStateLock.Lock()
		usbEmulationDesired = true
		lastUSBRecoveryTry = time.Time{}
		lastHostOK = false
		sessionlessSoftCycles = 0
		usbStateLock.Unlock()
		unverifiedHostRecovery = usbgadget.UnverifiedHostRecovery{}
		usbRecoveryReopenDelays = origDelays
	}
	reset()
	t.Cleanup(reset)
	usbRecoveryReopenDelays = []time.Duration{0}
	return &fakeRecoveryTarget{state: usbgadget.USBStateNotAttached, cable: usbCableNone}, time.Unix(1000, 0)
}

// pollUSBRecovery polls twice a second, as the poller does, from one second
// to another. It returns the seconds at which the controller was rebound.
func pollUSBRecovery(f *fakeRecoveryTarget, start time.Time, from, to float64, before func(second float64)) []float64 {
	var rebinds []float64
	for second := from; second <= to; second += 0.5 {
		if before != nil {
			before(second)
		}
		calls := len(f.maxBinds)
		attemptUSBRecovery(f, f.state, start.Add(time.Duration(second*float64(time.Second))))
		if len(f.maxBinds) > calls {
			rebinds = append(rebinds, second)
		}
	}
	return rebinds
}

func TestUSBRecoveryRebindsWhenPullupStaysDown(t *testing.T) {
	f, start := newUSBRecoveryTest(t)
	f.softErr = usbgadget.ErrPullupDown
	f.keyboard = true

	attemptUSBRecovery(f, f.state, start)

	want := []string{"soft reconnect", "rebind if idle", "reset HID files", "reopen keyboard"}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
	if !reflect.DeepEqual(f.maxBinds, []int{usbgadget.USBUnverifiedHostRebindLimit}) {
		t.Fatalf("permitted binds = %v, want the whole limit", f.maxBinds)
	}
}

func TestUSBRecoveryLeavesAWorkingPullupAlone(t *testing.T) {
	f, start := newUSBRecoveryTest(t)

	if rebinds := pollUSBRecovery(f, start, 0, 3600, nil); len(rebinds) != 0 {
		t.Fatalf("rebinds at %v, want none", rebinds)
	}
	if soft := len(f.calls); soft != 721 {
		t.Fatalf("%d calls, want one soft reconnect every 5 s and nothing else: %v", soft, f.calls[:min(soft, 10)])
	}
}

// The charger reading must hold on every poll, not only on the polls that
// make a soft reconnect every 5 s.
func TestUSBRecoveryTracksTheChargerOnEveryPoll(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before func(f *fakeRecoveryTarget, second float64)
		want   []float64
	}{
		{"steady charger", func(*fakeRecoveryTarget, float64) {}, []float64{60}},
		{"one poll without the charger reading", func(f *fakeRecoveryTarget, second float64) {
			f.cable = usbCableCharger
			if second == 31.5 {
				f.cable = usbCableNone
			}
		}, []float64{95}},
		{"one poll with a failed cable read", func(f *fakeRecoveryTarget, second float64) {
			f.cable = usbCableCharger
			if second == 31.5 {
				f.cable = usbgadget.USBCableReading{}
			}
		}, []float64{95}},
		{"one poll in another state", func(f *fakeRecoveryTarget, second float64) {
			f.state = usbgadget.USBStateNotAttached
			if second == 31.5 {
				f.state = usbgadget.USBStateDefault
			}
		}, []float64{95}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, start := newUSBRecoveryTest(t)
			f.cable = usbCableCharger

			rebinds := pollUSBRecovery(f, start, 0, 120, func(second float64) { tc.before(f, second) })
			if !reflect.DeepEqual(rebinds, tc.want) {
				t.Fatalf("rebinds at %v s, want %v", rebinds, tc.want)
			}
		})
	}
}

// Everything that forbids a rebind is read again after the soft reconnect,
// which takes long enough for a host to enumerate or a user to act.
func TestUSBRecoveryChecksAgainAfterTheSoftReconnect(t *testing.T) {
	for _, tc := range []struct {
		name   string
		onSoft func(f *fakeRecoveryTarget, now time.Time)
	}{
		{"host configured the gadget", func(f *fakeRecoveryTarget, _ time.Time) { f.state = usbgadget.USBStateConfigured }},
		{"host is enumerating", func(f *fakeRecoveryTarget, _ time.Time) { f.state = usbgadget.USBStateDefault }},
		{"USB emulation turned off", func(*fakeRecoveryTarget, time.Time) { setUSBEmulationDesired(false) }},
		{"deliberate reconfiguration started", func(_ *fakeRecoveryTarget, now time.Time) {
			setUSBRecoveryTimer(now.Add(50 * time.Millisecond))
		}},
		{"medium mounted", func(f *fakeRecoveryTarget, _ time.Time) { f.medium = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, start := newUSBRecoveryTest(t)
			f.softErr = usbgadget.ErrPullupDown
			f.onSoft = func() { tc.onSoft(f, start) }

			attemptUSBRecovery(f, f.state, start)

			if want := []string{"soft reconnect"}; !reflect.DeepEqual(f.calls, want) {
				t.Fatalf("calls = %v, want %v", f.calls, want)
			}
		})
	}
}

// A disable request or a reconfiguration must not slip in between the last
// checks and the rebind.
func TestUSBRecoveryHoldsTheStateLockAcrossTheRebind(t *testing.T) {
	f, start := newUSBRecoveryTest(t)
	f.softErr = usbgadget.ErrPullupDown
	held := false
	f.onRebind = func() {
		held = !usbStateLock.TryLock()
		if !held {
			usbStateLock.Unlock()
		}
	}

	attemptUSBRecovery(f, f.state, start)

	if len(f.maxBinds) != 1 || !held {
		t.Fatalf("rebinds = %d, state lock held = %v; want one rebind under the lock", len(f.maxBinds), held)
	}
}

func TestUSBRecoveryCountsControllerBinds(t *testing.T) {
	inUse := fmt.Errorf("%w: test", usbgadget.ErrUSBInUse)
	for _, tc := range []struct {
		name         string
		bindsPerTry  int
		rebindErr    error
		wantMaxBinds []int
		wantBinds    int
	}{
		{"one bind per rebind", 1, nil, []int{3, 2, 1}, 3},
		{"a rebind that binds twice", 2, nil, []int{3, 1}, 3},
		{"a rebind that fails", 1, errors.New("bind failed"), []int{3, 2, 1}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, start := newUSBRecoveryTest(t)
			f.softErr = usbgadget.ErrPullupDown
			f.bindsPerTry = tc.bindsPerTry
			f.rebindErr = tc.rebindErr

			pollUSBRecovery(f, start, 0, 7200, nil)

			if !reflect.DeepEqual(f.maxBinds, tc.wantMaxBinds) || f.binds != tc.wantBinds {
				t.Fatalf("permitted binds = %v, binds made = %d; want %v and %d", f.maxBinds, f.binds, tc.wantMaxBinds, tc.wantBinds)
			}
			for _, call := range f.calls {
				if call == "rebind" || call == "reconfigure" {
					t.Fatalf("recovery made an uncounted %s", call)
				}
			}
		})
	}

	t.Run("a rebind that the gadget withheld", func(t *testing.T) {
		f, start := newUSBRecoveryTest(t)
		f.softErr = usbgadget.ErrPullupDown
		f.rebindErr = inUse

		rebinds := pollUSBRecovery(f, start, 0, 12, nil)

		if !reflect.DeepEqual(rebinds, []float64{0, 5, 10}) || !reflect.DeepEqual(f.maxBinds, []int{3, 3, 3}) {
			t.Fatalf("asked at %v s with %v binds permitted; want every 5 s with the whole limit", rebinds, f.maxBinds)
		}
	})
}

// The poller reports every state, so that a host session that lasts restores
// the binds and a short one does not.
func TestUSBRecoveryRestoresTheBindsAfterALastingSession(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured float64 // seconds
		want       []float64
	}{
		{"configured for 59 s", 59, nil},
		{"configured for 61 s", 61, []float64{1061.5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, start := newUSBRecoveryTest(t)
			f.softErr = usbgadget.ErrPullupDown
			if rebinds := pollUSBRecovery(f, start, 0, 999.5, nil); len(rebinds) != 3 {
				t.Fatalf("rebinds at %v s, want 3 before the limit", rebinds)
			}

			f.state = usbgadget.USBStateConfigured
			pollUSBRecovery(f, start, 1000, 1000+tc.configured, nil)
			f.state = usbgadget.USBStateNotAttached
			rebinds := pollUSBRecovery(f, start, 1000+tc.configured+0.5, 1100, nil)

			if !reflect.DeepEqual(rebinds, tc.want) {
				t.Fatalf("rebinds at %v s after the session, want %v", rebinds, tc.want)
			}
		})
	}
}
