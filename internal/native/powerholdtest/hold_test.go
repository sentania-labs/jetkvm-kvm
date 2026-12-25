//go:build cgo

package powerholdtest

import (
	"fmt"
	"math"
	"testing"
)

const tick = 30

// sends presses the button at start and keeps it down for held milliseconds,
// with an event each tick as the display sends them, and counts the sends.
func sends(h *hold, powerOn bool, start, held uint32) int {
	n := 0
	h.step(pressed, seen(powerOn), start)
	for at := uint32(0); at <= held; at += tick {
		if got, _ := h.step(pressing, seen(powerOn), start+at); got == send {
			n++
		}
	}
	return n
}

// keep holds the button from start to end without a gap.
func keep(h *hold, s sample, start, end uint32) (last result) {
	for at := start; at < end; at += tick {
		last, _ = h.step(pressing, s, at)
	}
	return last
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
		if got, _ := h.step(ended, seen(powerOn), 20000); got != nothing {
			t.Fatalf("release after the send: %v, want nothing", got)
		}
		if n := sends(h, powerOn, 30000, holdMs+tick); n != 1 {
			t.Fatalf("the next hold: %d sends, want 1", n)
		}
	}
}

func TestAShortTapSendsNothing(t *testing.T) {
	h := &hold{}
	if got, _ := h.step(pressed, seen(false), 100); got != begun {
		t.Fatalf("press: %v, want begun", got)
	}
	if got, _ := h.step(ended, seen(false), 180); got != reset {
		t.Fatalf("release: %v, want reset", got)
	}
	// Nothing counts on after the finger left.
	if got := keep(h, seen(false), 200, 100+2*holdMs); got != nothing {
		t.Fatalf("after the release: %v, want nothing", got)
	}
}

func TestAnAbandonedHoldDoesNotCarryOver(t *testing.T) {
	h := &hold{}
	if n := sends(h, false, 0, holdMs-60); n != 0 {
		t.Fatalf("%d sends before the hold time", n)
	}
	h.step(ended, seen(false), holdMs-30)
	if n := sends(h, false, holdMs, holdMs-60); n != 0 {
		t.Fatalf("%d sends: the time of the first hold counted", n)
	}
}

func TestAHoldIsGivenUpWhenSomethingChanges(t *testing.T) {
	for name, change := range map[string]sample{
		"text":    {powerOn: true, inside: true, usable: true},
		"outside": {usable: true},
		"page":    {inside: true},
		"contact": {inside: true, usable: true, contacts: 1},
	} {
		h := &hold{}
		h.step(pressed, seen(false), 0)
		keep(h, seen(false), tick, 2000)
		if got, _ := h.step(pressing, change, 2000); got != reset {
			t.Fatalf("%s: %v, want reset", name, got)
		}
		// Back as before: this press stays given up.
		if got := keep(h, seen(false), 2030, holdMs+1000); got != nothing {
			t.Fatalf("%s: %v after the change went back, want nothing", name, got)
		}
	}
}

func TestAHoldThatWasNotWatchedIsGivenUp(t *testing.T) {
	h := &hold{}
	h.step(pressed, seen(false), 0)
	if got, _ := h.step(pressing, seen(false), maxGapMs+1); got != reset {
		t.Fatalf("%v, want reset", got)
	}
}

func TestAPressThatCannotHoldSendsNothing(t *testing.T) {
	for name, at := range map[string]sample{"not usable": {inside: true}, "outside": {usable: true}} {
		h := &hold{}
		if got, _ := h.step(pressed, at, 0); got != nothing {
			t.Fatalf("%s: %v, want nothing", name, got)
		}
		if got := keep(h, seen(false), tick, holdMs+1000); got != nothing {
			t.Fatalf("%s: %v, want nothing", name, got)
		}
	}
}

func TestThePromptAndTheCountdownFollowTheHoldTime(t *testing.T) {
	if want := fmt.Sprintf("Press and hold for\n%d seconds", holdSeconds); hint != want || holdMs != uint32(holdSeconds)*1000 {
		t.Fatalf("prompt %q and %d ms for %d seconds", hint, holdMs, holdSeconds)
	}
	h := &hold{}
	h.step(pressed, seen(false), 0)
	for now := uint32(0); now < holdMs; now += tick {
		got, seconds := h.step(pressing, seen(false), now)
		if want := max(int((holdMs-now)/1000), 1); got != count || seconds != want {
			t.Fatalf("at %d ms: %v %d s, want a count of %d s", now, got, seconds, want)
		}
	}
}

func TestTheHoldTimeHoldsAcrossTheWrapOfTheClock(t *testing.T) {
	h := &hold{}
	start := uint32(math.MaxUint32 - 1000)
	h.step(pressed, seen(true), start)
	for at := uint32(tick); at < holdMs; at += tick {
		if got, _ := h.step(pressing, seen(true), start+at); got != count {
			t.Fatalf("%v at %d ms, want a count", got, at)
		}
	}
	if got, _ := h.step(pressing, seen(true), start+holdMs); got != send {
		t.Fatalf("%v at the hold time, want send", got)
	}
}
