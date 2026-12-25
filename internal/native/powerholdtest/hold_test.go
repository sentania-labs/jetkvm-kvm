//go:build cgo

package powerholdtest

import (
	"math"
	"testing"
)

// sends presses the button at start and keeps it down for held milliseconds,
// with an event each 30 ms as the display sends them, and counts the sends.
func sends(h *hold, powerOn bool, start, held uint32) int {
	n := 0
	h.step(pressed, powerOn, true, start)
	for at := uint32(0); at <= held; at += 30 {
		if got, _ := h.step(pressing, powerOn, true, start+at); got == send {
			n++
		}
	}
	return n
}

func TestAFullHoldSendsItsCommandOnce(t *testing.T) {
	for _, powerOn := range []bool{false, true} {
		h := &hold{}
		if n := sends(h, powerOn, 1000, 3*holdMs); n != 1 {
			t.Fatalf("power on %v: %d sends, want 1", powerOn, n)
		}
		if h.command() != powerOn {
			t.Fatalf("command is power on %v, want %v", h.command(), powerOn)
		}
		if got, _ := h.step(ended, powerOn, true, 20000); got != nothing {
			t.Fatalf("release after the send: %v, want nothing", got)
		}
		if n := sends(h, powerOn, 30000, holdMs+30); n != 1 {
			t.Fatalf("the next hold: %d sends, want 1", n)
		}
	}
}

func TestAShortTapSendsNothing(t *testing.T) {
	h := &hold{}
	h.step(pressed, false, true, 100)
	if got, _ := h.step(ended, false, true, 180); got != reset {
		t.Fatalf("release: %v, want reset", got)
	}
	// Nothing counts on after the finger left.
	if got, _ := h.step(pressing, false, true, 100+2*holdMs); got != nothing {
		t.Fatalf("after the release: %v, want nothing", got)
	}
}

func TestAnAbandonedHoldSendsNothingAndDoesNotCarryOver(t *testing.T) {
	h := &hold{}
	if n := sends(h, false, 0, holdMs-60); n != 0 {
		t.Fatalf("%d sends before the hold time", n)
	}
	h.step(ended, false, true, holdMs-30)
	if n := sends(h, false, holdMs, holdMs-60); n != 0 {
		t.Fatalf("%d sends: the time of the first hold counted", n)
	}
}

func TestAHoldIsGivenUpWhenTheTextOrThePageChanges(t *testing.T) {
	for name, change := range map[string]struct{ powerOn, pageUp bool }{
		"text": {powerOn: true, pageUp: true},
		"page": {powerOn: false, pageUp: false},
	} {
		h := &hold{}
		h.step(pressed, false, true, 0)
		if got, _ := h.step(pressing, change.powerOn, change.pageUp, 2000); got != reset {
			t.Fatalf("%s: %v, want reset", name, got)
		}
		// Back as before: this press stays given up.
		if got, _ := h.step(pressing, false, true, holdMs+1000); got != nothing {
			t.Fatalf("%s: %v after the change went back, want nothing", name, got)
		}
	}
}

func TestAPressOnAPageThatIsNotUpSendsNothing(t *testing.T) {
	h := &hold{}
	h.step(pressed, false, false, 0)
	if got, _ := h.step(pressing, false, true, holdMs); got != nothing {
		t.Fatalf("%v, want nothing", got)
	}
}

func TestTheCountdownIsTheRebootPages(t *testing.T) {
	h := &hold{}
	h.step(pressed, false, true, 0)
	for now, want := range map[uint32]int{0: 5, 1: 4, 3000: 2, 4000: 1, 4999: 1} {
		if got, seconds := h.step(pressing, false, true, now); got != count || seconds != want {
			t.Fatalf("at %d ms: %v %d s, want a count of %d s", now, got, seconds, want)
		}
	}
}

func TestTheHoldTimeHoldsAcrossTheWrapOfTheClock(t *testing.T) {
	h := &hold{}
	if n := sends(h, true, math.MaxUint32-1000, holdMs-60); n != 0 {
		t.Fatalf("%d sends before the hold time", n)
	}
	if got, _ := h.step(pressing, true, true, holdMs-1001); got != send {
		t.Fatalf("%v at the hold time, want send", got)
	}
}
