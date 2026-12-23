package usbgadget

import "time"

// Variables so that tests can point them at a temporary directory.
var (
	dwc3Path     = "/sys/bus/platform/drivers/dwc3"
	udcClassPath = "/sys/class/udc"
	usbDebugPath = "/sys/kernel/debug/usb"
	// hidgDevicePath is the chardev used to verify HID function health after rebind.
	hidgDevicePath = "/dev/hidg0"

	udcSleep = time.Sleep
)

// Leave room for host polling and scheduler delays while the previous HID
// report is pending. A 10 ms deadline drops reports during ordinary bursts.
const hidWriteTimeout = 100 * time.Millisecond

const hidProbeWriteTimeout = 500 * time.Millisecond
