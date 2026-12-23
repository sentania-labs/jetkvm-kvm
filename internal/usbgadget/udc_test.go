package usbgadget

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// Register dumps taken on an RV1106 (kernel 5.10) with the host attached.
const (
	regdumpConnected    = "DCFG = 0x00080804\nDCTL = 0x80f00a00\nDSTS = 0x00826600\n"
	regdumpDisconnected = "DCFG = 0x00080804\nDCTL = 0x00f00a00\nDSTS = 0x00d35cd9\n"
)

func TestDwc3RunStop(t *testing.T) {
	for _, tc := range []struct {
		name    string
		regdump string
		want    bool
		wantErr bool
	}{
		{"connected", regdumpConnected, true, false},
		{"soft disconnected", regdumpDisconnected, false, false},
		{"no DCTL", "DCFG = 0x00080804\n", false, true},
		{"garbage", "DCTL = zz\n", false, true},
	} {
		got, err := dwc3RunStop([]byte(tc.regdump))
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", tc.name, err, tc.wantErr)
		}
		if got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestVerifyPullup(t *testing.T) {
	for _, tc := range []struct {
		name    string
		on      bool
		known   bool
		wantErr error
	}{
		{"pull-up on", true, true, nil},
		{"pull-up still off", false, true, ErrPullupDown},
		{"debugfs unreadable", false, false, nil},
	} {
		var calls []string
		err := verifyPullup(
			func() (bool, bool) { calls = append(calls, "read"); return tc.on, tc.known },
			func() { calls = append(calls, "settle") },
		)
		if !errors.Is(err, tc.wantErr) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.wantErr)
		}
		if len(calls) != 2 || calls[0] != "settle" || calls[1] != "read" {
			t.Errorf("%s: calls = %v, want one read after the settle time", tc.name, calls)
		}
	}
}

func TestPullupState(t *testing.T) {
	// No register dump exists for this name, as on a system without debugfs.
	if on, known := pullupState("no-such-udc"); on || known {
		t.Fatalf("pullupState() = (%v, %v), want (false, false)", on, known)
	}
}

// fakeController points the gadget at a controller made of plain files and
// replaces the waits, so that no test sleeps. It returns the gadget and the
// waits that were asked for.
func fakeController(t *testing.T) (*UsbGadget, *[]time.Duration) {
	t.Helper()
	root := t.TempDir()
	origDwc3, origUdcClass, origDebug, origHidg, origSleep := dwc3Path, udcClassPath, usbDebugPath, hidgDevicePath, udcSleep
	t.Cleanup(func() {
		dwc3Path, udcClassPath, usbDebugPath, hidgDevicePath, udcSleep = origDwc3, origUdcClass, origDebug, origHidg, origSleep
	})
	dwc3Path = filepath.Join(root, "dwc3")
	udcClassPath = filepath.Join(root, "udc")
	usbDebugPath = filepath.Join(root, "debug")
	hidgDevicePath = filepath.Join(root, "hidg0")
	var slept []time.Duration
	udcSleep = func(d time.Duration) { slept = append(slept, d) }

	u := &UsbGadget{
		udc:              "test-udc",
		kvmGadgetPath:    filepath.Join(root, "gadget"),
		configC1Path:     filepath.Join(root, "gadget", "configs", "c.1"),
		configMap:        deepCopyConfigMap(defaultGadgetConfig),
		effectiveDevices: Devices{Keyboard: true, MassStorage: true},
		log:              defaultLogger,
	}
	for file, content := range map[string]string{
		filepath.Join(dwc3Path, "bind"):                    "",
		filepath.Join(dwc3Path, "unbind"):                  "",
		filepath.Join(udcClassPath, u.udc, "soft_connect"): "",
		filepath.Join(udcClassPath, u.udc, "state"):        USBStateNotAttached + "\n",
		dwc3RegdumpPath(u.udc):                             regdumpConnected,
		hidgDevicePath:                                     "",
		filepath.Join(u.kvmGadgetPath, "UDC"):              u.udc + "\n",
		filepath.Join(fakeLunPath(u), "file"):              "\n",
	} {
		writeFixture(t, file, content)
	}
	return u, &slept
}

func fakeLunPath(u *UsbGadget) string {
	return filepath.Join(u.kvmGadgetPath, "functions", "mass_storage.usb0", "lun.0")
}

func writeFixture(t *testing.T, file string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func readFixture(t *testing.T, file string) string {
	t.Helper()
	content, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

// The poller only learns of a controller that failed to start through this
// error, so SoftReconnect itself must make the check.
func TestSoftReconnectVerifiesPullup(t *testing.T) {
	for _, tc := range []struct {
		name    string
		regdump string
		wantErr error
	}{
		{"pull-up on", regdumpConnected, nil},
		{"pull-up still off", regdumpDisconnected, ErrPullupDown},
		{"register dump without DCTL", "DCFG = 0x00080804\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, slept := fakeController(t)
			writeFixture(t, dwc3RegdumpPath(u.udc), tc.regdump)

			if err := u.SoftReconnect(); !errors.Is(err, tc.wantErr) {
				t.Fatalf("SoftReconnect() = %v, want %v", err, tc.wantErr)
			}
			if got := readFixture(t, softConnectPath(u.udc)); got != "connect" {
				t.Errorf("soft_connect = %q, want %q", got, "connect")
			}
			if !slices.Contains(*slept, pullupSettleTime) {
				t.Errorf("waits = %v, want the settle time before the pull-up is read", *slept)
			}
		})
	}
}

func TestRebindControllerCountsBinds(t *testing.T) {
	for _, tc := range []struct {
		name        string
		hidgMissing bool
		bindFails   bool
		maxBinds    int
		want        int
		wantErr     bool
	}{
		{"healthy HID chardev", false, false, 2, 1, false},
		{"missing HID chardev binds a second time", true, false, 2, 2, false},
		{"no second bind when one is allowed", true, false, 1, 1, false},
		{"a failed bind counts", false, true, 2, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, _ := fakeController(t)
			if tc.hidgMissing {
				if err := os.Remove(hidgDevicePath); err != nil {
					t.Fatal(err)
				}
			}
			if tc.bindFails {
				// A directory cannot be written like the bind file.
				bind := filepath.Join(dwc3Path, "bind")
				if err := os.Remove(bind); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(bind, 0755); err != nil {
					t.Fatal(err)
				}
			}

			binds, err := u.rebindControllerCounted(true, tc.maxBinds)
			if binds != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("rebindControllerCounted() = (%d, %v), want (%d, error=%v)", binds, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestRebindUsbIfIdle(t *testing.T) {
	for _, tc := range []struct {
		name      string
		prepare   func(t *testing.T, u *UsbGadget)
		maxBinds  int
		wantBinds int
		wantInUse bool
	}{
		{"not attached and no medium", func(*testing.T, *UsbGadget) {}, 3, 1, false},
		{"missing HID chardev", func(t *testing.T, _ *UsbGadget) {
			if err := os.Remove(hidgDevicePath); err != nil {
				t.Fatal(err)
			}
		}, 3, 2, false},
		{"missing HID chardev with one bind left", func(t *testing.T, _ *UsbGadget) {
			if err := os.Remove(hidgDevicePath); err != nil {
				t.Fatal(err)
			}
		}, 1, 1, false},
		{"no bind left", func(*testing.T, *UsbGadget) {}, 0, 0, false},
		{"host configured the gadget", func(t *testing.T, u *UsbGadget) {
			writeFixture(t, filepath.Join(udcClassPath, u.udc, "state"), USBStateConfigured+"\n")
		}, 3, 0, true},
		{"host is enumerating", func(t *testing.T, u *UsbGadget) {
			writeFixture(t, filepath.Join(udcClassPath, u.udc, "state"), USBStateDefault+"\n")
		}, 3, 0, true},
		{"medium mounted", func(t *testing.T, u *UsbGadget) {
			writeFixture(t, filepath.Join(fakeLunPath(u), "file"), "/images/boot.iso\n")
		}, 3, 0, true},
		{"medium unreadable", func(t *testing.T, u *UsbGadget) {
			if err := os.Remove(filepath.Join(fakeLunPath(u), "file")); err != nil {
				t.Fatal(err)
			}
		}, 3, 0, true},
		{"mass storage turned off", func(t *testing.T, u *UsbGadget) {
			u.effectiveDevices.MassStorage = false
			if err := os.Remove(filepath.Join(fakeLunPath(u), "file")); err != nil {
				t.Fatal(err)
			}
		}, 3, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, _ := fakeController(t)
			tc.prepare(t, u)

			binds, err := u.RebindUsbIfIdle(tc.maxBinds)
			if binds != tc.wantBinds || errors.Is(err, ErrUSBInUse) != tc.wantInUse || (err != nil) != tc.wantInUse {
				t.Fatalf("RebindUsbIfIdle(%d) = (%d, %v), want (%d, in use=%v)", tc.maxBinds, binds, err, tc.wantBinds, tc.wantInUse)
			}
			wantUnbind := ""
			if tc.wantBinds > 0 {
				wantUnbind = u.udc
			}
			if got := readFixture(t, filepath.Join(dwc3Path, "unbind")); got != wantUnbind {
				t.Errorf("unbind = %q, want %q", got, wantUnbind)
			}
		})
	}
}

// Run with -race: the medium check reads the configuration map that a gadget
// configuration writes under configLock.
func TestMassStorageInUseTakesConfigLock(t *testing.T) {
	u, _ := fakeController(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 200 {
			u.configLock.Lock()
			u.configurePointerItem()
			u.configLock.Unlock()
		}
	}()
	for range 200 {
		if u.MassStorageInUse() {
			t.Error("MassStorageInUse() = true without a medium")
			break
		}
	}
	<-done

	writeFixture(t, filepath.Join(fakeLunPath(u), "file"), "/images/boot.iso\n")
	if !u.MassStorageInUse() {
		t.Error("MassStorageInUse() = false with a medium")
	}
}
