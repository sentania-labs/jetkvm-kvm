package usbgadget

import (
	"testing"
	"time"
)

func TestStuckRecovery(t *testing.T) {
	const (
		none   = StuckRecoveryNone
		soft   = StuckRecoverySoftReconnect
		rebind = StuckRecoveryRebind
		giveUp = StuckRecoveryGiveUp
	)
	start := time.Unix(1000, 0)
	type observation struct {
		second          int
		state           string
		want            StuckRecoveryAction
		disabled        bool
		absent          bool
		unknown         bool
		lastDisturbance int
		// refused: the step did not run, so the caller reports no attempt.
		refused bool
	}
	tests := []struct {
		name  string
		steps []observation
	}{
		{"threshold, then a soft reconnect", []observation{
			{second: 0, state: USBStateDefault},
			{second: 59, state: USBStateDefault},
			{second: 60, state: USBStateDefault, want: soft},
			{second: 61, state: USBStateDefault},
		}},
		{"powered counts as stuck", []observation{
			{second: 0, state: "powered"},
			{second: 60, state: "powered", want: soft},
		}},
		{"attached counts as stuck", []observation{
			{second: 0, state: "attached"},
			{second: 60, state: "attached", want: soft},
		}},
		{"addressed counts as stuck", []observation{
			{second: 0, state: "addressed"},
			{second: 60, state: "addressed", want: soft},
		}},
		{"moving between stuck states is no break", []observation{
			{second: 0, state: USBStateDefault},
			{second: 20, state: "addressed"},
			{second: 40, state: USBStateDefault},
			{second: 59, state: "powered"},
			{second: 60, state: "addressed", want: soft},
		}},
		{"three attempts with growing gaps, then one give-up", []observation{
			{second: 0, state: "addressed"},
			{second: 60, state: "addressed", want: soft},
			{second: 119, state: "addressed"},
			{second: 120, state: "addressed", want: rebind},
			{second: 419, state: "addressed"},
			{second: 420, state: "addressed", want: rebind},
			{second: 2219, state: "addressed"},
			{second: 2220, state: "addressed", want: giveUp},
			{second: 2221, state: "addressed"},
			{second: 90000, state: "addressed"},
		}},
		{"a step that was refused costs no attempt", []observation{
			{second: 0, state: USBStateDefault},
			{second: 60, state: USBStateDefault, want: soft, refused: true},
			{second: 61, state: USBStateDefault, want: soft},
			{second: 121, state: USBStateDefault, want: rebind, refused: true},
			{second: 122, state: USBStateDefault, want: rebind},
		}},
		{"transient reconnect states do not rearm", []observation{
			{second: 0, state: USBStateDefault},
			{second: 60, state: USBStateDefault, want: soft},
			{second: 61, state: USBStateNotAttached},
			{second: 62, state: USBStateUnknown},
			{second: 63, state: USBStateDefault},
			{second: 122, state: USBStateDefault},
			{second: 123, state: USBStateDefault, want: rebind},
		}},
		{"suspend between attempts does not rearm", []observation{
			{second: 0, state: USBStateDefault},
			{second: 60, state: USBStateDefault, want: soft},
			{second: 61, state: "suspended"},
			{second: 200, state: USBStateDefault},
			{second: 260, state: USBStateDefault, want: rebind},
		}},
		{"a session that lasts 60 s rearms", []observation{
			{second: 0, state: USBStateDefault},
			{second: 60, state: USBStateDefault, want: soft},
			{second: 61, state: USBStateConfigured},
			{second: 121, state: USBStateConfigured},
			{second: 130, state: USBStateDefault},
			{second: 189, state: USBStateDefault},
			{second: 190, state: USBStateDefault, want: soft},
		}},
		{"a session that does not last leaves the attempts spent", []observation{
			{second: 0, state: USBStateDefault},
			{second: 60, state: USBStateDefault, want: soft},
			{second: 61, state: USBStateConfigured},
			{second: 120, state: USBStateConfigured},
			{second: 121, state: USBStateDefault},
			{second: 181, state: USBStateDefault, want: rebind},
			{second: 182, state: USBStateConfigured},
			{second: 190, state: USBStateDefault},
			{second: 200, state: USBStateConfigured},
			{second: 259, state: USBStateConfigured},
			{second: 260, state: USBStateDefault},
			{second: 481, state: USBStateDefault, want: rebind},
			{second: 2281, state: USBStateDefault, want: giveUp},
		}},
		{"two short sessions do not add up to a long one", []observation{
			{second: 0, state: USBStateDefault},
			{second: 60, state: USBStateDefault, want: soft},
			{second: 61, state: USBStateConfigured},
			{second: 100, state: USBStateConfigured},
			{second: 101, state: "addressed"},
			{second: 102, state: USBStateConfigured},
			{second: 140, state: USBStateConfigured},
			{second: 141, state: USBStateDefault},
			{second: 201, state: USBStateDefault, want: rebind},
		}},
		{"host power away for 60 s rearms", []observation{
			{second: 0, state: USBStateDefault},
			{second: 60, state: USBStateDefault, want: soft},
			{second: 61, state: USBStateNotAttached, absent: true},
			{second: 121, state: USBStateNotAttached, absent: true},
			{second: 130, state: USBStateDefault},
			{second: 190, state: USBStateDefault, want: soft},
		}},
		{"a port that loses power for a moment leaves the attempts spent", []observation{
			{second: 0, state: USBStateDefault},
			{second: 60, state: USBStateDefault, want: soft},
			{second: 61, state: USBStateDefault, absent: true},
			{second: 70, state: USBStateDefault},
			{second: 130, state: USBStateDefault, want: rebind},
			{second: 131, state: USBStateNotAttached, absent: true},
			{second: 190, state: USBStateNotAttached, absent: true},
			{second: 191, state: USBStateDefault},
			{second: 430, state: USBStateDefault, want: rebind},
			{second: 431, state: USBStateNotAttached, absent: true},
			{second: 440, state: USBStateDefault},
			{second: 2230, state: USBStateDefault, want: giveUp},
			{second: 9000, state: USBStateDefault},
		}},
		{"a session that lasts rearms after giving up", []observation{
			{second: 0, state: USBStateDefault},
			{second: 60, state: USBStateDefault, want: soft},
			{second: 120, state: USBStateDefault, want: rebind},
			{second: 420, state: USBStateDefault, want: rebind},
			{second: 2220, state: USBStateDefault, want: giveUp},
			{second: 3000, state: USBStateConfigured},
			{second: 3060, state: USBStateConfigured},
			{second: 3070, state: USBStateDefault},
			{second: 3130, state: USBStateDefault, want: soft},
		}},
		{"master switch alone does not rearm", []observation{
			{second: 0, state: USBStateDefault},
			{second: 60, state: USBStateDefault, want: soft},
			{second: 61, state: USBStateNotAttached, disabled: true},
			{second: 62, state: USBStateDefault},
			{second: 122, state: USBStateDefault, want: rebind},
			{second: 422, state: USBStateDefault, want: rebind},
			{second: 2222, state: USBStateDefault, want: giveUp},
			{second: 2223, state: USBStateNotAttached, disabled: true},
			{second: 2224, state: USBStateDefault},
			{second: 9000, state: USBStateDefault},
		}},
		{"guards require a fresh threshold", []observation{
			{second: 0, state: USBStateDefault},
			{second: 60, state: USBStateDefault, disabled: true},
			{second: 120, state: USBStateDefault, absent: true},
			{second: 121, state: USBStateDefault, unknown: true},
			{second: 180, state: "suspended"},
			{second: 240, state: USBStateNotAttached},
			{second: 300, state: USBStateDefault},
			{second: 359, state: USBStateDefault},
			{second: 360, state: USBStateDefault, want: soft},
		}},
		{"unknown host presence gets no action", []observation{
			{second: 0, state: "addressed", unknown: true},
			{second: 60, state: "addressed", unknown: true},
			{second: 120, state: "addressed", unknown: true},
			{second: 90000, state: "addressed", unknown: true},
		}},
		{"unknown host presence does not rearm", []observation{
			{second: 0, state: USBStateDefault},
			{second: 60, state: USBStateDefault, want: soft},
			{second: 61, state: USBStateDefault, unknown: true},
			{second: 200, state: USBStateDefault, unknown: true},
			{second: 201, state: USBStateDefault},
			{second: 261, state: USBStateDefault, want: rebind},
		}},
		{"a recent disturbance delays the attempt", []observation{
			{second: 0, state: USBStateDefault},
			{second: 60, state: USBStateDefault, lastDisturbance: 30},
			{second: 89, state: USBStateDefault, lastDisturbance: 30},
			{second: 90, state: USBStateDefault, lastDisturbance: 30, want: soft},
		}},
		{"states outside the rule are left alone", []observation{
			{second: 0, state: "suspended"},
			{second: 600, state: "suspended"},
			{second: 601, state: USBStateNotAttached},
			{second: 1200, state: USBStateNotAttached},
			{second: 1201, state: USBStateConfigured},
			{second: 9000, state: USBStateConfigured},
		}},
		{"normal enumeration needs no recovery", []observation{
			{second: 0, state: "powered"},
			{second: 5, state: USBStateDefault},
			{second: 10, state: "addressed"},
			{second: 20, state: USBStateConfigured},
			{second: 400, state: "suspended"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var recovery StuckRecovery
			for i, step := range tt.steps {
				var lastDisturbance time.Time
				if step.lastDisturbance != 0 {
					lastDisturbance = start.Add(time.Duration(step.lastDisturbance) * time.Second)
				}
				now := start.Add(time.Duration(step.second) * time.Second)
				recovery.Observe(step.state, !step.disabled, !step.absent && !step.unknown, !step.unknown, now)
				got := recovery.Next(lastDisturbance, now)
				if got != step.want {
					t.Fatalf("step %d (%s at %ds): got %v, want %v", i, step.state, step.second, got, step.want)
				}
				if (got == soft || got == rebind) && !step.refused {
					recovery.Attempted(now)
				}
			}
		})
	}
}

func TestStuckRecoveryCountsAttempts(t *testing.T) {
	start := time.Unix(1000, 0)
	var recovery StuckRecovery
	at := func(second int) time.Time { return start.Add(time.Duration(second) * time.Second) }
	for i, second := range []int{0, 60, 120, 420, 2220} {
		recovery.Observe("addressed", true, true, true, at(second))
		if action := recovery.Next(time.Time{}, at(second)); action == StuckRecoverySoftReconnect || action == StuckRecoveryRebind {
			recovery.Attempted(at(second))
		}
		if want := min(i, USBStuckAttempts); recovery.Attempts() != want {
			t.Fatalf("at %ds: %d attempts, want %d", second, recovery.Attempts(), want)
		}
	}
	recovery.Observe(USBStateConfigured, true, true, true, at(3000))
	if recovery.Attempts() != USBStuckAttempts {
		t.Fatalf("%d attempts after one look at a session, want %d", recovery.Attempts(), USBStuckAttempts)
	}
	recovery.Observe(USBStateConfigured, true, true, true, at(3060))
	if recovery.Attempts() != 0 {
		t.Fatalf("%d attempts after a session that lasted, want 0", recovery.Attempts())
	}
}
