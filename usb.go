package kvm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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

// A host that takes a reconnect is back in "configured" within a second or
// two. Waiting longer only delays the controller rebind.
const usbReconnectTimeout = 5 * time.Second

// A host needs tens of milliseconds to enumerate, so this interval sees the
// states it passes through.
const usbEnumerationPollInterval = 20 * time.Millisecond

// usbReconnectCooldown is how long every caller waits after a manual
// reconnect has finished. A reconnect takes the keyboard and mouse away from
// whoever uses them, and one caller must not do that in a loop.
const usbReconnectCooldown = 30 * time.Second

// Reasons a manual reconnect was refused or failed. Clients get them in the
// data field of an apiErrUSBReconnect error and translate them.
const (
	usbReconnectBusy          = "busy"
	usbReconnectCooldownLeft  = "cooldown"
	usbReconnectEmulationOff  = "emulation_off"
	usbReconnectMediumMounted = "medium_mounted"
	usbReconnectShuttingDown  = "shutting_down"
	usbReconnectRebindLimit   = "rebind_limit"
	usbReconnectNotEnumerated = "not_enumerated"
)

func usbReconnectError(status int, reason, message string) *apiError {
	return &apiError{Status: status, Code: apiErrUSBReconnect, Message: message, Data: reason}
}

// usbReconnectRefusal names the guard that stopped a step.
func usbReconnectRefusal(err error) *apiError {
	switch {
	case errors.Is(err, errUSBEmulationOff):
		return usbReconnectError(http.StatusConflict, usbReconnectEmulationOff, "USB emulation is turned off.")
	case errors.Is(err, errUSBMediumMounted):
		return usbReconnectError(http.StatusConflict, usbReconnectMediumMounted, "Virtual media is mounted. Unmount it first.")
	case errors.Is(err, errUSBRebindBudget):
		return usbReconnectError(http.StatusOK, usbReconnectRebindLimit,
			"The target computer did not set up the USB device, and the USB controller was reset too often in the last hour to reset it again.")
	}
	return nil
}

// usbEnumerationWatch reports a host that has enumerated the gadget since the
// watch began: "configured" seen after another state. The state file keeps
// "configured" from the old session across a pull-up cycle, so that value
// alone says nothing about the new one.
type usbEnumerationWatch struct {
	left bool
}

func (w *usbEnumerationWatch) observe(state string) bool {
	if state != usbgadget.USBStateConfigured {
		w.left = true
		return false
	}
	return w.left
}

func rpcReconnectUsb() error {
	if gadget == nil {
		return fmt.Errorf("USB gadget is not initialized")
	}
	ctx := appCtx
	if ctx == nil {
		ctx = context.Background()
	}
	return reconnectUsb(ctx, usbReconnectTimeout)
}

// reconnectUsb takes the gadget off the host's bus and puts it back: first
// with the pull-up, then, if the host does not enumerate the gadget, with a
// controller rebind. It holds the recovery gate for all of it, so no
// automatic recovery acts on the states the reconnect passes through. ctx
// ends when the app shuts down.
func reconnectUsb(ctx context.Context, timeout time.Duration) error {
	if !usbRecoveryGate.TryLock() {
		return usbReconnectError(http.StatusConflict, usbReconnectBusy, "Another USB reconnect is running. Try again in a few seconds.")
	}
	defer usbRecoveryGate.Unlock()

	usbStateLock.Lock()
	cooling := !lastUSBReconnectDone.IsZero() && usbNow().Sub(lastUSBReconnectDone) < usbReconnectCooldown
	usbStateLock.Unlock()
	if cooling {
		return usbReconnectError(http.StatusConflict, usbReconnectCooldownLeft, "USB was reconnected less than 30 seconds ago. Wait and try again.")
	}

	g := usbRecoveryTarget
	usbLogger.Info().Str("state", g.GetUsbState()).Msg("reconnecting USB on request")

	// A reconnect removes the drive from a host that may be reading it.
	watch := &usbEnumerationWatch{}
	osServicesNoteKVMRestart()
	err := recoverySoftReconnect(usbStepGuard{keepMedium: true})
	if refusal := usbReconnectRefusal(err); refusal != nil {
		return refusal
	}
	// From here the host has lost the gadget at least once.
	defer func() {
		now := usbNow()
		usbStateLock.Lock()
		lastUSBReconnectDone = now
		lastUSBRecoveryTry = now
		usbStateLock.Unlock()
	}()
	if err != nil {
		usbLogger.Warn().Err(err).Msg("USB soft reconnect failed; rebinding USB device controller")
	} else if waitForUsbEnumeration(ctx, g, watch, timeout) {
		return nil
	}

	if ctx.Err() != nil {
		return usbReconnectError(http.StatusServiceUnavailable, usbReconnectShuttingDown, "The JetKVM is shutting down.")
	}
	osServicesNoteKVMRestart()
	// The checks run again under the locks that cover the rebind: USB
	// emulation, a medium mounted during the wait, and a host that enumerated
	// the gadget after the last look at the state.
	err = recoveryRebind(usbStepGuard{keepMedium: true, state: func(state string) bool { return !watch.observe(state) }})
	if errors.Is(err, errUSBStateChanged) {
		return nil
	}
	if refusal := usbReconnectRefusal(err); refusal != nil {
		return refusal
	}
	if err != nil {
		return fmt.Errorf("USB controller rebind failed: %w", err)
	}
	g.ResetHIDFiles()

	if !waitForUsbEnumeration(ctx, g, &usbEnumerationWatch{}, timeout) {
		return usbReconnectError(http.StatusOK, usbReconnectNotEnumerated,
			fmt.Sprintf("The target computer did not set up the USB device (USB state: %s).", g.GetUsbState()))
	}
	if err := g.OpenKeyboardHidFile(); err != nil {
		usbLogger.Warn().Err(err).Msg("keyboard HID file not ready after the reconnect")
	}
	return nil
}

// waitForUsbEnumeration waits until watch has seen the host enumerate the
// gadget.
func waitForUsbEnumeration(ctx context.Context, g usbRecoveryGadget, watch *usbEnumerationWatch, timeout time.Duration) bool {
	deadline := usbNow().Add(timeout)
	for {
		if watch.observe(g.GetUsbState()) {
			return true
		}
		if ctx.Err() != nil || !usbNow().Before(deadline) {
			return false
		}
		usbSleep(usbEnumerationPollInterval)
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

	usbEmulationDesired     = true
	lastUSBRecoveryTry      time.Time
	lastHidWriteRecoveryTry time.Time
	lastUSBReconnectDone    time.Time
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
)

// usbRecoveryGate admits one reconnect at a time. The manual reconnect and
// the poller with all its recovery paths take it before they read the state
// they act on, so none of them acts on what another one is changing.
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

// Only accessed by the USB state poller.
var enumerationRecovery usbgadget.EnumerationRecovery

// attemptUSBEnumerationRecovery requires usbRecoveryGate.
func attemptUSBEnumerationRecovery(state string) string {
	g := usbRecoveryTarget
	hostPresent, hostKnown := g.IsUsbHostPresent()
	now := usbNow()
	usbStateLock.Lock()
	// Without budget for the rebind the one attempt is kept for later.
	desired := usbEmulationDesired && usbRebindAllowed(now)
	shouldRecover := enumerationRecovery.ShouldAttempt(state, desired, hostPresent, hostKnown, lastUSBRecoveryTry, now)
	if shouldRecover {
		lastUSBRecoveryTry = now
	}
	usbStateLock.Unlock()
	if !shouldRecover {
		return state
	}
	defer func() { setUSBRecoveryTimer(usbNow()) }()

	udcBound, _ := g.IsUDCBound()
	usbLogger.Warn().Str("state", state).Bool("host_present", hostPresent).
		Bool("udc_bound", udcBound).Bool("gadget_attached", g.IsGadgetAttachedToUDC()).
		Msg("USB enumeration stalled; attempting one controller rebind")
	// The rebind checks USB emulation and the state again under the locks
	// that cover it: a disable request either prevents the rebind or unbinds
	// after it, and a host that got past "default" in the meantime keeps its
	// session.
	err := recoveryRebind(usbStepGuard{state: usbStateIs(usbgadget.USBStateDefault)})
	if usbStepRefused(err) {
		usbLogger.Info().Err(err).Msg("USB enumeration recovery not needed any more")
	} else if err != nil {
		usbLogger.Warn().Err(err).Msg("USB enumeration recovery rebind failed; automatic enumeration retry exhausted")
	} else if g.HasKeyboard() && !tryReopenKeyboard("enumeration_timeout", true) {
		usbLogger.Warn().Str("state", g.GetUsbState()).
			Msg("USB enumeration recovery did not restore a configured, writable keyboard; automatic enumeration retry exhausted")
	}
	// Without a keyboard, the next poll observes enumeration directly; probing
	// an intentionally disabled HID function would report a false failure.
	return g.GetUsbState()
}

func checkUSBState() {
	g := usbRecoveryTarget
	// While a manual reconnect holds the gate, the poller only reports.
	gated := usbRecoveryGate.TryLock()
	if gated {
		defer usbRecoveryGate.Unlock()
	}

	newState := g.GetUsbState()
	if gated {
		newState = attemptUSBEnumerationRecovery(newState)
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
