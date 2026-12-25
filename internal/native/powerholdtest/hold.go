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
	count   = result(C.POWER_HOLD_COUNT)
	send    = result(C.POWER_HOLD_SEND)
	reset   = result(C.POWER_HOLD_RESET)

	pressed  = C.POWER_HOLD_PRESSED
	pressing = C.POWER_HOLD_PRESSING
	ended    = C.POWER_HOLD_ENDED

	holdMs = 5000
)

type hold struct{ c C.power_hold_t }

// step is one event of the button at time now, in milliseconds.
func (h *hold) step(event C.power_hold_event_t, powerOn, pageUp bool, now uint32) (result, int) {
	var seconds C.int
	got := C.power_hold_step(&h.c, event, C.bool(powerOn), C.bool(pageUp), C.uint32_t(now), holdMs, &seconds)
	return result(got), int(seconds)
}

// command says what a send sends: true for power on.
func (h *hold) command() bool { return bool(h.c.power_on) }
