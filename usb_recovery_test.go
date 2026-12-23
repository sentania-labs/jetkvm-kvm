package kvm

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/usbgadget"
)

// fakeUSBClock is the clock of the recovery paths in tests. Sleeping moves
// it forward and returns at once.
type fakeUSBClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeUSBClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeUSBClock) Sleep(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fakeUSBStateChange struct {
	after time.Duration
	state string
}

// fakeUSBGadget stands in for the gadget and the host on its bus.
type fakeUSBGadget struct {
	mu    sync.Mutex
	clock *fakeUSBClock

	state   string
	pending []struct {
		at    time.Time
		state string
	}
	// What the host does after a pull-up cycle and after a controller rebind.
	afterSoft   []fakeUSBStateChange
	afterRebind []fakeUSBStateChange

	noFunction    bool
	noKeyboard    bool
	udcUnbound    bool
	hostPresent   bool
	hostUnknown   bool
	mediumMounted bool

	softErr        error
	rebindErr      error
	rebindsPerCall int
	openErr        error
	verifyErr      error
	writeTimeouts  int
	takeErr        error

	// beforeStep runs when a step asks for admission, before the gadget reads
	// what it decides on: the moment something else can still change it.
	beforeStep func(step string)
	// onSoftDone runs once a pull-up cycle has finished.
	onSoftDone func()
	// afterDecision runs when the watchdog looks at the controller, which it
	// does after it decided to act and before its step takes usbStateLock.
	afterDecision func()

	calls []string
}

func (f *fakeUSBGadget) GetUsbState() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.currentState()
}

func (f *fakeUSBGadget) currentState() string {
	now := f.clock.Now()
	for len(f.pending) > 0 && !f.pending[0].at.After(now) {
		f.state = f.pending[0].state
		f.pending = f.pending[1:]
	}
	return f.state
}

func (f *fakeUSBGadget) setState(state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pending = nil
	f.state = state
}

func (f *fakeUSBGadget) mount(mounted bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mediumMounted = mounted
}

func (f *fakeUSBGadget) setHost(present bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hostPresent = present
}

func (f *fakeUSBGadget) schedule(changes []fakeUSBStateChange) {
	now := f.clock.Now()
	f.pending = nil
	for _, change := range changes {
		f.pending = append(f.pending, struct {
			at    time.Time
			state string
		}{now.Add(change.after), change.state})
	}
}

func (f *fakeUSBGadget) step(name string, admit func(usbgadget.RecoveryView) error, err error, then []fakeUSBStateChange) error {
	if f.beforeStep != nil {
		f.beforeStep(name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if refused := admit(usbgadget.RecoveryView{State: f.currentState(), MediumMounted: f.mediumMounted}); refused != nil {
		return refused
	}
	f.calls = append(f.calls, name)
	if err == nil {
		f.schedule(then)
	}
	return err
}

func (f *fakeUSBGadget) SoftReconnectIf(admit func(usbgadget.RecoveryView) error) error {
	before := f.count("soft")
	err := f.step("soft", admit, f.softErr, f.afterSoft)
	if f.onSoftDone != nil && f.count("soft") > before {
		f.onSoftDone()
	}
	return err
}

func (f *fakeUSBGadget) RebindUsbIf(admit func(usbgadget.RecoveryView) error) (int, error) {
	return f.rebind("rebind", admit)
}

func (f *fakeUSBGadget) UpdateGadgetConfigIf(admit func(usbgadget.RecoveryView) error) (int, error) {
	return f.rebind("reconfigure", admit)
}

func (f *fakeUSBGadget) rebind(name string, admit func(usbgadget.RecoveryView) error) (int, error) {
	before := f.count(name)
	err := f.step(name, admit, f.rebindErr, f.afterRebind)
	if f.count(name) == before {
		return 0, err
	}
	f.mu.Lock()
	f.udcUnbound = false
	f.mu.Unlock()
	return max(f.rebindsPerCall, 1), err
}

func (f *fakeUSBGadget) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, call := range f.calls {
		if call == name {
			n++
		}
	}
	return n
}

func (f *fakeUSBGadget) steps() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeUSBGadget) HasFunction() bool { return !f.noFunction }
func (f *fakeUSBGadget) HasKeyboard() bool { return !f.noKeyboard }

func (f *fakeUSBGadget) IsUDCBound() (bool, error) {
	if f.afterDecision != nil {
		f.afterDecision()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.udcUnbound, nil
}

func (f *fakeUSBGadget) IsGadgetAttachedToUDC() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.udcUnbound
}

func (f *fakeUSBGadget) IsUsbHostPresent() (bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hostPresent && !f.hostUnknown, !f.hostUnknown
}

func (f *fakeUSBGadget) ResetHIDFiles()                     {}
func (f *fakeUSBGadget) OpenKeyboardHidFile() error         { return f.openErr }
func (f *fakeUSBGadget) ReopenKeyboardHidFile() error       { return f.openErr }
func (f *fakeUSBGadget) VerifyKeyboardWritable() error      { return f.verifyErr }
func (f *fakeUSBGadget) KeyboardWriteTimeoutStreak() int    { return f.writeTimeouts }
func (f *fakeUSBGadget) ClearHidWriteTimeoutStreaks()       {}
func (f *fakeUSBGadget) TakeHidWriteRecoveryAttempt() error { return f.takeErr }

// useFakeUSB gives the recovery paths a fake gadget and clock, and a clean
// slate of everything they remember.
func useFakeUSB(t *testing.T, state string) (*fakeUSBGadget, *fakeUSBClock) {
	t.Helper()
	clock := &fakeUSBClock{now: time.Unix(1_000_000, 0)}
	fake := &fakeUSBGadget{clock: clock, state: state, hostPresent: true}

	usbRecoveryGate.Lock()
	previousTarget, previousNow, previousSleep, previousGo := usbRecoveryTarget, usbNow, usbSleep, usbGo
	usbRecoveryTarget, usbNow, usbSleep = fake, clock.Now, clock.Sleep
	// The reconnect that the poller starts runs to its end before the poll
	// returns, so a test sees its steps without waiting for a goroutine.
	usbGo = func(run func()) { run() }
	resetUSBRecoveryMemory()
	usbRecoveryGate.Unlock()

	t.Cleanup(func() {
		usbRecoveryGate.Lock()
		defer usbRecoveryGate.Unlock()
		usbRecoveryTarget, usbNow, usbSleep, usbGo = previousTarget, previousNow, previousSleep, previousGo
		resetUSBRecoveryMemory()
	})
	return fake, clock
}

func resetUSBRecoveryMemory() {
	usbStateLock.Lock()
	defer usbStateLock.Unlock()
	usbState = usbgadget.USBStateUnknown
	usbEmulationDesired = true
	lastUSBRecoveryTry = time.Time{}
	lastHidWriteRecoveryTry = time.Time{}
	lastUSBDisturbance = time.Time{}
	lastHostOK = false
	sessionlessSoftCycles = 0
	correctiveRebinds = 0
	usbRebindBudget = usbgadget.RebindBudget{}
	usbRebindBudgetWarned = false
	stuckRecovery = usbgadget.StuckRecovery{}
}

// pollUSB runs the state poller for d, one pass every 500 ms as in the app.
func pollUSB(clock *fakeUSBClock, d time.Duration) {
	for end := clock.Now().Add(d); clock.Now().Before(end); clock.Sleep(500 * time.Millisecond) {
		checkUSBState()
	}
}

func TestRecoveryPathsStayOutWhileAReconnectHoldsTheGate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(fake *fakeUSBGadget)
	}{
		{"the sessionless watchdog", func(fake *fakeUSBGadget) { fake.state = usbgadget.USBStateNotAttached }},
		{"the keyboard write recovery", func(fake *fakeUSBGadget) {
			fake.state = usbgadget.USBStateConfigured
			fake.writeTimeouts = usbgadget.HidWriteTimeoutEscalationThreshold
		}},
		{"the stuck recovery", func(fake *fakeUSBGadget) { fake.state = usbgadget.USBStateDefault }},
		{"the corrective rebind", func(fake *fakeUSBGadget) {
			fake.state = "addressed"
			fake.openErr = errors.New("no such device or address")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, clock := useFakeUSB(t, "")
			tc.setup(fake)

			usbRecoveryGate.Lock()
			pollUSB(clock, 2*time.Minute)
			usbRecoveryGate.Unlock()
			if steps := fake.steps(); len(steps) != 0 {
				t.Fatalf("recovery ran %v while a reconnect held the gate", steps)
			}

			// The same poller acts once the gate is free, so the case above
			// did not pass for another reason.
			pollUSB(clock, 2*time.Minute)
			if len(fake.steps()) == 0 {
				t.Fatal("recovery never ran with the gate free")
			}
		})
	}
}

func TestPollerReportsStateWhileAReconnectHoldsTheGate(t *testing.T) {
	fake, _ := useFakeUSB(t, usbgadget.USBStateConfigured)
	checkUSBState()

	usbRecoveryGate.Lock()
	fake.setState("addressed")
	checkUSBState()
	usbRecoveryGate.Unlock()

	usbStateLock.Lock()
	defer usbStateLock.Unlock()
	if usbState != "addressed" {
		t.Errorf("published state = %q, want addressed", usbState)
	}
}

func TestRecoveryRebindsAreBoundedOverTime(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(fake *fakeUSBGadget)
	}{
		// A host that supplies power and never starts a session: the watchdog
		// asked for a rebind about every 5 minutes without end.
		{"a host that stays not attached", func(fake *fakeUSBGadget) { fake.state = usbgadget.USBStateNotAttached }},
		// An unbound controller that refuses the bind was retried every 5 s,
		// each time with a rebind and a reconfigure.
		{"a controller that stays unbound", func(fake *fakeUSBGadget) {
			fake.state = usbgadget.USBStateNotAttached
			fake.udcUnbound = true
			fake.rebindErr = errors.New("bind refused")
		}},
		{"a keyboard chardev that stays broken", func(fake *fakeUSBGadget) {
			fake.state = "addressed"
			fake.openErr = errors.New("no such device or address")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, clock := useFakeUSB(t, "")
			tc.setup(fake)

			var times []time.Time
			seen := 0
			for end := clock.Now().Add(6 * time.Hour); clock.Now().Before(end); clock.Sleep(500 * time.Millisecond) {
				checkUSBState()
				if n := fake.count("rebind") + fake.count("reconfigure"); n > seen {
					for range n - seen {
						times = append(times, clock.Now())
					}
					seen = n
				}
			}
			if len(times) == 0 {
				t.Fatal("no rebind at all: the case does not exercise the budget")
			}
			for i, at := range times {
				inWindow := 0
				for _, other := range times[i:] {
					if other.Sub(at) < usbgadget.USBRebindBudgetWindow {
						inWindow++
					}
				}
				if inWindow > usbgadget.USBRebindBudget {
					t.Fatalf("%d rebinds within %s of %s, want at most %d",
						inWindow, usbgadget.USBRebindBudgetWindow, at.Sub(times[0]), usbgadget.USBRebindBudget)
				}
			}
		})
	}
}

func TestRebindBudgetCountsRealRebinds(t *testing.T) {
	fake, _ := useFakeUSB(t, usbgadget.USBStateDefault)
	// The controller health retry rebinds twice inside one call.
	fake.rebindsPerCall = 2

	calls := 0
	for {
		err := recoveryRebind(usbStepGuard{})
		if errors.Is(err, errUSBRebindBudget) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		calls++
		if calls > usbgadget.USBRebindBudget {
			t.Fatalf("%d calls of two rebinds each passed a budget of %d rebinds", calls, usbgadget.USBRebindBudget)
		}
	}
	if want := usbgadget.USBRebindBudget / 2; calls != want {
		t.Errorf("%d calls admitted, want %d", calls, want)
	}
}

func TestWatchdogSoftReconnectsWhenTheRebindBudgetIsUsedUp(t *testing.T) {
	fake, clock := useFakeUSB(t, usbgadget.USBStateNotAttached)
	usbRebindBudget.Record(clock.Now(), usbgadget.USBRebindBudget)

	pollUSB(clock, 10*time.Minute)
	if n := fake.count("rebind") + fake.count("reconfigure"); n != 0 {
		t.Errorf("%d rebinds with the budget used up", n)
	}
	if fake.count("soft") == 0 {
		t.Error("the watchdog stopped soft-reconnecting when the rebind budget ran out")
	}
}

func TestRecoveryStepsCheckAgainUnderTheirLock(t *testing.T) {
	sessionStarts := func(fake *fakeUSBGadget) { fake.setState(usbgadget.USBStateConfigured) }
	for _, tc := range []struct {
		name  string
		setup func(fake *fakeUSBGadget)
		// change happens after the poller decided and before the step runs.
		change func(fake *fakeUSBGadget)
		// early makes the change before the step takes usbStateLock.
		early bool
		// at is the step before which the change happens. Empty is the first.
		at string
	}{
		{
			name:   "a host that starts a session before the watchdog soft-reconnects",
			setup:  func(fake *fakeUSBGadget) { fake.state = usbgadget.USBStateNotAttached },
			change: sessionStarts,
		},
		{
			name: "a host that starts a session before the watchdog rebinds",
			setup: func(fake *fakeUSBGadget) {
				fake.state = usbgadget.USBStateNotAttached
				fake.udcUnbound = true
			},
			change: sessionStarts,
		},
		{
			name:   "USB emulation turned off before the watchdog acts",
			setup:  func(fake *fakeUSBGadget) { fake.state = usbgadget.USBStateNotAttached },
			change: func(*fakeUSBGadget) { setUSBEmulationDesired(false) },
			early:  true,
		},
		{
			name:   "a host that finishes enumerating before the stuck recovery acts",
			setup:  func(fake *fakeUSBGadget) { fake.state = "addressed" },
			change: sessionStarts,
		},
		{
			name: "a host that finishes enumerating before the stuck recovery rebinds",
			setup: func(fake *fakeUSBGadget) {
				fake.state = usbgadget.USBStateDefault
				fake.softErr = errors.New("no soft_connect")
			},
			change: sessionStarts,
			at:     "rebind",
		},
		{
			name:   "a medium mounted before the stuck recovery acts",
			setup:  func(fake *fakeUSBGadget) { fake.state = usbgadget.USBStateDefault },
			change: func(fake *fakeUSBGadget) { fake.mount(true) },
		},
		{
			name: "a host that leaves configured before the keyboard write rebind",
			setup: func(fake *fakeUSBGadget) {
				fake.state = usbgadget.USBStateConfigured
				fake.writeTimeouts = usbgadget.HidWriteTimeoutEscalationThreshold
			},
			change: func(fake *fakeUSBGadget) { fake.setState("suspended") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, clock := useFakeUSB(t, "")
			tc.setup(fake)

			changed := false
			change := func() {
				if !changed {
					changed = true
					tc.change(fake)
				}
			}
			if tc.early {
				fake.afterDecision = change
			} else {
				fake.beforeStep = func(step string) {
					if tc.at == "" || tc.at == step {
						change()
					}
				}
			}

			pollUSB(clock, 90*time.Second)
			if !changed {
				t.Fatal("no step was attempted: the case does not exercise the guard")
			}
			steps := fake.steps()
			if tc.at != "" {
				// The steps before the change were due.
				steps = slices.DeleteFunc(steps, func(step string) bool { return step != tc.at })
			}
			if len(steps) != 0 {
				t.Errorf("steps %v ran although nothing called for them any more", steps)
			}
		})
	}
}
