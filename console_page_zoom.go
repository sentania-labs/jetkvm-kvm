package kvm

import (
	"fmt"
	"strings"
	"time"

	"github.com/jetkvm/kvm/internal/native"
)

// A double tap on the picture of the console page zooms in at that place:
// the picture then shows a part of the screen, sampled from the captured
// frame and not scaled up from the still. A drag moves the part, and a
// second double tap goes back to the whole screen. Each of them takes a new
// still.

const (
	// consoleDoubleTap: two taps that end within this time of each other,
	// by the clock of the display, are a double tap.
	consoleDoubleTap = 400 * time.Millisecond
	// consoleDoubleTapSlop: and within this many pixels of each other.
	consoleDoubleTapSlop = 40
	// consoleTapSettle is the time from a tap to its wake action. It is
	// longer than consoleDoubleTap, by the time that the second tap of a
	// double tap may take to arrive, so a double tap wakes nothing.
	consoleTapSettle = consoleDoubleTap + 100*time.Millisecond
	// consoleForcedStartInterval: the stills that a person asked for, by a
	// zoom, a move or a wake action, are not held by consoleWakeInterval.
	// They start the video at most once in this time.
	consoleForcedStartInterval = time.Second

	// consoleZoomedState is the state of the picture in the native process
	// while it is zoomed. A swipe does not leave the page then.
	consoleZoomedState = "LV_STATE_USER_1"
)

// consolePageTouch takes the events of the console page from the native
// process: "consoleTap x y ms" and "consoleDrag dx dy". It says if the
// event was one of them.
func consolePageTouch(event string) bool {
	return consolePage.touchEvent(event)
}

// consoleTouchQueue is how many taps and drags may wait for the page. A
// person does not make this many while the page takes one.
const consoleTouchQueue = 32

// touchEvent takes an event of the display. The page takes the taps and
// drags in the order of the display, one after the other: a drag between
// two taps is between them for the page too. The caller is not kept
// waiting for the page.
func (c *consolePageState) touchEvent(event string) bool {
	touch, ok := parseConsoleTouch(event)
	if !ok || touch == nil {
		return ok
	}
	c.touchMu.Lock()
	defer c.touchMu.Unlock()
	if len(c.touches) >= consoleTouchQueue {
		consoleLogger.Warn().Str("event", event).Msg("too many touches wait for the console page: dropped")
		return true
	}
	c.touches = append(c.touches, touch)
	if !c.touchWorking {
		c.touchWorking = true
		c.run(c.touchWork)
	}
	return true
}

// touchWork takes the touches that wait until none does.
func (c *consolePageState) touchWork() {
	for {
		c.touchMu.Lock()
		if len(c.touches) == 0 {
			c.touchWorking = false
			c.touchMu.Unlock()
			return
		}
		touch := c.touches[0]
		c.touches = c.touches[1:]
		c.touchMu.Unlock()
		touch(c)
	}
}

// parseConsoleTouch reads an event of the console page. ok: the event is
// one of the page. touch is what it does to the page, or nil for an event
// that cannot be read.
func parseConsoleTouch(event string) (touch func(*consolePageState), ok bool) {
	name, values, _ := strings.Cut(event, " ")
	switch name {
	case "consoleTap":
		var x, y int
		var at uint32
		if n, _ := fmt.Sscanf(values, "%d %d %d", &x, &y, &at); n == 3 {
			return func(c *consolePageState) { c.tap(x, y, at) }, true
		}
	case "consoleDrag":
		var dx, dy int
		if n, _ := fmt.Sscanf(values, "%d %d", &dx, &dy); n == 2 {
			return func(c *consolePageState) { c.drag(dx, dy) }, true
		}
	default:
		return nil, false
	}
	return nil, true
}

// tap: the page was tapped at x, y of its picture, at the time at of the
// display in milliseconds. One tap wakes the screen of the computer when no
// second one follows; two are a double tap, which wakes nothing.
func (c *consolePageState) tap(x, y int, at uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.shownLocked(c.epoch) {
		return
	}
	if c.tapTimer != nil {
		// The clock of the display is 32 bits wide and starts again.
		apart := time.Duration(int32(at-c.tapAt)) * time.Millisecond
		near := max(x-c.tapX, c.tapX-x) <= consoleDoubleTapSlop && max(y-c.tapY, c.tapY-y) <= consoleDoubleTapSlop
		firstX, firstY := c.tapX, c.tapY
		c.stopTapLocked()
		if max(apart, -apart) <= consoleDoubleTap && near {
			c.doubleTapLocked(firstX, firstY, x, y)
			return
		}
		// Too far apart: the first tap is forgotten, and this one is a
		// tap. The wake action is for both.
	}
	c.tapX, c.tapY, c.tapAt = x, y, at
	generation := c.tapGeneration
	c.tapTimer = c.afterFunc(consoleTapSettle, func() { c.tapSettled(generation) })
}

func (c *consolePageState) stopTapLocked() {
	c.tapGeneration++
	if c.tapTimer != nil {
		c.tapTimer.Stop()
		c.tapTimer = nil
	}
}

// tapSettled: no second tap followed. The screen of the computer is woken
// when the page is still up.
func (c *consolePageState) tapSettled(generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.tapGeneration {
		return
	}
	c.tapTimer = nil
	if !c.shownLocked(c.epoch) {
		return
	}
	if now := c.now(); c.mayWakeLocked(now) {
		c.startWakeLocked(now)
	}
}

// onPictureLocked: the place x, y of the picture widget shows a pixel of
// the screen. The header of the page, the black bars beside a picture of
// another shape and a page without a picture do not.
func (c *consolePageState) onPictureLocked(x, y int) bool {
	picture := c.stillPicture
	return c.view == consoleViewStill && x >= picture.X && x < picture.X+picture.Width &&
		y >= picture.Y && y < picture.Y+picture.Height
}

// doubleTapLocked: two taps, the first at firstX, firstY and the second at
// x, y. On the picture they zoom in at the second, or ask for the whole
// screen again. Anywhere else they do nothing. A double tap never wakes
// the screen of the computer.
func (c *consolePageState) doubleTapLocked(firstX, firstY, x, y int) {
	if !c.onPictureLocked(firstX, firstY) || !c.onPictureLocked(x, y) {
		consoleLogger.Debug().Uint64("showing", c.showing).Msg("double tap beside the picture: nothing")
		return
	}
	now := c.now()
	if c.zoomed {
		// The page stays zoomed until the still of the whole screen is up.
		consoleLogger.Debug().Uint64("showing", c.showing).Msg("double tap: back to the whole screen")
		c.zoomingOut = true
		c.zoomSeq++
		c.zoomStillLocked(now)
		return
	}
	// The place of the tap in the frame.
	picture, region := c.stillPicture, c.stillRegion
	c.zoomX = region.X + (2*(x-picture.X)+1)*region.Width/(2*picture.Width)
	c.zoomY = region.Y + (2*(y-picture.Y)+1)*region.Height/(2*picture.Height)
	c.zoomRestX, c.zoomRestY = 0, 0
	consoleLogger.Debug().Uint64("showing", c.showing).Int("x", c.zoomX).Int("y", c.zoomY).Msg("double tap: zoom")
	c.setZoomLocked(true)
	c.zoomStillLocked(now)
}

// drag: a touch on the page moved by dx, dy and was lifted. Zoomed, the
// picture goes with the finger: the part of the screen moves the other way.
func (c *consolePageState) drag(dx, dy int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A drag is not a tap, and it does not make one of two a double tap.
	c.stopTapLocked()
	if !c.zoomed || !c.shownLocked(c.epoch) {
		return
	}
	// A move after the double tap for the whole screen: the page stays
	// zoomed.
	c.zoomingOut = false
	picture, width, height := c.stillPicture, c.stillRegion.Width, c.stillRegion.Height
	if !c.stillZoomed {
		// The first zoomed still is not there yet. The still that is up is
		// of the whole screen: the part will be that much of it, in the
		// same place of the picture.
		width = max(width/native.ConsoleStillZoomDivisor, 1)
		height = max(height/native.ConsoleStillZoomDivisor, 1)
	}
	if picture.Width > 0 && picture.Height > 0 {
		c.zoomX, c.zoomRestX = movedZoom(c.zoomX, dx*width+c.zoomRestX, picture.Width, width, c.stillWidth)
		c.zoomY, c.zoomRestY = movedZoom(c.zoomY, dy*height+c.zoomRestY, picture.Height, height, c.stillHeight)
	}
	c.zoomSeq++
	consoleLogger.Debug().Uint64("showing", c.showing).Int("x", c.zoomX).Int("y", c.zoomY).Msg("drag: the zoomed part moves")
	c.zoomStillLocked(c.now())
}

// movedZoom moves the middle of a part of size pixels, in a frame of frame
// pixels, against a finger's move of by/per pixels of the frame. rest is what
// is left of the move, less than a pixel, for the next one: moves that add up
// to nothing end where they began. The part stays inside the frame before and
// after, so a drag at an edge does not add up, and one from a tap at an edge
// starts at the part that is shown there.
func movedZoom(middle, by, per, size, frame int) (moved, rest int) {
	low, high := size/2, frame-size+size/2
	moved = min(max(middle, low), high) - by/per
	if moved < low || moved > high {
		return min(max(moved, low), high), 0
	}
	return moved, by % per
}

// zoomCentreLocked: the page is at the part of the screen that is up.
func (c *consolePageState) zoomCentreLocked() {
	c.zoomX = c.stillRegion.X + c.stillRegion.Width/2
	c.zoomY = c.stillRegion.Y + c.stillRegion.Height/2
}

// setZoomLocked makes the page zoomed or not, here and in the native
// process, which holds a swipe back while the picture is zoomed.
func (c *consolePageState) setZoomLocked(zoomed bool) {
	if c.zoomed == zoomed {
		return
	}
	c.zoomed = zoomed
	c.zoomingOut = false
	c.zoomSeq++
	if zoomed {
		_, _ = nativeInstance.UIObjAddState("console_image", consoleZoomedState)
	} else {
		_, _ = nativeInstance.UIObjClearState("console_image", consoleZoomedState)
	}
}

// resetZoomLocked ends the zoom without a still of the whole screen: the
// page went away, a new showing begins, or no zoomed still came. A zoomed
// still that is the last one goes with the zoom, so a part of the screen is
// never up, and never comes back, as the whole screen. The caller renders.
func (c *consolePageState) resetZoomLocked() {
	c.stopTapLocked()
	c.stopZoomTimerLocked()
	c.setZoomLocked(false)
	if !c.stillZoomed {
		return
	}
	c.stillZoomed = false
	c.haveStill = false
	c.zoomLeft = true
	if c.view == consoleViewStill {
		c.view = consoleViewEmpty
	}
}

func (c *consolePageState) stopZoomTimerLocked() {
	if c.zoomTimer != nil {
		c.zoomTimer.Stop()
		c.zoomTimer = nil
	}
}

// zoomStillLocked asks for the still of a zoom or a move, at once. A person
// asked for it.
func (c *consolePageState) zoomStillLocked(now time.Time) {
	c.stopZoomTimerLocked()
	c.requestStillLocked(now, true)
}

// stillLaterLocked asks again for a still that a person asked for, when the
// video may be started for it: the worker found that it was started less
// than consoleForcedStartInterval ago. Only the last such still waits.
func (c *consolePageState) stillLaterLocked(wait time.Duration) {
	c.stopZoomTimerLocked()
	seq, showing := c.zoomSeq, c.showing
	var timer consoleTimer
	timer = c.afterFunc(wait, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.zoomTimer != timer {
			return
		}
		c.zoomTimer = nil
		if seq != c.zoomSeq || showing != c.showing || !c.shownLocked(c.epoch) {
			return
		}
		c.requestStillLocked(c.now(), true)
	})
	c.zoomTimer = timer
}
