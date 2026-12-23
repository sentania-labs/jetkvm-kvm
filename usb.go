package kvm

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jetkvm/kvm/internal/usbgadget"
)

var gadget *usbgadget.UsbGadget

func effectiveUsbDevices() *usbgadget.Devices {
	if config == nil || config.UsbDevices == nil {
		return nil
	}

	devices := *config.UsbDevices
	devices.PointerType = config.UsbPointerType
	if camera.faulted() {
		devices.Camera = false
	}
	return &devices
}

func syncUsbMediaServices() {
	if gadget == nil {
		return
	}
	d := gadget.EffectiveDevices()
	camera.sync(d.Camera)
	microphone.sync(d.Microphone)
}

func updateUsbGadgetOnly() error {
	camera.sync(false)
	setUSBRecoveryTimer(time.Now())
	err := gadget.UpdateGadgetConfig()
	// Reset recovery timer so auto-recovery doesn't interfere during
	// the host's USB re-enumeration window after a deliberate config change.
	setUSBRecoveryTimer(time.Now())
	syncUsbMediaServices()
	return err
}

func serialConsoleEnabled() bool {
	return config != nil && config.UsbDevices != nil && config.UsbDevices.SerialConsole
}

func effectiveAudioEnabled() bool {
	return config != nil &&
		config.UsbDevices != nil &&
		config.AudioEnabled &&
		config.UsbDevices.Audio
}

// initUsbGadget initializes the USB gadget.
// call it only after the config is loaded.
func initUsbGadget() {
	gadget = usbgadget.NewUsbGadget(
		"jetkvm",
		effectiveUsbDevices(),
		config.UsbConfig,
		usbLogger,
	)

	usbRecoveryTarget = gadget
	setUSBRecoveryTimer(time.Now())

	if present, known := gadget.IsUsbHostPresent(); known {
		lastHostOK = present
	}

	go func() {
		for {
			checkUSBState()
			time.Sleep(500 * time.Millisecond)
		}
	}()

	gadget.SetOnKeyboardStateChange(keyboardStateChanged)

	gadget.SetOnKeysDownChange(func(state usbgadget.KeysDownState) {
		if currentSession != nil {
			currentSession.enqueueKeysDownState(state)
			currentSession.resetKeepAliveTime()
		}
	})

	// open the keyboard hid file to listen for keyboard events
	if err := gadget.OpenKeyboardHidFile(); err != nil {
		usbLogger.Error().Err(err).Msg("failed to open keyboard hid file")
	}

	syncUsbMediaServices()
}

// rpcHidReport wraps a HID gadget call with the common guard (skip if USB not
// ready) and error suppression (swallow transient HID errors during rebind).
func rpcHidReport(fn func() error) error {
	if !usbReadyForHidReports() {
		return nil
	}
	if err := fn(); err != nil && !usbgadget.IsHIDTemporarilyUnavailableError(err) {
		return err
	}
	return nil
}

func rpcKeyboardReport(modifier byte, keys []byte) error {
	return rpcHidReport(func() error { return gadget.KeyboardReport(modifier, keys) })
}

func rpcKeypressReport(key byte, press bool) error {
	return rpcHidReport(func() error { return gadget.KeypressReport(key, press) })
}

func rpcAbsMouseReport(x int, y int, buttons uint8) error {
	return rpcHidReport(func() error { return gadget.AbsMouseReport(x, y, buttons) })
}

func rpcRelMouseReport(dx int8, dy int8, buttons uint8) error {
	return rpcHidReport(func() error { return gadget.RelMouseReport(dx, dy, buttons) })
}

func moveMouse(dx int8, dy int8) error {
	return rpcHidReport(func() error { return gadget.MoveMouse(dx, dy) })
}

func rpcWheelReport(wheelY int8, wheelX int8) error {
	return rpcHidReport(func() error {
		if gadget.HasAbsoluteWheel() {
			return gadget.AbsMouseWheelReport(wheelY, wheelX)
		}
		return gadget.RelMouseWheelReport(wheelY, wheelX)
	})
}

// A suspended host takes no HID reports until it resumes the bus. A report
// written before that times out and counts toward HID write recovery.
const wakeResumeTimeout = 2 * time.Second

type wakeTarget interface {
	GetUsbState() string
	IsBusSuspended() bool
	WakeHost() error
	TapShift() error
}

func rpcWakeHost(_ *Session, token *APIToken) error {
	if gadget == nil {
		return fmt.Errorf("USB gadget is not initialized")
	}
	admit := func() error { return nil }
	if token != nil {
		admit = func() error {
			if apiErr := apiInputError(token); apiErr != nil {
				return apiErr
			}
			return nil
		}
	}
	return wakeHost(gadget, wakeResumeTimeout, admit)
}

func wakeHost(target wakeTarget, resumeTimeout time.Duration, admit func() error) error {
	state := target.GetUsbState()
	if !usbgadget.IsUSBStateAttached(state) {
		return nil
	}

	if state != usbgadget.USBStateConfigured || target.IsBusSuspended() {
		if err := target.WakeHost(); err != nil {
			return err
		}
		if !waitForActiveBus(target, resumeTimeout) {
			return nil
		}
		if err := admit(); err != nil {
			return err
		}
		_ = target.TapShift()
		return nil
	}

	if err := target.TapShift(); err != nil && !usbgadget.IsHIDTemporarilyUnavailableError(err) {
		return err
	}
	return nil
}

func waitForActiveBus(target wakeTarget, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if target.GetUsbState() == usbgadget.USBStateConfigured && !target.IsBusSuspended() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func rpcGetKeyboardLedState() (state usbgadget.KeyboardState) {
	return gadget.GetKeyboardState()
}

func rpcGetKeysDownState() (state usbgadget.KeysDownState) {
	return gadget.GetKeysDownState()
}

var (
	usbState     = usbgadget.USBStateUnknown
	usbStateLock sync.Mutex

	usbEmulationDesired = true
	lastUSBRecoveryTry  time.Time
	// lastUSBDisturbance is the last time a deliberate change or a recovery
	// took the gadget off the bus. Unlike lastUSBRecoveryTry it is never
	// cleared, so the host always gets the full grace period after it.
	lastUSBDisturbance      time.Time
	lastHidWriteRecoveryTry time.Time
	lastHostOK              bool
	sessionlessSoftCycles   int
	correctiveRebinds       int
)

// usbRecoveryGadget is what the recovery paths use of the gadget.
type usbRecoveryGadget interface {
	GetUsbState() string
	HasFunction() bool
	HasKeyboard() bool
	IsUDCBound() (bool, error)
	IsGadgetAttachedToUDC() bool
	IsUsbHostPresent() (present bool, known bool)
	SoftReconnectIf(admit func(usbgadget.RecoveryView) error) error
	RebindUsbIf(admit func(usbgadget.RecoveryView) error) (int, error)
	UpdateGadgetConfigIf(admit func(usbgadget.RecoveryView) error) (int, error)
	ResetHIDFiles()
	OpenKeyboardHidFile() error
	ReopenKeyboardHidFile() error
	VerifyKeyboardWritable() error
	KeyboardWriteTimeoutStreak() int
	ClearHidWriteTimeoutStreaks()
	TakeHidWriteRecoveryAttempt() error
}

// The recovery paths reach the gadget and the clock through these, so tests
// run them without a device and without waiting.
var (
	usbRecoveryTarget usbRecoveryGadget
	usbNow            = time.Now
	usbSleep          = time.Sleep
	usbGo             = func(run func()) { go run() }
)

// usbRecoveryGate admits one reconnect at a time. The poller takes it for
// its recovery paths before it reads the state they act on, and a reconnect
// that runs off the polling loop keeps it until it is done, so none of them
// acts on what another one is changing.
var usbRecoveryGate sync.Mutex

// usbRebindBudget bounds the controller rebinds of every recovery path.
var (
	usbRebindBudget usbgadget.RebindBudget
	// usbRebindBudgetWarned is only accessed under usbRecoveryGate.
	usbRebindBudgetWarned bool
)

var (
	errUSBEmulationOff  = errors.New("USB emulation is turned off")
	errUSBMediumMounted = errors.New("virtual media is mounted")
	errUSBStateChanged  = errors.New("the USB state no longer calls for this step")
	errUSBRebindBudget  = errors.New("too many USB controller rebinds in the last hour")
)

// usbStepRefused reports a step that a guard stopped before it touched the
// gadget.
func usbStepRefused(err error) bool {
	return errors.Is(err, errUSBEmulationOff) || errors.Is(err, errUSBMediumMounted) ||
		errors.Is(err, errUSBStateChanged) || errors.Is(err, errUSBRebindBudget)
}

// usbStepGuard is what must still hold immediately before a recovery step.
// The gadget checks it under the lock that covers the step.
type usbStepGuard struct {
	// state reports whether the step may act on the current USB state. nil
	// admits every state.
	state func(state string) bool
	// keepMedium refuses the step while a virtual medium is mounted.
	keepMedium bool
}

func (c usbStepGuard) admit(view usbgadget.RecoveryView) error {
	if c.keepMedium && view.MediumMounted {
		return errUSBMediumMounted
	}
	if c.state != nil && !c.state(view.State) {
		return errUSBStateChanged
	}
	return nil
}

func usbStateIs(want string) func(string) bool {
	return func(state string) bool { return state == want }
}

// recoverySoftReconnect cycles the pull-up. It holds usbStateLock across the
// step: a request to turn USB emulation off either prevents the step or
// unbinds the controller after it.
func recoverySoftReconnect(guard usbStepGuard) error {
	usbStateLock.Lock()
	defer usbStateLock.Unlock()

	if !usbEmulationDesired {
		return errUSBEmulationOff
	}
	return usbRecoveryTarget.SoftReconnectIf(guard.admit)
}

// recoveryRebind rebinds the controller within the rebind budget.
func recoveryRebind(guard usbStepGuard) error {
	return recoveryRebindStep(guard, usbRecoveryTarget.RebindUsbIf)
}

// recoveryReconfigure rewrites the gadget, which rebinds the controller too.
func recoveryReconfigure(guard usbStepGuard) error {
	return recoveryRebindStep(guard, usbRecoveryTarget.UpdateGadgetConfigIf)
}

func recoveryRebindStep(guard usbStepGuard, step func(func(usbgadget.RecoveryView) error) (int, error)) error {
	usbStateLock.Lock()
	defer usbStateLock.Unlock()

	if !usbEmulationDesired {
		return errUSBEmulationOff
	}
	if !usbRebindAllowed(usbNow()) {
		return errUSBRebindBudget
	}
	rebinds, err := step(guard.admit)
	usbRebindBudget.Record(usbNow(), rebinds)
	return err
}

// usbRebindAllowed warns once each time the budget runs out. It requires
// usbRecoveryGate.
func usbRebindAllowed(now time.Time) bool {
	if usbRebindBudget.Allow(now) {
		usbRebindBudgetWarned = false
		return true
	}
	if !usbRebindBudgetWarned {
		usbRebindBudgetWarned = true
		usbLogger.Warn().Int("rebinds", usbgadget.USBRebindBudget).Dur("window", usbgadget.USBRebindBudgetWindow).
			Msg("USB controller rebind budget used up; recovery only soft-reconnects until it frees")
	}
	return false
}

func usbReadyForHidReports() bool {
	usbStateLock.Lock()
	state := usbState
	usbStateLock.Unlock()
	return usbgadget.IsUSBStateAttached(state)
}

func setUSBEmulationDesired(enabled bool) {
	usbStateLock.Lock()
	defer usbStateLock.Unlock()

	usbEmulationDesired = enabled
}

func setUSBRecoveryTimer(lastAttempt time.Time) {
	usbStateLock.Lock()
	defer usbStateLock.Unlock()

	lastUSBRecoveryTry = lastAttempt
	if !lastAttempt.IsZero() {
		lastUSBDisturbance = lastAttempt
	}
}

// attemptUSBRecovery requires usbRecoveryGate.
func attemptUSBRecovery(state string) string {
	g := usbRecoveryTarget
	now := usbNow()
	hasFunction := g.HasFunction()

	usbStateLock.Lock()
	shouldRecover := usbgadget.ShouldAttemptUSBRecovery(state, usbEmulationDesired && hasFunction, lastUSBRecoveryTry, now)
	if shouldRecover {
		lastUSBRecoveryTry = now
	}
	usbStateLock.Unlock()

	if !shouldRecover {
		return state
	}

	// A host that started a session since the poll read the state keeps it.
	sessionless := usbStepGuard{state: usbStateIs(usbgadget.USBStateNotAttached)}

	udcBound, _ := g.IsUDCBound()
	gadgetAttached := g.IsGadgetAttachedToUDC()

	if udcBound && gadgetAttached {
		hostPresent, hostKnown := g.IsUsbHostPresent()
		hostOK := hostKnown && hostPresent

		usbStateLock.Lock()
		hostAppeared := hostOK && !lastHostOK
		lastHostOK = hostOK
		sessionlessSoftCycles++
		escalate := hostOK && (sessionlessSoftCycles == 6 || sessionlessSoftCycles%60 == 0)
		usbStateLock.Unlock()

		// Without budget for a rebind, the soft reconnect is what is left.
		rebind := (hostAppeared || escalate) && usbRebindAllowed(now)
		if rebind && escalate {
			usbLogger.Warn().
				Int("soft_cycles", sessionlessSoftCycles).
				Msg("host present but no session after repeated soft reconnects; escalating to UDC rebind")
		}

		if !rebind {
			usbLogger.Debug().
				Bool("host_present", hostPresent).
				Bool("host_known", hostKnown).
				Msg("no USB host session; soft-reconnecting gadget")
			err := recoverySoftReconnect(sessionless)
			if err == nil || usbStepRefused(err) {
				return g.GetUsbState()
			}
			usbLogger.Warn().Msg("soft reconnect failed; falling back to UDC rebind")
		}
	}

	if !usbRebindAllowed(now) {
		return g.GetUsbState()
	}

	usbLogger.Warn().
		Bool("udc_bound", udcBound).
		Bool("gadget_attached", gadgetAttached).
		Msg("USB gadget is detached while USB emulation should be enabled; rebinding USB gadget")

	// A config left with no linked function cannot be bound to a UDC, so the
	// rebind fails with EINVAL and every retry fails the same way. Fall
	// through to the reconfigure below, which relinks the functions and is
	// the only thing that repairs that state.
	rebound := true
	if err := recoveryRebind(sessionless); usbStepRefused(err) {
		usbLogger.Info().Err(err).Msg("USB gadget rebind not needed any more")
		return g.GetUsbState()
	} else if err != nil {
		rebound = false
		usbLogger.Warn().Err(err).Msg("failed to recover USB gadget by rebinding USB device controller; attempting full USB gadget reconfigure")
	}

	if rebound {
		// Clear stale /dev/hidg* handles from the pre-rebind gadget instance.
		// The next write/open must use the newly recreated device nodes.
		g.ResetHIDFiles()

		if tryReopenKeyboard("udc_rebind", false) {
			return g.GetUsbState()
		}

		usbLogger.Warn().Msg("keyboard HID file not ready after UDC rebind; attempting full USB gadget reconfigure")
	}

	if err := recoveryReconfigure(usbStepGuard{}); err != nil {
		usbLogger.Warn().Err(err).Msg("failed to recover USB gadget with full gadget reconfigure")
		return g.GetUsbState()
	}
	g.ResetHIDFiles()

	if !tryReopenKeyboard("gadget_reconfigure", false) {
		usbLogger.Warn().Msg("keyboard HID file not ready after full USB recovery retry window")
	}

	return g.GetUsbState()
}

var usbRecoveryReopenDelays = []time.Duration{
	time.Second, time.Second, 2 * time.Second, 2 * time.Second,
	3 * time.Second, 3 * time.Second, 4 * time.Second, 4 * time.Second,
}

const keyboardProbeFailureLimit = 3

func tryReopenKeyboard(reason string, requireWritable bool) bool {
	g := usbRecoveryTarget
	probeFailures := 0
	for _, delay := range usbRecoveryReopenDelays {
		setUSBRecoveryTimer(usbNow())
		usbSleep(delay)
		if err := g.ReopenKeyboardHidFile(); err != nil {
			usbLogger.Debug().Err(err).Str("reason", reason).Msg("keyboard HID file reopen failed")
			continue
		}
		if g.GetUsbState() != usbgadget.USBStateConfigured {
			if requireWritable {
				continue
			}
			usbLogger.Info().Str("reason", reason).Msg("keyboard HID file reopened successfully after USB recovery")
			return true
		}
		if err := g.VerifyKeyboardWritable(); err != nil {
			probeFailures++
			usbLogger.Warn().Err(err).Str("reason", reason).Int("probe_failures", probeFailures).
				Msg("keyboard HID file reopened but not writable")
			if probeFailures >= keyboardProbeFailureLimit {
				return false
			}
			continue
		}
		usbLogger.Info().Str("reason", reason).Msg("keyboard HID file reopened and verified writable after USB recovery")
		return true
	}
	return false
}

// attemptHidWriteRecovery requires usbRecoveryGate.
func attemptHidWriteRecovery(state string) string {
	g := usbRecoveryTarget
	if state != usbgadget.USBStateConfigured {
		g.ClearHidWriteTimeoutStreaks()
		return state
	}

	now := usbNow()

	usbStateLock.Lock()
	desired := usbEmulationDesired
	lastAttempt := lastHidWriteRecoveryTry
	usbStateLock.Unlock()

	timeouts := g.KeyboardWriteTimeoutStreak()
	if !usbgadget.ShouldEscalateHidWriteRecovery(state, desired, timeouts, lastAttempt, now) {
		return state
	}

	usbStateLock.Lock()
	lastHidWriteRecoveryTry = now
	usbStateLock.Unlock()

	// The one attempt per stall is not spent on a rebind that cannot happen.
	if !usbRebindAllowed(now) {
		return state
	}
	if err := g.TakeHidWriteRecoveryAttempt(); err != nil {
		usbLogger.Warn().
			Int("consecutive_timeouts", timeouts).
			Msg(err.Error())
		return state
	}

	usbLogger.Warn().
		Int("consecutive_timeouts", timeouts).
		Msg("keyboard HID writes are timing out while USB is configured; reconnecting gadget")

	setUSBRecoveryTimer(usbNow())
	// A soft reconnect can restore HID while leaving mass-storage bulk
	// transfers stuck on this controller. Rebind so every function recovers.
	err := recoveryRebind(usbStepGuard{state: usbStateIs(usbgadget.USBStateConfigured)})
	if usbStepRefused(err) {
		usbLogger.Debug().Err(err).Msg("not rebinding USB device controller for keyboard HID write timeouts")
		return g.GetUsbState()
	}
	if err == nil {
		if tryReopenKeyboard("hid_write_timeout_rebind", true) {
			return g.GetUsbState()
		}
	}

	usbLogger.Warn().Msg("keyboard HID writes still failing after UDC rebind; attempting full USB gadget reconfigure")

	if err := recoveryReconfigure(usbStepGuard{}); err != nil {
		usbLogger.Warn().Err(err).Msg("failed to recover USB gadget with full gadget reconfigure")
		return g.GetUsbState()
	}
	g.ResetHIDFiles()

	if !tryReopenKeyboard("hid_write_timeout_reconfigure", true) {
		usbLogger.Warn().Msg("keyboard HID file not ready after full USB recovery retry window")
	}

	return g.GetUsbState()
}

func triggerUSBStateUpdate() {
	go func() {
		if currentSession == nil {
			usbLogger.Debug().Msg("No active RPC session, skipping USB state update")
			return
		}
		writeJSONRPCEvent("usbState", usbState, currentSession)
	}()
}

// stuckRecovery is guarded by usbStateLock.
var stuckRecovery usbgadget.StuckRecovery

// nextUSBStuckAction feeds one observation to the stuck rule, which needs
// every one of them to tell a session that lasts from one that flaps. Only a
// poll that holds usbRecoveryGate asks the rule for an action.
func nextUSBStuckAction(state string, gated bool) usbgadget.StuckRecoveryAction {
	hostPresent, hostKnown := usbRecoveryTarget.IsUsbHostPresent()
	now := usbNow()

	usbStateLock.Lock()
	stuckRecovery.Observe(state, usbEmulationDesired, hostPresent, hostKnown, now)
	action := usbgadget.StuckRecoveryNone
	if gated {
		action = stuckRecovery.Next(lastUSBDisturbance, now)
	}
	usbStateLock.Unlock()

	switch {
	case action == usbgadget.StuckRecoveryGiveUp:
		usbLogger.Warn().Msgf("USB stuck in %s; automatic reconnect gave up after %d attempts",
			state, usbgadget.USBStuckAttempts)
		return usbgadget.StuckRecoveryNone
	case action == usbgadget.StuckRecoveryRebind && !usbRebindAllowed(now):
		// The attempt waits for the rebind budget.
		return usbgadget.StuckRecoveryNone
	}
	return action
}

// runUSBStuckRecovery reconnects a gadget that the host left before
// "configured". It runs off the polling loop, because it waits for the host,
// and releases usbRecoveryGate when it is done.
func runUSBStuckRecovery(action usbgadget.StuckRecoveryAction) {
	defer usbRecoveryGate.Unlock()
	g := usbRecoveryTarget

	// The poll that decided this is over. Each step checks again, under the
	// locks that cover it, that USB emulation is on, that the gadget is still
	// stuck, and that no virtual medium is mounted: a host that got through
	// in the meantime keeps its session, and a host that may be reading a
	// drive keeps the drive.
	stuck := usbStepGuard{state: usbgadget.IsUSBStateStuck, keepMedium: true}
	attempt := 0
	// acted counts the attempt once a step was let through, whatever came of it.
	acted := func() {
		if attempt != 0 {
			return
		}
		now := usbNow()
		usbStateLock.Lock()
		stuckRecovery.Attempted(now)
		attempt = stuckRecovery.Attempts()
		lastUSBRecoveryTry = now
		lastUSBDisturbance = now
		usbStateLock.Unlock()
	}

	if action == usbgadget.StuckRecoverySoftReconnect {
		err := recoverySoftReconnect(stuck)
		if usbStepRefused(err) {
			usbLogger.Debug().Err(err).Msg("USB enumeration recovery not needed or not possible now")
			return
		}
		acted()
		if err == nil {
			usbLogger.Info().Int("attempt", attempt).Msg("USB enumeration stalled; soft-reconnected gadget")
			return
		}
		usbLogger.Warn().Err(err).Int("attempt", attempt).Msg("soft reconnect failed; falling back to UDC rebind")
	}

	err := recoveryRebind(stuck)
	if usbStepRefused(err) {
		usbLogger.Debug().Err(err).Msg("USB enumeration recovery not needed or not possible now")
		return
	}
	acted()
	defer func() { setUSBRecoveryTimer(usbNow()) }()
	if err != nil {
		usbLogger.Warn().Err(err).Int("attempt", attempt).Msg("USB enumeration recovery rebind failed")
		return
	}
	usbLogger.Info().Int("attempt", attempt).Msg("USB enumeration stalled; rebound USB device controller")
	// Without a keyboard, the next poll observes enumeration directly; probing
	// an intentionally disabled HID function would report a false failure.
	if g.HasKeyboard() && !tryReopenKeyboard("enumeration_timeout", true) {
		usbLogger.Info().Str("state", g.GetUsbState()).Int("attempt", attempt).
			Msg("USB enumeration recovery did not restore a configured, writable keyboard")
	}
}

func checkUSBState() {
	g := usbRecoveryTarget
	// While a reconnect holds the gate, the poller only reports.
	gated := usbRecoveryGate.TryLock()
	defer func() {
		if gated {
			usbRecoveryGate.Unlock()
		}
	}()

	newState := g.GetUsbState()
	action := nextUSBStuckAction(newState, gated)
	if action != usbgadget.StuckRecoveryNone {
		// The reconnect takes the gate with it.
		gated = false
		usbGo(func() { runUSBStuckRecovery(action) })
	} else if gated {
		if newState == usbgadget.USBStateNotAttached {
			newState = attemptUSBRecovery(newState)
		} else {
			newState = attemptHidWriteRecovery(newState)
		}
	}

	usbStateLock.Lock()
	defer usbStateLock.Unlock()

	attached := usbgadget.IsUSBStateAttached(newState)

	if newState == usbState {
		return
	}

	oldState := usbState
	usbState = newState
	usbLogger.Info().Str("from", oldState).Str("to", newState).Msg("USB state changed")

	if attached {
		openErr := g.OpenKeyboardHidFile()
		if openErr == nil {
			lastUSBRecoveryTry = time.Time{}
			sessionlessSoftCycles = 0
			correctiveRebinds = 0
		} else {
			now := usbNow()
			gate := usbgadget.USBRecoveryRetryInterval << min(correctiveRebinds, 6)
			if gated && (lastUSBRecoveryTry.IsZero() || now.Sub(lastUSBRecoveryTry) >= gate) {
				correctiveRebinds++
				usbLogger.Warn().Err(openErr).Str("state", newState).Msg("HID chardev broken after state change, attempting corrective rebind")

				usbStateLock.Unlock()

				if err := recoverHIDChardev(); err != nil {
					usbLogger.Warn().Err(err).Msg("corrective rebind failed")
				}

				usbStateLock.Lock()
				usbState = g.GetUsbState()
			} else {
				usbState = oldState
				return
			}
		}
	}

	requestDisplayUpdate(false, "usb_state_changed")
	triggerUSBStateUpdate()
}

// recoverHIDChardev is rebindAndRecoverHID for the poller: the same rebind,
// within the rebind budget. It requires usbRecoveryGate.
func recoverHIDChardev() error {
	setUSBRecoveryTimer(usbNow())
	if err := recoveryRebind(usbStepGuard{}); err != nil {
		return fmt.Errorf("hid-chardev-broken: corrective USB rebind failed: %w", err)
	}
	usbRecoveryTarget.ResetHIDFiles()
	if !tryReopenKeyboard("hid-chardev-broken", false) {
		usbLogger.Warn().Msg("keyboard HID file not ready after hid-chardev-broken rebind")
	}
	setUSBRecoveryTimer(usbNow())
	return nil
}
