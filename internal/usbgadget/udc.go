package usbgadget

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

func getUdcs() []string {
	var udcs []string

	files, err := os.ReadDir("/sys/devices/platform/usbdrd")
	if err != nil {
		return nil
	}

	for _, file := range files {
		if !file.IsDir() || !strings.HasSuffix(file.Name(), ".usb") {
			continue
		}
		udcs = append(udcs, file.Name())
	}

	return udcs
}

func (u *UsbGadget) WakeHost() error {
	return os.WriteFile(path.Join(udcClassPath, u.udc, "srp"), []byte("1"), 0200)
}

func (u *UsbGadget) IsBusSuspended() bool {
	link, err := os.ReadFile(path.Join(usbDebugPath, u.udc, "link_state"))
	return err == nil && strings.HasSuffix(strings.TrimSpace(string(link)), "Suspend")
}

// maxControllerBinds is the most binds one controller rebind makes: the
// rebind and one retry.
const maxControllerBinds = 2

func (u *UsbGadget) rebindController(ignoreUnbindError bool) error {
	_, err := u.rebindControllerCounted(ignoreUnbindError, maxControllerBinds)
	return err
}

// rebindControllerCounted makes at most maxBinds binds and reports how many
// it attempted, failed ones included.
func (u *UsbGadget) rebindControllerCounted(ignoreUnbindError bool, maxBinds int) (binds int, err error) {
	_ = softDisconnect(u.udc)

	err = os.WriteFile(path.Join(dwc3Path, "unbind"), []byte(u.udc), 0644)
	if err != nil && !ignoreUnbindError {
		return 0, err
	}
	binds = 1
	if err := u.bindController(); err != nil {
		return binds, err
	}

	// The DWC3 controller on the RV1106 has a race condition where rapid
	// unbind→bind can leave HID chardevs (e.g. /dev/hidg0) permanently
	// returning ENXIO even though the sysfs entry and device node exist.
	// Verify the chardev is functional; if not, rebind once more with a
	// brief pause to allow the kernel to finish cleanup.
	if binds < maxBinds && !isHidgChardevHealthy() {
		_ = os.WriteFile(path.Join(dwc3Path, "unbind"), []byte(u.udc), 0644)
		udcSleep(100 * time.Millisecond)
		binds++
		if err := u.bindController(); err != nil {
			return binds, fmt.Errorf("retry bind after hidg verification failed: %w", err)
		}
	}

	return binds, nil
}

func (u *UsbGadget) bindController() error {
	refreshed, err := u.refreshCameraFunction()
	if err != nil {
		return err
	}
	if err := os.WriteFile(path.Join(dwc3Path, "bind"), []byte(u.udc), 0644); err != nil {
		return err
	}
	if refreshed {
		return u.attachGadget()
	}
	return nil
}

func (u *UsbGadget) attachGadget() error {
	return os.WriteFile(path.Join(u.kvmGadgetPath, "UDC"), []byte(u.udc), 0644)
}

func softConnectPath(udc string) string {
	return path.Join(udcClassPath, udc, "soft_connect")
}

// dwc3RegdumpPath is the controller register dump debugfs exposes. JetKVM
// mounts debugfs from fstab.
func dwc3RegdumpPath(udc string) string {
	return path.Join(usbDebugPath, udc, "regdump")
}

// dwc3RunStop reads DCTL.RUN_STOP from a register dump. The bit is the
// pull-up: soft_connect clears it on "disconnect" and sets it on "connect",
// while the sysfs state and speed files keep their last value across both.
func dwc3RunStop(regdump []byte) (bool, error) {
	for _, line := range strings.Split(string(regdump), "\n") {
		name, value, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(name) != "DCTL" {
			continue
		}
		v, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimSpace(value), "0x"), 16, 32)
		if err != nil {
			return false, fmt.Errorf("parse DCTL %q: %w", value, err)
		}
		return v&(1<<31) != 0, nil
	}
	return false, fmt.Errorf("DCTL not found in register dump")
}

// pullupState reads the pull-up from the controller register dump. Without a
// readable dump the state is not known.
func pullupState(udc string) (on bool, known bool) {
	regdump, err := os.ReadFile(dwc3RegdumpPath(udc))
	if err != nil {
		return false, false
	}
	on, err = dwc3RunStop(regdump)
	return on, err == nil
}

// isPullupEnabled reports whether the controller presents the gadget to the
// host. Without a readable register dump it reports false, which makes the
// caller rebind as it always did before adoption existed.
func isPullupEnabled(udc string) bool {
	on, _ := pullupState(udc)
	return on
}

// ErrPullupDown reports a soft connect that the kernel accepted while the
// pull-up stayed off, so the host still sees no device.
var ErrPullupDown = errors.New("pull-up is still off after soft connect")

// pullupSettleTime is the wait between the soft connect and the check.
const pullupSettleTime = 100 * time.Millisecond

// verifyPullup checks that a soft connect took effect. The controller can
// fail to start ("failed to enable ep0out" in the kernel log) while the
// soft_connect write still succeeds. An unreadable pull-up is not an error.
func verifyPullup(read func() (on bool, known bool), settle func()) error {
	settle()
	if on, known := read(); known && !on {
		return ErrPullupDown
	}
	return nil
}

func softDisconnect(udc string) error {
	err := os.WriteFile(softConnectPath(udc), []byte("disconnect"), 0644)
	if err == nil {
		udcSleep(100 * time.Millisecond)
	}
	return err
}

func softConnect(udc string) error {
	return os.WriteFile(softConnectPath(udc), []byte("connect"), 0644)
}

func (u *UsbGadget) SoftReconnect() error {
	u.configLock.Lock()
	defer u.configLock.Unlock()

	if err := softDisconnect(u.udc); err != nil {
		return err
	}
	// The host re-enumerates on reconnect, the same as after a rebind.
	u.resetHidHandover()
	if err := softConnect(u.udc); err != nil {
		return err
	}
	return verifyPullup(
		func() (bool, bool) { return pullupState(u.udc) },
		func() { udcSleep(pullupSettleTime) },
	)
}

func isHidgChardevHealthy() bool {
	f, err := os.OpenFile(hidgDevicePath, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	f.Close()
	return true
}

func (u *UsbGadget) rebindUsb(ignoreUnbindError bool) error {
	_, err := u.rebindUsbCounted(ignoreUnbindError, maxControllerBinds)
	return err
}

func (u *UsbGadget) rebindUsbCounted(ignoreUnbindError bool, maxBinds int) (int, error) {
	if !u.hasFunction() {
		return 0, nil
	}
	u.log.Info().Str("udc", u.udc).Msg("rebinding USB gadget to UDC")
	// f_hid re-initialises the same cdev on every bind. Descriptors left open
	// from the previous bind would drop the fresh refcount to zero when they
	// are finally closed, and every open after that fails with ENXIO.
	u.ResetHIDFiles()
	binds, err := u.rebindControllerCounted(ignoreUnbindError, maxBinds)
	if err != nil {
		return binds, err
	}
	u.resetHidHandover()
	udcSleep(100 * time.Millisecond)
	if !u.IsGadgetAttachedToUDC() {
		return binds, u.attachGadget()
	}
	return binds, nil
}

// ErrUSBInUse reports a rebind that RebindUsbIfIdle withheld.
var ErrUSBInUse = errors.New("USB gadget is in use")

// RebindUsbIfIdle rebinds the controller only while the gadget is still "not
// attached" and no virtual medium is mounted. Both are read under the lock
// that covers the rebind, so a host that enumerated or a medium that was
// mounted in the meantime keeps its session. It makes at most maxBinds binds
// and reports how many it attempted, failed ones included.
func (u *UsbGadget) RebindUsbIfIdle(maxBinds int) (binds int, err error) {
	err = u.rebindUsbWith(func() error {
		if state := u.GetUsbState(); state != USBStateNotAttached {
			return fmt.Errorf("%w: USB state is %q", ErrUSBInUse, state)
		}
		if u.massStorageInUse() {
			return fmt.Errorf("%w: a virtual medium is mounted", ErrUSBInUse)
		}
		if maxBinds < 1 {
			return nil
		}
		var err error
		binds, err = u.rebindUsbCounted(true, maxBinds)
		return err
	})
	return binds, err
}

// RebindUsb rebinds the USB gadget to the UDC.
func (u *UsbGadget) RebindUsb(ignoreUnbindError bool) error {
	return u.rebindUsbWith(func() error { return u.rebindUsb(ignoreUnbindError) })
}

// rebindUsbWith excludes descriptor admission for the entire public rebind.
// Configuration transactions use withHIDRebind while already holding configLock.
func (u *UsbGadget) rebindUsbWith(rebind func() error) error {
	u.configLock.Lock()
	defer u.configLock.Unlock()

	return u.withHIDRebind(rebind)
}

// withHIDRebind requires configLock and excludes HID access during a rebind.
func (u *UsbGadget) withHIDRebind(rebind func() error) error {
	u.hidLifecycle.Lock()
	defer u.hidLifecycle.Unlock()
	// An open may outlive its caller's timeout. It must return and close its
	// old-generation descriptor before the controller can be rebound.
	if err := u.hidOpens.wait(hidOpenDrainTimeout); err != nil {
		return err
	}

	return rebind()
}

// GetUsbState returns the current state of the USB gadget
func (u *UsbGadget) GetUsbState() (state string) {
	stateFile := path.Join(udcClassPath, u.udc, "state")
	var buf [64]byte
	n, err := readSysfsSmall(stateFile, buf[:])
	if err != nil {
		if os.IsNotExist(err) {
			return "not attached"
		} else {
			u.log.Trace().Err(err).Msg("failed to read usb state")
		}
		return "unknown"
	}
	return strings.TrimSpace(string(buf[:n]))
}

// IsUDCBound checks if the UDC state is bound.
func (u *UsbGadget) IsUDCBound() (bool, error) {
	udcFilePath := path.Join(dwc3Path, u.udc)
	_, err := os.Stat(udcFilePath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("error checking USB emulation state: %w", err)
	}
	return true, nil
}

func (u *UsbGadget) IsGadgetAttachedToUDC() bool {
	content, err := os.ReadFile(path.Join(u.kvmGadgetPath, "UDC"))
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(content)) != ""
}

// SetEmulationEnabled enables or disables USB emulation after draining HID opens
// and closing cached handles, so no old descriptor survives the controller change.
func (u *UsbGadget) SetEmulationEnabled(enabled bool) error {
	return u.rebindUsbWith(func() error {
		bound, err := u.IsUDCBound()
		if err != nil {
			return err
		}
		// A repeated request must not close healthy HID handles or their LED reader.
		if bound == enabled {
			return nil
		}
		u.ResetHIDFiles()
		if enabled {
			return u.BindUDC()
		}
		return u.UnbindUDC()
	})
}

// BindUDC binds the gadget to the UDC.
func (u *UsbGadget) BindUDC() error {
	if err := u.bindController(); err != nil {
		return fmt.Errorf("error binding UDC: %w", err)
	}
	return nil
}

// UnbindUDC unbinds the gadget from the UDC.
func (u *UsbGadget) UnbindUDC() error {
	_ = softDisconnect(u.udc)
	err := os.WriteFile(path.Join(dwc3Path, "unbind"), []byte(u.udc), 0644)
	if err != nil {
		return fmt.Errorf("error unbinding UDC: %w", err)
	}
	return nil
}
