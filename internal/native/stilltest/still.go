//go:build cgo

// Package stilltest builds the sampler of the console page's still for the
// machine that runs the tests. The firmware has the same file in its native
// library; nothing imports this package.
package stilltest

/*
#cgo CFLAGS: -I${SRCDIR}/../cgo
#cgo LDFLAGS: -lpthread
#include "../cgo/console_still.c"
*/
import "C"

import "unsafe"

const (
	stillWidth  = C.CONSOLE_STILL_WIDTH
	stillHeight = C.CONSOLE_STILL_HEIGHT
)

func frame(yuyv []byte) *C.uint8_t {
	return (*C.uint8_t)(unsafe.Pointer(&yuyv[0]))
}

func sample(yuyv []byte, stride, width, height int) []uint16 {
	out := make([]uint16, stillWidth*stillHeight)
	C.console_still_sample(frame(yuyv), C.uint32_t(stride), C.uint32_t(width), C.uint32_t(height), (*C.uint16_t)(unsafe.Pointer(&out[0])))
	return out
}

func wanted() bool {
	return bool(C.console_still_wanted())
}

func offer(yuyv []byte, stride, width, height int) {
	C.console_still_offer(frame(yuyv), C.uint32_t(stride), C.uint32_t(width), C.uint32_t(height))
}

func take(timeoutMs int) (width, height int, ok bool) {
	var w, h C.uint32_t
	if C.console_still_take(C.int(timeoutMs), &w, &h) != C.CONSOLE_STILL_OK {
		return 0, 0, false
	}
	return int(w), int(h), true
}

func fetch() ([]uint16, bool) {
	out := make([]uint16, stillWidth*stillHeight)
	if !bool(C.console_still_fetch((*C.uint16_t)(unsafe.Pointer(&out[0])))) {
		return nil, false
	}
	return out, true
}
