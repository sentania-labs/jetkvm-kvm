package usbgadget

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRebindControllerCountsEveryRebind(t *testing.T) {
	refused := errors.New("refused")
	for _, tc := range []struct {
		name         string
		unbindErr    error
		bindErrs     []error
		healthy      bool
		ignoreUnbind bool
		want         int
		wantErr      bool
	}{
		{name: "a healthy chardev needs one rebind", healthy: true, want: 1},
		{name: "a broken chardev costs a second rebind", want: 2},
		{name: "a controller that was not bound is still bound once", unbindErr: refused, ignoreUnbind: true, healthy: true, want: 1},
		{name: "a refused unbind rebinds nothing", unbindErr: refused, wantErr: true},
		{name: "a refused bind was still a rebind", bindErrs: []error{refused}, want: 1, wantErr: true},
		{name: "a refused second bind was still two rebinds", bindErrs: []error{nil, refused}, want: 2, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binds := 0
			bind := func() error {
				binds++
				if binds <= len(tc.bindErrs) {
					return tc.bindErrs[binds-1]
				}
				return nil
			}
			got, err := rebindControllerWith(
				func() error { return tc.unbindErr }, bind,
				func() bool { return tc.healthy }, func() {}, tc.ignoreUnbind,
			)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Errorf("rebinds = %d, err = %v; want %d, error %v", got, err, tc.want, tc.wantErr)
			}
			if got != binds {
				t.Errorf("counted %d rebinds for %d binds", got, binds)
			}
		})
	}
}

func TestRebindBudget(t *testing.T) {
	start := time.Unix(1000, 0)
	var budget RebindBudget
	for i := range USBRebindBudget {
		now := start.Add(time.Duration(i) * time.Minute)
		if !budget.Allow(now) {
			t.Fatalf("rebind %d refused", i+1)
		}
		budget.Record(now, 1)
	}

	last := start.Add(time.Duration(USBRebindBudget-1) * time.Minute)
	if budget.Allow(last) {
		t.Fatalf("rebind %d allowed inside the window", USBRebindBudget+1)
	}
	if budget.Allow(start.Add(USBRebindBudgetWindow - time.Second)) {
		t.Fatal("a rebind was allowed before the oldest one left the window")
	}
	freed := start.Add(USBRebindBudgetWindow)
	if !budget.Allow(freed) {
		t.Fatal("no rebind allowed after the oldest one left the window")
	}

	// One call that rebound twice takes two places.
	budget.Record(freed, 2)
	if budget.Allow(start.Add(USBRebindBudgetWindow + time.Minute)) {
		t.Fatal("a double rebind was counted once")
	}
}

func TestMediumMounted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		image string
		err   error
		want  bool
	}{
		{name: "an image is mounted", image: "/userdata/jetkvm/images/boot.iso", want: true},
		{name: "an empty drive", want: false},
		{name: "no mass storage function", err: &fs.PathError{Op: "open", Err: fs.ErrNotExist}, want: false},
		{name: "a drive that cannot be read counts as mounted", err: &fs.PathError{Op: "read", Err: errors.New("input/output error")}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mediumMounted(tc.image, tc.err); got != tc.want {
				t.Errorf("mounted = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRecoveryStepsDecideOnTheViewUnderTheirLock(t *testing.T) {
	u := newUsbGadget("test", defaultGadgetConfig, nil, nil, nil)
	u.kvmGadgetPath = t.TempDir()
	lun := filepath.Join(u.kvmGadgetPath, "functions", "mass_storage.usb0", "lun.0")

	refused := errors.New("refused")
	var view RecoveryView
	refuse := func(v RecoveryView) error {
		// A step that could run now would deadlock on the lock that covers
		// the decision.
		if u.configLock.TryLock() {
			u.configLock.Unlock()
			t.Error("the view was read without the configuration lock")
		}
		view = v
		return refused
	}

	if err := u.SoftReconnectIf(refuse); !errors.Is(err, refused) {
		t.Errorf("soft reconnect: err = %v, want the refusal", err)
	}
	if view.MediumMounted {
		t.Error("no LUN, but a medium counts as mounted")
	}
	if view.State != USBStateNotAttached {
		t.Errorf("state = %q, want %q", view.State, USBStateNotAttached)
	}

	// A directory in place of the LUN file cannot be read as an image.
	if err := os.MkdirAll(filepath.Join(lun, "file"), 0o755); err != nil {
		t.Fatal(err)
	}
	if rebinds, err := u.RebindUsbIf(refuse); !errors.Is(err, refused) || rebinds != 0 {
		t.Errorf("rebind: %d rebinds, err = %v; want none and the refusal", rebinds, err)
	}
	if !view.MediumMounted {
		t.Error("a LUN that cannot be read does not count as mounted")
	}

	if err := os.Remove(filepath.Join(lun, "file")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lun, "file"), []byte("/userdata/jetkvm/images/boot.iso\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rebinds, err := u.UpdateGadgetConfigIf(refuse); !errors.Is(err, refused) || rebinds != 0 {
		t.Errorf("reconfigure: %d rebinds, err = %v; want none and the refusal", rebinds, err)
	}
	if !view.MediumMounted {
		t.Error("a mounted image does not count as mounted")
	}
}
