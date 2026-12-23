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

	usbEmulationDesired     = true
	lastUSBRecoveryTry      time.Time
	lastHidWriteRecoveryTry time.Time
	lastHostOK              bool
	sessionlessSoftCycles   int
	correctiveRebinds       int
)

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

// Only accessed by the USB state poller.
var unverifiedHostRecovery usbgadget.UnverifiedHostRecovery

type keyboardReopener interface {
	GetUsbState() string
	ReopenKeyboardHidFile() error
	VerifyKeyboardWritable() error
}

type usbRecoveryTarget interface {
	keyboardReopener
	HasFunction() bool
	HasKeyboard() bool
	UsbCable() usbgadget.USBCableReading
	IsUDCBound() (bool, error)
	IsGadgetAttachedToUDC() bool
	SoftReconnect() error
	MassStorageInUse() bool
	RebindUsbIfIdle(maxBinds int) (int, error)
	RebindUsb(ignoreUnbindError bool) error
	UpdateGadgetConfig() error
	ResetHIDFiles()
}

// attemptUSBRecovery takes the state of every poll, so that the cable is
// tracked without gaps, and acts only in the "not attached" state.
func attemptUSBRecovery(target usbRecoveryTarget, state string, now time.Time) string {
	hasFunction := target.HasFunction()
	// One read, so that host and charger describe the same moment.
	cable := target.UsbCable()

	usbStateLock.Lock()
	desired := usbEmulationDesired && hasFunction
	shouldRecover := usbgadget.ShouldAttemptUSBRecovery(state, desired, lastUSBRecoveryTry, now)
	if shouldRecover {
		lastUSBRecoveryTry = now
	}
	usbStateLock.Unlock()
	unverifiedHostRecovery.Observe(state, desired, cable, now)

	if !shouldRecover {
		return state
	}

	udcBound, _ := target.IsUDCBound()
	gadgetAttached := target.IsGadgetAttachedToUDC()

	if udcBound && gadgetAttached {
		hostPresent, hostKnown := cable.HostPresent, cable.Known
		hostOK := hostKnown && hostPresent

		usbStateLock.Lock()
		hostAppeared := hostOK && !lastHostOK
		lastHostOK = hostOK
		sessionlessSoftCycles++
		escalate := hostOK && (sessionlessSoftCycles == 6 || sessionlessSoftCycles%60 == 0)
		usbStateLock.Unlock()

		if escalate {
			usbLogger.Warn().
				Int("soft_cycles", sessionlessSoftCycles).
				Msg("host present but no session after repeated soft reconnects; escalating to UDC rebind")
		}

		if !hostAppeared && !escalate {
			usbLogger.Debug().
				Bool("host_present", hostPresent).
				Bool("host_known", hostKnown).
				Msg("no USB host session; soft-reconnecting gadget")
			err := target.SoftReconnect()
			pullupDown := errors.Is(err, usbgadget.ErrPullupDown)
			if err == nil || pullupDown {
				return recoverUnverifiedHost(target, pullupDown, now)
			}
			usbLogger.Warn().Msg("soft reconnect failed; falling back to UDC rebind")
		}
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
	if err := target.RebindUsb(true); err != nil {
		rebound = false
		usbLogger.Warn().Err(err).Msg("failed to recover USB gadget by rebinding USB device controller; attempting full USB gadget reconfigure")
	}

	if rebound {
		// Clear stale /dev/hidg* handles from the pre-rebind gadget instance.
		// The next write/open must use the newly recreated device nodes.
		target.ResetHIDFiles()

		if tryReopenKeyboardOn(target, "udc_rebind", false) {
			return target.GetUsbState()
		}

		usbLogger.Warn().Msg("keyboard HID file not ready after UDC rebind; attempting full USB gadget reconfigure")
	}

	if err := target.UpdateGadgetConfig(); err != nil {
		usbLogger.Warn().Err(err).Msg("failed to recover USB gadget with full gadget reconfigure")
		return target.GetUsbState()
	}
	target.ResetHIDFiles()

	if !tryReopenKeyboardOn(target, "gadget_reconfigure", false) {
		usbLogger.Warn().Msg("keyboard HID file not ready after full USB recovery retry window")
	}

	return target.GetUsbState()
}

// recoverUnverifiedHost runs after a soft reconnect that the kernel accepted.
// admitted is the recovery timer value of this attempt. The rebind is the
// only recovery step here: a full reconfigure would rebind again, outside the
// limit.
func recoverUnverifiedHost(target usbRecoveryTarget, pullupDown bool, admitted time.Time) string {
	// The host may have enumerated during the soft reconnect.
	state := target.GetUsbState()
	if state != usbgadget.USBStateNotAttached {
		return state
	}

	reason, maxBinds, gaveUp := unverifiedHostRecovery.ShouldRebind(pullupDown, target.MassStorageInUse(), admitted)
	if gaveUp {
		usbLogger.Warn().Str("reason", reason).Int("rebinds", usbgadget.USBUnverifiedHostRebindLimit).
			Msg("USB is still not attached after the permitted controller rebinds; no more until USB stays configured or the cable state changes")
	}
	if maxBinds == 0 {
		return state
	}

	// Serialize the last checks and the rebind with setUSBEmulationDesired
	// and setUSBRecoveryTimer: a disable request or a deliberate
	// reconfiguration either prevents the rebind or runs after it. A timer
	// that moved means such a change started after this attempt was admitted.
	usbStateLock.Lock()
	if !usbEmulationDesired || !lastUSBRecoveryTry.Equal(admitted) {
		usbStateLock.Unlock()
		usbLogger.Debug().Str("reason", reason).Msg("USB was turned off or reconfigured during recovery; not rebinding")
		return target.GetUsbState()
	}
	usbLogger.Info().Str("reason", reason).Msg("no USB host session; rebinding USB device controller")
	binds, err := target.RebindUsbIfIdle(maxBinds)
	usbStateLock.Unlock()
	unverifiedHostRecovery.RecordBinds(binds, admitted)

	switch {
	case errors.Is(err, usbgadget.ErrUSBInUse):
		usbLogger.Debug().Err(err).Msg("not rebinding USB device controller")
	case err != nil:
		usbLogger.Warn().Err(err).Int("binds", binds).Msg("failed to rebind USB device controller")
	case binds > 0:
		target.ResetHIDFiles()
		if target.HasKeyboard() && !tryReopenKeyboardOn(target, "unverified_host_rebind", false) {
			usbLogger.Warn().Msg("keyboard HID file not ready after UDC rebind")
		}
	}
	return target.GetUsbState()
}

var usbRecoveryReopenDelays = []time.Duration{
	time.Second, time.Second, 2 * time.Second, 2 * time.Second,
	3 * time.Second, 3 * time.Second, 4 * time.Second, 4 * time.Second,
}

const keyboardProbeFailureLimit = 3

func tryReopenKeyboard(reason string, requireWritable bool) bool {
	return tryReopenKeyboardOn(gadget, reason, requireWritable)
}

func tryReopenKeyboardOn(target keyboardReopener, reason string, requireWritable bool) bool {
	probeFailures := 0
	for _, delay := range usbRecoveryReopenDelays {
		setUSBRecoveryTimer(time.Now())
		time.Sleep(delay)
		if err := target.ReopenKeyboardHidFile(); err != nil {
			usbLogger.Debug().Err(err).Str("reason", reason).Msg("keyboard HID file reopen failed")
			continue
		}
		if target.GetUsbState() != usbgadget.USBStateConfigured {
			if requireWritable {
				continue
			}
			usbLogger.Info().Str("reason", reason).Msg("keyboard HID file reopened successfully after USB recovery")
			return true
		}
		if err := target.VerifyKeyboardWritable(); err != nil {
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

func attemptHidWriteRecovery(state string) string {
	if state != usbgadget.USBStateConfigured {
		gadget.ClearHidWriteTimeoutStreaks()
		return state
	}

	now := time.Now()

	usbStateLock.Lock()
	desired := usbEmulationDesired
	lastAttempt := lastHidWriteRecoveryTry
	usbStateLock.Unlock()

	timeouts := gadget.KeyboardWriteTimeoutStreak()
	if !usbgadget.ShouldEscalateHidWriteRecovery(state, desired, timeouts, lastAttempt, now) {
		return state
	}

	usbStateLock.Lock()
	lastHidWriteRecoveryTry = now
	usbStateLock.Unlock()

	if err := gadget.TakeHidWriteRecoveryAttempt(); err != nil {
		usbLogger.Warn().
			Int("consecutive_timeouts", timeouts).
			Msg(err.Error())
		return state
	}

	usbLogger.Warn().
		Int("consecutive_timeouts", timeouts).
		Msg("keyboard HID writes are timing out while USB is configured; reconnecting gadget")

	setUSBRecoveryTimer(time.Now())
	// A soft reconnect can restore HID while leaving mass-storage bulk
	// transfers stuck on this controller. Rebind so every function recovers.
	if err := gadget.RebindUsb(true); err == nil {
		if tryReopenKeyboard("hid_write_timeout_rebind", true) {
			return gadget.GetUsbState()
		}
	}

	usbLogger.Warn().Msg("keyboard HID writes still failing after UDC rebind; attempting full USB gadget reconfigure")

	if err := gadget.UpdateGadgetConfig(); err != nil {
		usbLogger.Warn().Err(err).Msg("failed to recover USB gadget with full gadget reconfigure")
		return gadget.GetUsbState()
	}
	gadget.ResetHIDFiles()

	if !tryReopenKeyboard("hid_write_timeout_reconfigure", true) {
		usbLogger.Warn().Msg("keyboard HID file not ready after full USB recovery retry window")
	}

	return gadget.GetUsbState()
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

func attemptUSBEnumerationRecovery(state string) string {
	hostPresent, hostKnown := gadget.IsUsbHostPresent()
	now := time.Now()
	usbStateLock.Lock()
	shouldRecover := enumerationRecovery.ShouldAttempt(state, usbEmulationDesired, hostPresent, hostKnown, lastUSBRecoveryTry, now)
	if !shouldRecover {
		usbStateLock.Unlock()
		return state
	}
	lastUSBRecoveryTry = now
	defer func() { setUSBRecoveryTimer(time.Now()) }()

	udcBound, _ := gadget.IsUDCBound()
	usbLogger.Warn().Str("state", state).Bool("host_present", hostPresent).
		Bool("udc_bound", udcBound).Bool("gadget_attached", gadget.IsGadgetAttachedToUDC()).
		Msg("USB enumeration stalled; attempting one controller rebind")
	// Serialize the decision and rebind with setUSBEmulationDesired: a disable
	// request must either prevent recovery or unbind after recovery finishes.
	err := gadget.RebindUsb(true)
	usbStateLock.Unlock()
	if err != nil {
		usbLogger.Warn().Err(err).Msg("USB enumeration recovery rebind failed; automatic enumeration retry exhausted")
	} else if gadget.HasKeyboard() && !tryReopenKeyboard("enumeration_timeout", true) {
		usbLogger.Warn().Str("state", gadget.GetUsbState()).
			Msg("USB enumeration recovery did not restore a configured, writable keyboard; automatic enumeration retry exhausted")
	}
	// Without a keyboard, the next poll observes enumeration directly; probing
	// an intentionally disabled HID function would report a false failure.
	return gadget.GetUsbState()
}

func checkUSBState() {
	newState := gadget.GetUsbState()
	newState = attemptUSBEnumerationRecovery(newState)
	polledState := newState
	newState = attemptUSBRecovery(gadget, polledState, time.Now())
	if polledState != usbgadget.USBStateNotAttached {
		newState = attemptHidWriteRecovery(newState)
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
		openErr := gadget.OpenKeyboardHidFile()
		if openErr == nil {
			lastUSBRecoveryTry = time.Time{}
			sessionlessSoftCycles = 0
			correctiveRebinds = 0
		} else {
			now := time.Now()
			gate := usbgadget.USBRecoveryRetryInterval << min(correctiveRebinds, 6)
			if lastUSBRecoveryTry.IsZero() || now.Sub(lastUSBRecoveryTry) >= gate {
				correctiveRebinds++
				usbLogger.Warn().Err(openErr).Str("state", newState).Msg("HID chardev broken after state change, attempting corrective rebind")

				usbStateLock.Unlock()

				if err := rebindAndRecoverHID("hid-chardev-broken"); err != nil {
					usbLogger.Warn().Err(err).Msg("corrective rebind failed")
				}

				usbStateLock.Lock()
				usbState = gadget.GetUsbState()
			} else {
				usbState = oldState
				return
			}
		}
	}

	requestDisplayUpdate(false, "usb_state_changed")
	triggerUSBStateUpdate()
}
