package kvm

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/usbgadget"
)

// stepTimes runs the poller for d and reports when each step ran, in seconds
// from the start.
func stepTimes(fake *fakeUSBGadget, clock *fakeUSBClock, d time.Duration, during func(elapsed time.Duration)) map[string][]int {
	start := clock.Now()
	times := map[string][]int{}
	seen := 0
	for clock.Now().Sub(start) < d {
		if during != nil {
			during(clock.Now().Sub(start))
		}
		checkUSBState()
		steps := fake.steps()
		for _, step := range steps[seen:] {
			times[step] = append(times[step], int(clock.Now().Sub(start)/time.Second))
		}
		seen = len(steps)
		clock.Sleep(500 * time.Millisecond)
	}
	return times
}

func within(got []int, want ...int) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		// A step is found at the end of its poll: after the waits of the
		// reconnect that the poll started.
		if got[i] < want[i] || got[i] > want[i]+25 {
			return false
		}
	}
	return true
}

func TestStuckGadgetGetsThreeAttemptsThroughThePoller(t *testing.T) {
	for _, state := range []string{usbgadget.USBStateDefault, "powered", "attached", "addressed"} {
		t.Run(state, func(t *testing.T) {
			fake, clock := useFakeUSB(t, state)
			times := stepTimes(fake, clock, 3*time.Hour, nil)
			// 60 s of threshold, then gaps of 1 and 5 minutes. The gaps count
			// from the end of an attempt, and a rebind waits about 20 s for
			// the keyboard.
			if !within(times["soft"], 60) || !within(times["rebind"], 120, 420+20) || len(times["reconfigure"]) != 0 {
				t.Errorf("steps at %v, want a soft reconnect at 60 s and rebinds at about 120 s and 440 s", times)
			}
		})
	}
}

func TestStuckRecoveryLeavesAnUnknownHostAlone(t *testing.T) {
	fake, clock := useFakeUSB(t, "addressed")
	fake.hostUnknown = true
	if times := stepTimes(fake, clock, 3*time.Hour, nil); len(times) != 0 {
		t.Errorf("steps at %v without a host that is known to be there", times)
	}
}

func TestStuckRecoveryLeavesAMountedMediumAlone(t *testing.T) {
	fake, clock := useFakeUSB(t, usbgadget.USBStateDefault)
	fake.mediumMounted = true
	if times := stepTimes(fake, clock, time.Hour, nil); len(times) != 0 {
		t.Fatalf("steps at %v with a virtual medium mounted", times)
	}

	// The refusals cost no attempt: the whole budget is there after the eject.
	fake.mount(false)
	times := stepTimes(fake, clock, time.Hour, nil)
	if len(times["soft"]) != 1 || len(times["rebind"]) != 2 {
		t.Errorf("steps at %v after the eject, want one soft reconnect and two rebinds", times)
	}
}

func TestStuckRecoverySharesTheRebindBudgetWithTheWatchdog(t *testing.T) {
	fake, clock := useFakeUSB(t, "addressed")
	// The soft reconnect leaves a powered host in "not attached", where the
	// sessionless watchdog takes over.
	fake.afterSoft = []fakeUSBStateChange{{100 * time.Millisecond, usbgadget.USBStateNotAttached}}

	times := stepTimes(fake, clock, 6*time.Hour, nil)
	rebinds := append(times["rebind"], times["reconfigure"]...)
	if len(rebinds) == 0 {
		t.Fatal("no rebind at all: the case does not exercise the budget")
	}
	window := int(usbgadget.USBRebindBudgetWindow / time.Second)
	for i, at := range rebinds {
		inWindow := 0
		for _, other := range rebinds[i:] {
			if other-at < window {
				inWindow++
			}
		}
		if inWindow > usbgadget.USBRebindBudget {
			t.Fatalf("%d rebinds in the hour from %d s, want at most %d", inWindow, at, usbgadget.USBRebindBudget)
		}
	}
}

func TestFlappingPortDoesNotRearmTheStuckRecovery(t *testing.T) {
	fake, clock := useFakeUSB(t, usbgadget.USBStateDefault)
	// The port loses power for 20 s every 5 minutes. The host never gets to
	// a session.
	flap := func(elapsed time.Duration) {
		away := elapsed%(5*time.Minute) >= 5*time.Minute-20*time.Second
		fake.setHost(!away)
	}
	times := stepTimes(fake, clock, 6*time.Hour, flap)
	if got := len(times["soft"]) + len(times["rebind"]); got != usbgadget.USBStuckAttempts {
		t.Errorf("%d reconnects at %v, want the %d of one budget", got, times, usbgadget.USBStuckAttempts)
	}
}

func TestSessionThatLastsRearmsTheStuckRecovery(t *testing.T) {
	fake, clock := useFakeUSB(t, usbgadget.USBStateDefault)
	// Each soft reconnect brings a session, and the host drops it again
	// after the given time.
	for _, tc := range []struct {
		session time.Duration
		want    string
	}{
		{30 * time.Second, "soft"},
		{30 * time.Second, "rebind"},
		{90 * time.Second, "rebind"},
		{30 * time.Second, "soft"},
	} {
		before := len(fake.steps())
		fake.setState(usbgadget.USBStateDefault)
		fake.afterSoft = []fakeUSBStateChange{{time.Second, usbgadget.USBStateConfigured}}
		fake.afterRebind = fake.afterSoft
		for len(fake.steps()) == before {
			checkUSBState()
			clock.Sleep(500 * time.Millisecond)
			if len(fake.steps()) == before && clock.Now().Sub(time.Unix(1_000_000, 0)) > 12*time.Hour {
				t.Fatalf("no %s after a session of %s", tc.want, tc.session)
			}
		}
		if got := fake.steps()[before]; got != tc.want {
			t.Fatalf("got a %s, want a %s", got, tc.want)
		}
		pollUSB(clock, tc.session)
	}
}

func TestDeliberateChangeAlwaysGetsItsGracePeriod(t *testing.T) {
	fake, clock := useFakeUSB(t, usbgadget.USBStateDefault)
	pollUSB(clock, 50*time.Second)

	// A USB configuration change, as updateUsbGadgetOnly notes it. The host
	// then moves on to "addressed": the keyboard opens, which clears the
	// timer of the other recovery paths.
	setUSBRecoveryTimer(clock.Now())
	pollUSB(clock, 2*time.Second)
	fake.setState("addressed")

	times := stepTimes(fake, clock, 2*time.Minute, nil)
	if len(times["soft"]) == 0 {
		t.Fatal("no reconnect at all after the grace period")
	}
	// stepTimes started 2 s after the change.
	if at := times["soft"][0] + 2; at < int(usbgadget.USBStuckThreshold/time.Second) {
		t.Errorf("reconnect %d s after a deliberate change, want the full %s", at, usbgadget.USBStuckThreshold)
	}
}

func TestPollerKeepsReportingWhileTheStuckRecoveryWaits(t *testing.T) {
	fake, clock := useFakeUSB(t, usbgadget.USBStateDefault)
	// A failed soft reconnect makes the first attempt a rebind, which then
	// waits for the keyboard.
	fake.softErr = errors.New("no soft_connect")
	pollUSB(clock, usbgadget.USBStuckThreshold)

	// The reconnect runs as in the app, off the loop, and its first wait
	// does not end until the test lets it.
	waiting, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	first := true
	usbSleep = func(d time.Duration) {
		if first {
			first = false
			close(waiting)
			<-release
		}
		clock.Sleep(d)
	}
	usbGo = func(run func()) {
		go func() {
			defer close(done)
			run()
		}()
	}

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		checkUSBState()
		<-waiting
		// The host goes away while the reconnect still waits.
		fake.setState(usbgadget.USBStateNotAttached)
		checkUSBState()
	}()
	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("the poller waited for the reconnect")
	}

	usbStateLock.Lock()
	published := usbState
	usbStateLock.Unlock()
	close(release)
	<-done
	if published != usbgadget.USBStateNotAttached {
		t.Errorf("published state = %q during the reconnect, want %q", published, usbgadget.USBStateNotAttached)
	}
	if got, want := fake.steps(), []string{"soft", "rebind"}; !slices.Equal(got, want) {
		t.Errorf("steps = %v, want %v: the watchdog acted during the reconnect", got, want)
	}
}

func TestStuckRecoveryDoesNotCountARefusedStep(t *testing.T) {
	fake, clock := useFakeUSB(t, usbgadget.USBStateDefault)
	fake.softErr = errors.New("no soft_connect")
	usbRebindBudget.Record(clock.Now(), usbgadget.USBRebindBudget)

	// The soft reconnect fails and no rebind is left: one attempt is spent,
	// and the next ones wait for the budget.
	times := stepTimes(fake, clock, 59*time.Minute, nil)
	if len(times["rebind"]) != 0 {
		t.Fatalf("rebinds at %v with the budget used up", times["rebind"])
	}
	times = stepTimes(fake, clock, 2*time.Hour, nil)
	if len(times["rebind"]) != usbgadget.USBStuckAttempts-1 {
		t.Errorf("%d rebinds after the budget freed, want %d", len(times["rebind"]), usbgadget.USBStuckAttempts-1)
	}
}
