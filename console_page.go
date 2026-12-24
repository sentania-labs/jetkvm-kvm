package kvm

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jetkvm/kvm/internal/native"
	"github.com/jetkvm/kvm/internal/sync"
)

// The console page is a second page on the built-in display. It shows a
// still of the connected computer's screen. A still is made each time the
// page comes up; the page does not follow the screen while it stays up.

const (
	ConsolePageOff    = "off"
	ConsolePageSwipe  = "swipe"
	ConsolePageRotate = "rotate"
)

const (
	consoleScreen     = "console_screen"
	consoleHomeScreen = "home_screen"

	// consoleRotateInterval is how long the home page and the console page
	// each stay up in rotate mode.
	consoleRotateInterval = 15 * time.Second
	// consoleWakeInterval: a capture that is stopped is started for a still
	// at most once in this time. The time runs from the showing that
	// started the capture to the showing that asks again, so in rotate mode,
	// where the page comes up once in two consoleRotateInterval, each
	// showing has its own still.
	consoleWakeInterval = 30 * time.Second
	// consoleStillFresh: a still that was made for the showing gets its age
	// in the header only when the page has stayed up for this long.
	consoleStillFresh = time.Minute
	// consoleAgeInterval is how often the age in the header is brought up
	// to date while the page is up.
	consoleAgeInterval = 5 * time.Second
)

type consoleView int

const (
	// consoleViewEmpty: no still yet, and no reason to give.
	consoleViewEmpty consoleView = iota
	consoleViewStill
	consoleViewNoSignal
	consoleViewUnavailable
)

type consoleTimer interface {
	Stop() bool
}

type consolePageState struct {
	mu sync.Mutex

	mode string

	view        consoleView
	haveStill   bool
	stillAt     time.Time
	stillWidth  int
	stillHeight int
	// stillForShowing: the still was made for the showing that is up.
	stillForShowing bool
	// agePending: the page came up and it is not known yet if it gets a
	// new still. The header shows no age meanwhile.
	agePending bool
	// lastWake is the showing that last started a stopped capture.
	lastWake  time.Time
	capturing bool

	rotateTimer      consoleTimer
	rotateGeneration uint64
	ageTimer         consoleTimer
	ageGeneration    uint64

	// Tests replace these.
	mainScreen func() string
	now        func() time.Time
	afterFunc  func(time.Duration, func()) consoleTimer
	run        func(func())
}

func newConsolePage() *consolePageState {
	return &consolePageState{
		mode:       ConsolePageOff,
		mainScreen: mainScreenName,
		now:        time.Now,
		afterFunc: func(d time.Duration, f func()) consoleTimer {
			return time.AfterFunc(d, f)
		},
		run: func(f func()) { go f() },
	}
}

var (
	consolePage = newConsolePage()
	// consoleDisplayLit: the backlight is at its full level, neither dimmed
	// nor off. Nothing rotates and no still is made otherwise.
	consoleDisplayLit atomic.Bool
)

func consolePageMode(mode string) string {
	switch mode {
	case ConsolePageSwipe, ConsolePageRotate:
		return mode
	}
	return ConsolePageOff
}

type ConsolePageSettings struct {
	Mode string `json:"mode"`
}

func rpcGetConsolePage() (*ConsolePageSettings, error) {
	return &ConsolePageSettings{Mode: consolePageMode(config.ConsolePage)}, nil
}

func rpcSetConsolePage(params ConsolePageSettings) error {
	if consolePageMode(params.Mode) != params.Mode {
		return fmt.Errorf("the console page mode must be %q, %q or %q", ConsolePageOff, ConsolePageSwipe, ConsolePageRotate)
	}
	previous := config.ConsolePage
	config.ConsolePage = params.Mode
	if err := SaveConfig(); err != nil {
		config.ConsolePage = previous
		return fmt.Errorf("failed to save config: %w", err)
	}
	consolePage.setMode(params.Mode)
	return nil
}

// mainScreenName is the screen that the display shows by itself, and the
// one that the console page returns to.
func mainScreenName() string {
	if networkManager != nil && networkManager.IsUp() {
		return consoleHomeScreen
	}
	return "no_network_screen"
}

// consolePageBacklight takes the level that the backlight is to have.
func consolePageBacklight(level, maxBrightness int) {
	lit := level > 0 && level == maxBrightness
	if consoleDisplayLit.Swap(lit) != lit {
		consolePage.run(consolePage.backlightChanged)
	}
}

func (c *consolePageState) setMode(mode string) {
	mode = consolePageMode(mode)
	c.mu.Lock()
	defer c.mu.Unlock()

	previous := c.mode
	c.mode = mode
	c.stopRotationLocked()
	switch mode {
	case ConsolePageOff:
		c.stopAgeLocked()
		if previous != ConsolePageOff {
			nativeInstance.SwitchToScreenIf(c.mainScreen(), []string{consoleScreen})
		}
	case ConsolePageRotate:
		c.armRotationLocked()
	}
}

// open is the swipe to the right on the home page.
func (c *consolePageState) open() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mode == ConsolePageOff || nativeInstance.UIGetCurrentScreen() != consoleHomeScreen {
		return
	}
	c.showLocked(c.now())
	c.armRotationLocked()
}

// touched restarts the time of the page that is up. The touch itself has
// lit the backlight before.
func (c *consolePageState) touched() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armRotationLocked()
}

func (c *consolePageState) backlightChanged() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mode == ConsolePageOff {
		return
	}
	if !consoleDisplayLit.Load() {
		c.stopRotationLocked()
		c.stopAgeLocked()
		return
	}
	now := c.now()
	c.armRotationLocked()
	if nativeInstance.UIGetCurrentScreen() == consoleScreen {
		c.beginShowingLocked(now)
	}
}

// nativeRestarted: the still was in the native process and is gone with it.
func (c *consolePageState) nativeRestarted() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.view = consoleViewEmpty
	c.haveStill = false
	c.stillForShowing = false
	c.lastWake = time.Time{}
}

func (c *consolePageState) stopRotationLocked() {
	c.rotateGeneration++
	if c.rotateTimer != nil {
		c.rotateTimer.Stop()
		c.rotateTimer = nil
	}
}

func (c *consolePageState) armRotationLocked() {
	c.stopRotationLocked()
	if c.mode != ConsolePageRotate || !consoleDisplayLit.Load() {
		return
	}
	generation := c.rotateGeneration
	c.rotateTimer = c.afterFunc(consoleRotateInterval, func() { c.rotate(generation) })
}

func (c *consolePageState) stopAgeLocked() {
	c.ageGeneration++
	if c.ageTimer != nil {
		c.ageTimer.Stop()
		c.ageTimer = nil
	}
}

func (c *consolePageState) armAgeLocked() {
	c.stopAgeLocked()
	generation := c.ageGeneration
	c.ageTimer = c.afterFunc(consoleAgeInterval, func() { c.ageTick(generation) })
}

// rotate moves from the home page to the console page or back. On any
// other screen it waits for the next interval.
func (c *consolePageState) rotate(generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.rotateGeneration || c.mode != ConsolePageRotate || !consoleDisplayLit.Load() {
		return
	}
	now := c.now()
	switch nativeInstance.UIGetCurrentScreen() {
	case consoleHomeScreen:
		c.showLocked(now)
	case consoleScreen:
		c.stopAgeLocked()
		nativeInstance.SwitchToScreenIf(c.mainScreen(), []string{consoleScreen})
	}
	c.armRotationLocked()
}

func (c *consolePageState) ageTick(generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.ageGeneration || c.mode == ConsolePageOff || !consoleDisplayLit.Load() {
		return
	}
	if nativeInstance.UIGetCurrentScreen() != consoleScreen {
		return
	}
	nativeInstance.UpdateLabelIfChanged("console_age", c.ageTextLocked(c.now()))
	c.armAgeLocked()
}

func (c *consolePageState) showLocked(now time.Time) {
	c.beginShowingLocked(now)
	nativeInstance.SwitchToScreenIf(consoleScreen, []string{consoleHomeScreen})
}

// beginShowingLocked: the page comes up at now, or the backlight has lit it
// again. The page shows what it showed last until the new still is there.
func (c *consolePageState) beginShowingLocked(now time.Time) {
	c.stillForShowing = false
	if osServicesOwnsVideo() {
		c.view = consoleViewUnavailable
	} else if c.view == consoleViewUnavailable {
		c.restoreStillLocked()
	}
	if !consoleDisplayLit.Load() {
		c.agePending = false
		c.renderLocked(now)
		return
	}
	c.agePending = true
	c.renderLocked(now)
	c.armAgeLocked()
	if c.capturing {
		return
	}
	c.capturing = true
	c.run(func() { c.capture(now) })
}

func (c *consolePageState) restoreStillLocked() {
	c.view = consoleViewEmpty
	if c.haveStill {
		c.view = consoleViewStill
	}
}

type consoleCapture struct {
	view  consoleView
	still *native.ConsoleStill
	// keep: the page keeps what it shows.
	keep bool
}

func (c *consolePageState) capture(shownAt time.Time) {
	result := c.takeStill(shownAt)

	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.capturing = false
	c.agePending = false
	switch {
	case result.keep:
		if c.view == consoleViewUnavailable {
			c.restoreStillLocked()
		}
	case result.still != nil:
		c.view = consoleViewStill
		c.haveStill = true
		c.stillAt = now
		c.stillWidth = result.still.SourceWidth
		c.stillHeight = result.still.SourceHeight
		c.stillForShowing = true
	default:
		c.view = result.view
	}
	c.renderLocked(now)
}

func (c *consolePageState) takeStill(shownAt time.Time) consoleCapture {
	if osServicesOwnsVideo() {
		return consoleCapture{view: consoleViewUnavailable}
	}

	still, err := nativeInstance.VideoConsoleStill(screenshotFrameTimeout)
	if err == nil {
		return consoleCapture{still: still}
	}
	if !errors.Is(err, native.ErrSnapshotNoFrame) {
		displayLogger.Warn().Err(err).Msg("console page: no still")
		return consoleCapture{keep: true}
	}

	// No frame: the video is stopped, or the computer sends no picture.
	c.mu.Lock()
	if !c.lastWake.IsZero() && shownAt.Sub(c.lastWake) < consoleWakeInterval {
		c.mu.Unlock()
		return consoleCapture{keep: true}
	}
	c.lastWake = shownAt
	// The last still stays up with its age while the capture starts.
	c.agePending = false
	c.renderLocked(c.now())
	c.mu.Unlock()

	release, ok := startVideoForStill()
	if !ok {
		return consoleCapture{keep: true}
	}
	still, err = nativeInstance.VideoConsoleStill(screenshotStartTimeout)
	release()
	switch {
	case err == nil:
		return consoleCapture{still: still}
	case errors.Is(err, native.ErrSnapshotNoFrame):
		return consoleCapture{view: consoleViewNoSignal}
	}
	displayLogger.Warn().Err(err).Msg("console page: no still after the video start")
	return consoleCapture{keep: true}
}

func consoleAgeText(age time.Duration) string {
	switch {
	case age < time.Minute:
		return fmt.Sprintf("%d s ago", max(1, int(age/time.Second)))
	case age < time.Hour:
		return fmt.Sprintf("%d min ago", int(age/time.Minute))
	}
	return fmt.Sprintf("%d h ago", int(age/time.Hour))
}

func (c *consolePageState) ageTextLocked(now time.Time) string {
	if c.view != consoleViewStill || c.agePending {
		return ""
	}
	age := now.Sub(c.stillAt)
	if c.stillForShowing && age < consoleStillFresh {
		return ""
	}
	return consoleAgeText(age)
}

func (c *consolePageState) renderLocked(now time.Time) {
	n := nativeInstance
	message := func(title, text string) {
		n.UpdateLabelIfChanged("console_message_title", title)
		n.UpdateLabelIfChanged("console_message_text", text)
		_, _ = n.UIObjHide("console_image")
		_, _ = n.UIObjShow("console_message")
		n.UpdateLabelIfChanged("console_resolution", "")
	}
	switch c.view {
	case consoleViewNoSignal:
		message("No signal", "The computer is sending no picture")
	case consoleViewUnavailable:
		message("Not available", "OS Services is using the video")
	default:
		resolution := ""
		if c.view == consoleViewStill {
			resolution = fmt.Sprintf("%d x %d", c.stillWidth, c.stillHeight)
		}
		_, _ = n.UIObjHide("console_message")
		_, _ = n.UIObjShow("console_image")
		n.UpdateLabelIfChanged("console_resolution", resolution)
	}
	n.UpdateLabelIfChanged("console_age", c.ageTextLocked(now))
}
