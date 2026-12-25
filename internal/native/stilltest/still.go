//go:build cgo

// Package stilltest builds the sampler of the console page's still for the
// machine that runs the tests. console_still.c in this directory is a link to
// the file of the firmware's native library, so a change to that file builds
// this package again. Nothing imports this package.
package stilltest

/*
#cgo CFLAGS: -I${SRCDIR}/../cgo -DCONSOLE_STILL_AFTER_SAMPLE=still_test_after_sample
#cgo LDFLAGS: -lpthread
#include <stddef.h>
#include <stdint.h>
#include <string.h>
#include <sys/mman.h>
#include <unistd.h>
#include "console_still.h"

// hold.c
void still_test_set_hold(int value);
int still_test_is_held(void);

// guarded_frame copies size bytes to the end of a mapping whose next page
// cannot be read: a read after the frame stops the test.
static uint8_t *guarded_frame(const uint8_t *bytes, size_t size, void **mapping, size_t *mapped)
{
    size_t page = (size_t)sysconf(_SC_PAGESIZE);
    size_t pages = (size + page - 1) / page;
    *mapped = (pages + 1) * page;
    *mapping = mmap(NULL, *mapped, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    if (*mapping == MAP_FAILED)
        return NULL;
    if (mprotect((uint8_t *)*mapping + pages * page, page, PROT_NONE) != 0)
        return NULL;
    uint8_t *frame = (uint8_t *)*mapping + pages * page - size;
    memcpy(frame, bytes, size);
    return frame;
}

static void guarded_free(void *mapping, size_t mapped) { munmap(mapping, mapped); }
*/
import "C"

import "unsafe"

const (
	stillWidth  = C.CONSOLE_STILL_WIDTH
	stillHeight = C.CONSOLE_STILL_HEIGHT
	zoomDivisor = C.CONSOLE_STILL_ZOOM_DIVISOR
)

func frame(yuyv []byte) *C.uint8_t {
	return (*C.uint8_t)(unsafe.Pointer(&yuyv[0]))
}

// sampleOK samples the frame; ok is what the sampler says of it.
func sampleOK(yuyv []byte, stride, width, height int) (still []uint16, ok bool) {
	out := make([]uint16, stillWidth*stillHeight)
	ok = bool(C.console_still_sample(frame(yuyv), C.size_t(len(yuyv)), C.uint32_t(stride), C.uint32_t(width), C.uint32_t(height), (*C.uint16_t)(unsafe.Pointer(&out[0]))))
	return out, ok
}

func sample(yuyv []byte, stride, width, height int) []uint16 {
	still, _ := sampleOK(yuyv, stride, width, height)
	return still
}

// sampleGuarded samples a copy of the frame that ends where memory that
// cannot be read begins.
func sampleGuarded(yuyv []byte, stride, width, height int) (still []uint16, ok bool) {
	var mapping unsafe.Pointer
	var mapped C.size_t
	guarded := C.guarded_frame(frame(yuyv), C.size_t(len(yuyv)), &mapping, &mapped)
	if guarded == nil {
		panic("no guarded frame")
	}
	defer C.guarded_free(mapping, mapped)
	out := make([]uint16, stillWidth*stillHeight)
	ok = bool(C.console_still_sample(guarded, C.size_t(len(yuyv)), C.uint32_t(stride), C.uint32_t(width), C.uint32_t(height), (*C.uint16_t)(unsafe.Pointer(&out[0]))))
	return out, ok
}

type rect struct{ x, y, width, height int }

func goRect(r C.console_still_rect_t) rect {
	return rect{int(r.x), int(r.y), int(r.width), int(r.height)}
}

func cRect(r rect) C.console_still_rect_t {
	return C.console_still_rect_t{x: C.uint32_t(r.x), y: C.uint32_t(r.y), width: C.uint32_t(r.width), height: C.uint32_t(r.height)}
}

// view is what a still is to show: with zoom the part of the frame around x, y.
type view struct {
	zoom bool
	x, y int
}

func cView(v view) C.console_still_view_t {
	return C.console_still_view_t{zoom: C.bool(v.zoom), x: C.uint32_t(v.x), y: C.uint32_t(v.y)}
}

// region is the part of a frame that a view shows.
func region(width, height int, v view) rect {
	var out C.console_still_rect_t
	cv := cView(v)
	C.console_still_region(C.uint32_t(width), C.uint32_t(height), &cv, &out)
	return goRect(out)
}

// sampleRegion samples a part of the frame, from a copy of the frame that
// ends where memory that cannot be read begins. picture is where the part
// is in the still.
func sampleRegion(yuyv []byte, stride, width, height int, part rect) (still []uint16, picture rect, ok bool) {
	var mapping unsafe.Pointer
	var mapped C.size_t
	guarded := C.guarded_frame(frame(yuyv), C.size_t(len(yuyv)), &mapping, &mapped)
	if guarded == nil {
		panic("no guarded frame")
	}
	defer C.guarded_free(mapping, mapped)
	out := make([]uint16, stillWidth*stillHeight)
	cPart := cRect(part)
	var cPicture C.console_still_rect_t
	ok = bool(C.console_still_sample_region(guarded, C.size_t(len(yuyv)), C.uint32_t(stride), C.uint32_t(width), C.uint32_t(height),
		&cPart, (*C.uint16_t)(unsafe.Pointer(&out[0])), &cPicture))
	return out, goRect(cPicture), ok
}

func wanted() bool {
	return bool(C.console_still_wanted())
}

func offer(yuyv []byte, stride, width, height int) {
	C.console_still_offer(frame(yuyv), C.size_t(len(yuyv)), C.uint32_t(stride), C.uint32_t(width), C.uint32_t(height))
}

// holdOffers makes each offer stop after its sampling until it is false again.
func holdOffers(hold bool) {
	if hold {
		C.still_test_set_hold(1)
	} else {
		C.still_test_set_hold(0)
	}
}

func offerIsHeld() bool {
	return C.still_test_is_held() != 0
}

type taken struct {
	id            uint32
	width, height int
	ok            bool
	// region is the part of the frame that the still shows, and picture is
	// where that part is in the still.
	region, picture rect
}

func take(timeoutMs int) taken {
	return takeView(timeoutMs, view{})
}

func takeView(timeoutMs int, v view) taken {
	var id, w, h C.uint32_t
	var region, picture C.console_still_rect_t
	cv := cView(v)
	if C.console_still_take(C.int(timeoutMs), &cv, &id, &w, &h, &region, &picture) != C.CONSOLE_STILL_OK {
		return taken{}
	}
	return taken{uint32(id), int(w), int(h), true, goRect(region), goRect(picture)}
}

// show is what the display does with the number of a still.
func show(id uint32) ([]uint16, bool) {
	out := make([]uint16, stillWidth*stillHeight)
	if !bool(C.console_still_copy(C.uint32_t(id), (*C.uint16_t)(unsafe.Pointer(&out[0])))) {
		return nil, false
	}
	return out, true
}
