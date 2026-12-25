//go:build cgo

// Package powerholdtest builds the hold of the display's power page for the
// machine that runs the tests. power_hold.c in this directory is a link to the
// file of the firmware's native library. Nothing imports this package.
package powerholdtest

/*
#cgo CFLAGS: -I${SRCDIR}/../cgo
#include "power_hold.h"
*/
import "C"

type result int

const (
	nothing = result(C.POWER_HOLD_NOTHING)
	begun   = result(C.POWER_HOLD_BEGUN)
	count   = result(C.POWER_HOLD_COUNT)
	send    = result(C.POWER_HOLD_SEND)
	reset   = result(C.POWER_HOLD_RESET)

	pressed  = C.POWER_HOLD_PRESSED
	pressing = C.POWER_HOLD_PRESSING
	ended    = C.POWER_HOLD_ENDED

	holdMs      = uint32(C.POWER_HOLD_MS)
	holdSeconds = int(C.POWER_HOLD_SECONDS)
	maxGapMs    = uint32(C.POWER_HOLD_MAX_GAP_MS)
	hint        = C.POWER_HOLD_HINT
)

type hold struct{ c C.power_hold_t }

// sample is what the display shows at one event of the button.
type sample struct {
	powerOn, inside, usable bool
	contacts                uint32
}

// seen is a finger on the button of a page that is in order.
func seen(powerOn bool) sample { return sample{powerOn: powerOn, inside: true, usable: true} }

// step is one event of the button at time now, in milliseconds.
func (h *hold) step(event C.power_hold_event_t, s sample, now uint32) (result, int) {
	c := C.power_hold_sample_t{
		power_on: C.bool(s.powerOn), inside: C.bool(s.inside), usable: C.bool(s.usable),
		contacts: C.uint32_t(s.contacts), now_ms: C.uint32_t(now),
	}
	var seconds C.int
	got := C.power_hold_step(&h.c, event, &c, &seconds)
	return result(got), int(seconds)
}

// command says what a send sends: true for power on.
func (h *hold) command() bool { return bool(h.c.power_on) }
