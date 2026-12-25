package kvm

import (
	"fmt"
	"strings"
	"time"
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
	touch, ok := parseConsoleTouch(event)
	if ok && touch != nil {
		go touch(consolePage)
	}
	return ok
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
// second one follows; two are a double tap, which zooms and wakes nothing.
func (c *consolePageState) tap(x, y int, at uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.shownLocked(c.epoch) {
		return
	}
	if c.tapTimer != nil {
		// The two may arrive in either order.
		apart := time.Duration(int32(at-c.tapAt)) * time.Millisecond
		near := max(x-c.tapX, c.tapX-x) <= consoleDoubleTapSlop && max(y-c.tapY, c.tapY-y) <= consoleDoubleTapSlop
		c.stopTapLocked()
		if max(apart, -apart) <= consoleDoubleTap && near {
			c.doubleTapLocked(x, y)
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

func (c *consolePageState) doubleTapLocked(x, y int) {
	now := c.now()
	if c.zoomed {
		consoleLogger.Debug().Uint64("showing", c.showing).Msg("double tap: back to the whole screen")
		c.setZoomLocked(false)
		c.zoomStillLocked(now)
		return
	}
	picture, region := c.stillPicture, c.stillRegion
	if c.view != consoleViewStill || picture.Width < 1 || picture.Height < 1 {
		// No picture to zoom into. The taps wake the screen as one does.
		if c.mayWakeLocked(now) {
			c.startWakeLocked(now)
		}
		return
	}
	// The place of the tap in the frame. A tap on a black bar is a tap on
	// the edge of the picture.
	px := min(max(x-picture.X, 0), picture.Width-1)
	py := min(max(y-picture.Y, 0), picture.Height-1)
	c.zoomX = region.X + (2*px+1)*region.Width/(2*picture.Width)
	c.zoomY = region.Y + (2*py+1)*region.Height/(2*picture.Height)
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
	picture, region := c.stillPicture, c.stillRegion
	if !c.zoomed || !c.stillZoomed || picture.Width < 1 || picture.Height < 1 || !c.shownLocked(c.epoch) {
		return
	}
	// The part stays inside the frame, so a drag at an edge does not add up.
	c.zoomX = min(max(c.zoomX-dx*region.Width/picture.Width, region.Width/2), c.stillWidth-region.Width+region.Width/2)
	c.zoomY = min(max(c.zoomY-dy*region.Height/picture.Height, region.Height/2), c.stillHeight-region.Height+region.Height/2)
	c.zoomSeq++
	consoleLogger.Debug().Uint64("showing", c.showing).Int("x", c.zoomX).Int("y", c.zoomY).Msg("drag: the zoomed part moves")
	c.zoomStillLocked(c.now())
}

// setZoomLocked makes the page zoomed or not, here and in the native
// process, which holds a swipe back while the picture is zoomed.
func (c *consolePageState) setZoomLocked(zoomed bool) {
	if c.zoomed == zoomed {
		return
	}
	c.zoomed = zoomed
	c.zoomSeq++
	if zoomed {
		_, _ = nativeInstance.UIObjAddState("console_image", consoleZoomedState)
	} else {
		_, _ = nativeInstance.UIObjClearState("console_image", consoleZoomedState)
	}
}

// resetZoomLocked ends the zoom without a new still: the page went away, or
// a new showing begins.
func (c *consolePageState) resetZoomLocked() {
	c.stopTapLocked()
	c.stopZoomTimerLocked()
	c.setZoomLocked(false)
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
