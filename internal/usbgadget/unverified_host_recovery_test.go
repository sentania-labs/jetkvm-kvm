package usbgadget

import (
	"testing"
	"time"
)

func TestUnverifiedHostRecovery(t *testing.T) {
	start := time.Unix(1000, 0)
	const (
		noCable = iota
		charger
		host
		unreadable
	)
	readings := map[int]USBCableReading{
		noCable:    {Known: true},
		charger:    {Known: true, Charger: true},
		host:       {Known: true, HostPresent: true},
		unreadable: {},
	}
	// The poller is simulated at one poll per second. A step sets what the
	// polls see from its second on. As in the poller, a step asks for a
	// rebind only in the "not attached" state (the default here) with USB
	// emulation on, and a permitted rebind makes one bind unless the step
	// says otherwise.
	type step struct {
		second     int
		state      string
		cable      int
		disabled   bool
		pullupDown bool
		mounted    bool
		paused     bool // no polls since the previous step
		binds      int  // binds the permitted rebind makes; -1 for none
		want       string
		wantBinds  int
		wantGaveUp bool
	}
	// Three single-bind rebinds, 5 minutes apart, and the warning.
	exhaust := func(cable int) []step {
		return []step{
			{second: 0, cable: cable, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 3},
			{second: 300, cable: cable, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 2},
			{second: 600, cable: cable, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 1},
			{second: 900, cable: cable, pullupDown: true, want: USBRebindReasonPullupDown, wantGaveUp: true},
		}
	}
	tests := []struct {
		name  string
		steps []step
	}{
		{"pull-up up and no charger never rebinds", []step{
			{second: 0},
			{second: 3600},
			{second: 7200, cable: host},
			{second: 9000, cable: unreadable},
		}},
		{"pull-up down rebinds at once, every 5 minutes, 3 times, then warns once", append(exhaust(noCable),
			step{second: 905, pullupDown: true},
			step{second: 86400, pullupDown: true},
		)},
		{"pull-up down rebinds with a data host and with an unreadable cable", []step{
			{second: 0, cable: host, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 3},
			{second: 5, cable: host, pullupDown: true},
			{second: 299, cable: host, pullupDown: true},
			{second: 300, cable: unreadable, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 2},
		}},
		{"the limit counts binds, not rebinds", []step{
			{second: 0, pullupDown: true, binds: 2, want: USBRebindReasonPullupDown, wantBinds: 3},
			{second: 300, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 1},
			{second: 600, pullupDown: true, want: USBRebindReasonPullupDown, wantGaveUp: true},
			{second: 900, pullupDown: true},
		}},
		{"a rebind that was withheld costs nothing", []step{
			{second: 0, pullupDown: true, binds: -1, want: USBRebindReasonPullupDown, wantBinds: 3},
			{second: 5, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 3},
			{second: 10, pullupDown: true},
		}},
		{"charger reading rebinds after 60 s, 3 times, then warns once", []step{
			{second: 0, cable: charger},
			{second: 59, cable: charger},
			{second: 60, cable: charger, want: USBRebindReasonCharger, wantBinds: 3},
			{second: 65, cable: charger},
			{second: 359, cable: charger},
			{second: 360, cable: charger, want: USBRebindReasonCharger, wantBinds: 2},
			{second: 660, cable: charger, want: USBRebindReasonCharger, wantBinds: 1},
			{second: 960, cable: charger, want: USBRebindReasonCharger, wantGaveUp: true},
			{second: 965, cable: charger},
			{second: 86400, cable: charger},
		}},
		{"both reasons share the limit", []step{
			{second: 0, cable: charger, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 3},
			{second: 300, cable: charger, want: USBRebindReasonCharger, wantBinds: 2},
			{second: 600, cable: charger, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 1},
			{second: 900, cable: charger, want: USBRebindReasonCharger, wantGaveUp: true},
			{second: 1200, cable: charger, pullupDown: true},
		}},
		{"configured for 60 s restores the binds", append(exhaust(noCable),
			step{second: 1000, state: USBStateConfigured},
			step{second: 1059, pullupDown: true},
			step{second: 1100, state: USBStateConfigured},
			step{second: 1160, state: USBStateConfigured},
			step{second: 1161, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 3},
		)},
		{"other states do not restore the binds", append(exhaust(noCable),
			step{second: 1000, state: USBStateDefault},
			step{second: 1100, state: "addressed"},
			step{second: 1200, state: USBStateUnknown},
			step{second: 1300, pullupDown: true},
		)},
		{"a new cable reading restores the binds once it has held for 60 s", append(exhaust(charger),
			step{second: 1000, cable: noCable, pullupDown: true},
			step{second: 1059, cable: noCable, pullupDown: true},
			step{second: 1060, cable: noCable, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 3},
		)},
		{"a cable reading that flickers restores nothing", append(exhaust(noCable),
			step{second: 1000, cable: charger, pullupDown: true},
			step{second: 1001, cable: noCable, pullupDown: true},
			step{second: 1100, cable: noCable, pullupDown: true},
			step{second: 1130, cable: host, pullupDown: true},
			step{second: 1160, cable: noCable, pullupDown: true},
			step{second: 1190, cable: host, pullupDown: true},
			step{second: 1220, cable: noCable, pullupDown: true},
			step{second: 86400, cable: noCable, pullupDown: true},
		)},
		{"a cable read that fails restores nothing", append(exhaust(noCable),
			step{second: 1000, cable: unreadable, pullupDown: true},
			step{second: 1001, cable: noCable, pullupDown: true},
			step{second: 1100, cable: unreadable, pullupDown: true},
			step{second: 1300, cable: unreadable, pullupDown: true},
			step{second: 1301, cable: noCable, pullupDown: true},
			step{second: 86400, cable: noCable, pullupDown: true},
		)},
		{"a cable read that fails restarts the 60 s of a new reading", append(exhaust(charger),
			step{second: 1000, cable: noCable, pullupDown: true},
			step{second: 1030, cable: unreadable, pullupDown: true},
			step{second: 1031, cable: noCable, pullupDown: true},
			step{second: 1060, cable: noCable, pullupDown: true},
			step{second: 1090, cable: noCable, pullupDown: true},
			step{second: 1091, cable: noCable, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 3},
		)},
		{"a restore does not shorten the 5 minutes between rebinds", []step{
			{second: 0, cable: charger, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 3},
			{second: 100, cable: noCable, pullupDown: true},
			{second: 160, cable: noCable, pullupDown: true},
			{second: 299, cable: noCable, pullupDown: true},
			{second: 300, cable: noCable, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 3},
		}},
		{"one poll without the charger reading restarts the grace period", []step{
			{second: 0, cable: charger},
			{second: 30, cable: noCable},
			{second: 31, cable: charger},
			{second: 60, cable: charger},
			{second: 90, cable: charger},
			{second: 91, cable: charger, want: USBRebindReasonCharger, wantBinds: 3},
		}},
		{"one failed cable read restarts the grace period", []step{
			{second: 0, cable: charger},
			{second: 30, cable: unreadable},
			{second: 31, cable: charger},
			{second: 90, cable: charger},
			{second: 91, cable: charger, want: USBRebindReasonCharger, wantBinds: 3},
		}},
		{"a pause in polling restarts the grace period", []step{
			{second: 0, cable: charger},
			{second: 50, cable: charger},
			{second: 70, cable: charger, paused: true},
			{second: 129, cable: charger},
			{second: 130, cable: charger, want: USBRebindReasonCharger, wantBinds: 3},
		}},
		{"leaving not attached restarts the grace period", []step{
			{second: 0, cable: charger},
			{second: 50, state: USBStateDefault, cable: charger},
			{second: 55, cable: charger},
			{second: 114, cable: charger},
			{second: 115, cable: charger, want: USBRebindReasonCharger, wantBinds: 3},
		}},
		{"nothing while USB emulation is off", []step{
			{second: 0, cable: charger},
			{second: 30, cable: charger, disabled: true},
			{second: 3600, cable: charger, pullupDown: true, disabled: true},
			{second: 3605, cable: charger},
			{second: 3664, cable: charger},
			{second: 3665, cable: charger, want: USBRebindReasonCharger, wantBinds: 3},
		}},
		{"nothing while a virtual medium is mounted", []step{
			{second: 0, cable: charger, mounted: true},
			{second: 3600, cable: charger, pullupDown: true, mounted: true},
			{second: 3605, cable: charger},
			{second: 3660, cable: charger},
			{second: 3661, cable: charger, want: USBRebindReasonCharger, wantBinds: 3},
			{second: 4000, cable: charger, pullupDown: true, mounted: true},
			{second: 4005, cable: charger, pullupDown: true, want: USBRebindReasonPullupDown, wantBinds: 2},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var recovery UnverifiedHostRecovery
			var prev step
			for i, step := range tt.steps {
				if step.state == "" {
					step.state = USBStateNotAttached
				}
				if i > 0 && !step.paused {
					for second := prev.second + 1; second < step.second; second++ {
						recovery.Observe(prev.state, !prev.disabled, readings[prev.cable], start.Add(time.Duration(second)*time.Second))
					}
				}
				prev = step
				now := start.Add(time.Duration(step.second) * time.Second)
				recovery.Observe(step.state, !step.disabled, readings[step.cable], now)
				if step.state != USBStateNotAttached || step.disabled {
					if step.want != "" || step.wantGaveUp {
						t.Fatalf("step %d: no decision is made in state %q, disabled=%v", i, step.state, step.disabled)
					}
					continue
				}
				reason, binds, gaveUp := recovery.ShouldRebind(step.pullupDown, step.mounted, now)
				if reason != step.want || binds != step.wantBinds || gaveUp != step.wantGaveUp {
					t.Fatalf("step %d (%ds): got (%q, binds=%d, gaveUp=%v), want (%q, binds=%d, gaveUp=%v)",
						i, step.second, reason, binds, gaveUp, step.want, step.wantBinds, step.wantGaveUp)
				}
				if binds > 0 {
					made := step.binds
					if made == 0 {
						made = 1
					}
					recovery.RecordBinds(max(made, 0), now)
				}
			}
		})
	}
}
