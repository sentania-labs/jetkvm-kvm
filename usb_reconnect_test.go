package kvm

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/usbgadget"
)

// A host that enumerates the gadget after a reconnect.
var hostEnumerates = []fakeUSBStateChange{
	{60 * time.Millisecond, usbgadget.USBStateDefault},
	{120 * time.Millisecond, "addressed"},
	{400 * time.Millisecond, usbgadget.USBStateConfigured},
}

func usbReconnectReason(err error) string {
	var apiErr *apiError
	if errors.As(err, &apiErr) && apiErr.Code == apiErrUSBReconnect {
		return apiErr.Data
	}
	return ""
}

func TestReconnectUsb(t *testing.T) {
	rebindFailed := errors.New("bind refused")
	for _, tc := range []struct {
		name       string
		state      string
		setup      func(fake *fakeUSBGadget)
		duringWait func()
		want       []string
		wantReason string
		wantErr    error
	}{
		{
			name:  "a host that takes the soft reconnect gets no rebind",
			state: "addressed",
			setup: func(fake *fakeUSBGadget) { fake.afterSoft = hostEnumerates },
			want:  []string{"soft"},
		},
		{
			name:  "a session that the host sets up again counts",
			state: usbgadget.USBStateConfigured,
			setup: func(fake *fakeUSBGadget) { fake.afterSoft = hostEnumerates },
			want:  []string{"soft"},
		},
		{
			// The state file keeps "configured" across a pull-up cycle that
			// the host does not answer.
			name:  "a configured state left from the old session is not a session",
			state: usbgadget.USBStateConfigured,
			setup: func(fake *fakeUSBGadget) { fake.afterRebind = hostEnumerates },
			want:  []string{"soft", "rebind"},
		},
		{
			name:       "a configured state left over after the rebind too is a failure",
			state:      usbgadget.USBStateConfigured,
			want:       []string{"soft", "rebind"},
			wantReason: usbReconnectNotEnumerated,
		},
		{
			name:  "a host that ignores the soft reconnect gets a rebind",
			state: usbgadget.USBStateDefault,
			setup: func(fake *fakeUSBGadget) { fake.afterRebind = hostEnumerates },
			want:  []string{"soft", "rebind"},
		},
		{
			name:  "a failed soft reconnect goes straight to the rebind",
			state: usbgadget.USBStateNotAttached,
			setup: func(fake *fakeUSBGadget) {
				fake.softErr = errors.New("no soft_connect")
				fake.afterRebind = hostEnumerates
			},
			want: []string{"soft", "rebind"},
		},
		{
			name:    "a failed rebind is reported",
			state:   usbgadget.USBStateDefault,
			setup:   func(fake *fakeUSBGadget) { fake.rebindErr = rebindFailed },
			want:    []string{"soft", "rebind"},
			wantErr: rebindFailed,
		},
		{
			name:       "a host that never configures the gadget is reported",
			state:      usbgadget.USBStateDefault,
			setup:      func(fake *fakeUSBGadget) { fake.afterRebind = []fakeUSBStateChange{{time.Second, "addressed"}} },
			want:       []string{"soft", "rebind"},
			wantReason: usbReconnectNotEnumerated,
		},
		{
			name:       "USB emulation off refuses",
			state:      usbgadget.USBStateNotAttached,
			setup:      func(*fakeUSBGadget) { setUSBEmulationDesired(false) },
			wantReason: usbReconnectEmulationOff,
		},
		{
			name:       "mounted virtual media refuses",
			state:      usbgadget.USBStateConfigured,
			setup:      func(fake *fakeUSBGadget) { fake.mediumMounted = true },
			wantReason: usbReconnectMediumMounted,
		},
		{
			name:       "mounted virtual media refuses without a session too",
			state:      usbgadget.USBStateDefault,
			setup:      func(fake *fakeUSBGadget) { fake.mediumMounted = true },
			wantReason: usbReconnectMediumMounted,
		},
		{
			name:  "a medium mounted during the wait prevents the rebind",
			state: usbgadget.USBStateDefault,
			setup: func(fake *fakeUSBGadget) {
				fake.beforeStep = func(step string) {
					if step == "rebind" {
						fake.mu.Lock()
						fake.mediumMounted = true
						fake.mu.Unlock()
					}
				}
			},
			want:       []string{"soft"},
			wantReason: usbReconnectMediumMounted,
		},
		{
			// The disable request has finished unbinding by the time the
			// rebind is due: it must not bind the controller again.
			name:  "USB emulation turned off during the wait prevents the rebind",
			state: usbgadget.USBStateDefault,
			setup: func(fake *fakeUSBGadget) {
				fake.afterSoft = []fakeUSBStateChange{{time.Second, usbgadget.USBStateNotAttached}}
			},
			duringWait: func() { setUSBEmulationDesired(false) },
			want:       []string{"soft"},
			wantReason: usbReconnectEmulationOff,
		},
		{
			name:  "a host that enumerates as the wait ends keeps its session",
			state: usbgadget.USBStateDefault,
			setup: func(fake *fakeUSBGadget) {
				fake.beforeStep = func(step string) {
					if step == "rebind" {
						fake.setState(usbgadget.USBStateConfigured)
					}
				}
			},
			want: []string{"soft"},
		},
		{
			name:  "no rebind budget left is reported",
			state: usbgadget.USBStateDefault,
			setup: func(fake *fakeUSBGadget) {
				usbRebindBudget.Record(fake.clock.Now(), usbgadget.USBRebindBudget)
			},
			want:       []string{"soft"},
			wantReason: usbReconnectRebindLimit,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, _ := useFakeUSB(t, tc.state)
			if tc.setup != nil {
				tc.setup(fake)
			}
			if tc.duringWait != nil {
				sleep := usbSleep
				usbSleep = func(d time.Duration) {
					sleep(d)
					tc.duringWait()
				}
			}
			err := reconnectUsb(context.Background(), usbReconnectTimeout)
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Errorf("err = %v, want %v", err, tc.wantErr)
				}
			case tc.wantReason != "":
				if got := usbReconnectReason(err); got != tc.wantReason {
					t.Errorf("err = %v (reason %q), want reason %q", err, got, tc.wantReason)
				}
			case err != nil:
				t.Errorf("err = %v", err)
			}
			if got := fake.steps(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("steps = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReconnectUsbStopsBeforeTheRebindAtShutdown(t *testing.T) {
	fake, _ := useFakeUSB(t, usbgadget.USBStateDefault)
	ctx, shutDown := context.WithCancel(context.Background())
	fake.onSoftDone = shutDown

	err := reconnectUsb(ctx, usbReconnectTimeout)
	if got := usbReconnectReason(err); got != usbReconnectShuttingDown {
		t.Errorf("err = %v, want reason %q", err, usbReconnectShuttingDown)
	}
	if got, want := fake.steps(), []string{"soft"}; !reflect.DeepEqual(got, want) {
		t.Errorf("steps = %v, want %v", got, want)
	}
}

func TestReconnectUsbCooldownIsSharedByAllCallers(t *testing.T) {
	fake, clock := useFakeUSB(t, usbgadget.USBStateDefault)
	fake.afterSoft = hostEnumerates

	if err := reconnectUsb(context.Background(), usbReconnectTimeout); err != nil {
		t.Fatal(err)
	}
	finished := clock.Now()

	fake.setState(usbgadget.USBStateDefault)
	for _, wait := range []time.Duration{0, usbReconnectCooldown - time.Second} {
		clock.Sleep(finished.Add(wait).Sub(clock.Now()))
		err := reconnectUsb(context.Background(), usbReconnectTimeout)
		if got := usbReconnectReason(err); got != usbReconnectCooldownLeft {
			t.Fatalf("%s after a reconnect: err = %v, want reason %q", wait, err, usbReconnectCooldownLeft)
		}
	}
	if got := fake.count("soft"); got != 1 {
		t.Fatalf("%d soft reconnects during the cooldown, want the first one only", got)
	}

	clock.Sleep(time.Second)
	if err := reconnectUsb(context.Background(), usbReconnectTimeout); err != nil {
		t.Fatalf("after the cooldown: %v", err)
	}

	// A failed reconnect took the gadget off the bus as well.
	fake.afterSoft, fake.afterRebind = nil, nil
	clock.Sleep(usbReconnectCooldown)
	if got := usbReconnectReason(reconnectUsb(context.Background(), usbReconnectTimeout)); got != usbReconnectNotEnumerated {
		t.Fatalf("reason = %q, want %q", got, usbReconnectNotEnumerated)
	}
	if got := usbReconnectReason(reconnectUsb(context.Background(), usbReconnectTimeout)); got != usbReconnectCooldownLeft {
		t.Fatalf("after a failed reconnect: reason = %q, want %q", got, usbReconnectCooldownLeft)
	}
}

func TestRefusedReconnectStartsNoCooldown(t *testing.T) {
	fake, _ := useFakeUSB(t, usbgadget.USBStateDefault)
	fake.mediumMounted = true
	if got := usbReconnectReason(reconnectUsb(context.Background(), usbReconnectTimeout)); got != usbReconnectMediumMounted {
		t.Fatalf("reason = %q, want %q", got, usbReconnectMediumMounted)
	}

	fake.mediumMounted = false
	fake.afterSoft = hostEnumerates
	if err := reconnectUsb(context.Background(), usbReconnectTimeout); err != nil {
		t.Fatalf("after the unmount: %v", err)
	}
}

func TestReconnectUsbAndRecoveryNeverOverlap(t *testing.T) {
	fake, clock := useFakeUSB(t, usbgadget.USBStateNotAttached)

	// A recovery that the poller has admitted holds the gate.
	usbRecoveryGate.Lock()
	err := reconnectUsb(context.Background(), usbReconnectTimeout)
	usbRecoveryGate.Unlock()
	if got := usbReconnectReason(err); got != usbReconnectBusy {
		t.Fatalf("err = %v, want reason %q", err, usbReconnectBusy)
	}
	if steps := fake.steps(); len(steps) != 0 {
		t.Fatalf("the refused reconnect ran %v", steps)
	}

	// The poller runs through the whole reconnect, and after it. It must
	// leave the states the reconnect passes through alone, and give the host
	// the watchdog interval after the reconnect has finished.
	polls := 0
	sleep := usbSleep
	usbSleep = func(d time.Duration) {
		sleep(d)
		polls++
		checkUSBState()
	}
	fake.afterRebind = hostEnumerates
	if err := reconnectUsb(context.Background(), usbReconnectTimeout); err != nil {
		t.Fatal(err)
	}
	usbSleep = sleep
	fake.setState(usbgadget.USBStateNotAttached)
	pollUSB(clock, usbgadget.USBRecoveryRetryInterval-time.Second)

	if polls == 0 {
		t.Fatal("the poller never ran during the reconnect")
	}
	if got, want := fake.steps(), []string{"soft", "rebind"}; !reflect.DeepEqual(got, want) {
		t.Errorf("steps = %v, want %v: a recovery ran during or right after the reconnect", got, want)
	}
}

func TestReconnectUsbRPC(t *testing.T) {
	handler, ok := rpcHandlers["reconnectUsb"]
	if !ok {
		t.Fatal("reconnectUsb is not registered")
	}
	if handler.role() != APIRoleControl {
		t.Errorf("role = %q, want %q", handler.role(), APIRoleControl)
	}

	previous := gadget
	t.Cleanup(func() { gadget = previous })
	gadget = nil
	if err := rpcReconnectUsb(); err == nil {
		t.Error("a reconnect without a gadget reported success")
	}
}

func TestRPCErrorBodyKeepsNamedReasons(t *testing.T) {
	body := rpcErrorBody(usbReconnectRefusal(errUSBMediumMounted))
	if body["code"] != apiErrUSBReconnect || body["data"] != usbReconnectMediumMounted {
		t.Errorf("body = %v, want code %d and data %q", body, apiErrUSBReconnect, usbReconnectMediumMounted)
	}

	body = rpcErrorBody(errors.New("bind refused"))
	if body["code"] != -32603 || body["data"] != "bind refused" {
		t.Errorf("body = %v, want the generic error with the text in data", body)
	}
}

func TestUsbEmulationSettingFollowsTheRequest(t *testing.T) {
	useFakeUSB(t, usbgadget.USBStateNotAttached)
	if !rpcGetUsbEmulationSetting() {
		t.Error("setting = off, want on")
	}
	setUSBEmulationDesired(false)
	if rpcGetUsbEmulationSetting() {
		t.Error("setting = on after it was turned off")
	}
}
