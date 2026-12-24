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
	// consoleViewWaking: the wake action was done and the page has no still
	// to show until the first one after it.
	consoleViewWaking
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
	lastWake time.Time

	// showing numbers the showings of the page. It changes each time the
	// page comes up, and each time it stops to be shown lit: the mode goes
	// off, the backlight dims (which also leaves the page), the rotation
	// leaves the page. A request for
	// a still carries the number, so that an old request does nothing for
	// a later showing.
	showing uint64
	// epoch numbers the native processes. A still lives in the native
	// process that made it.
	epoch uint64
	// wanted is the showing that waits for a still, 0 when none does, and
	// wantedAt is when it came up. One worker serves the requests, one
	// after the other; a later request replaces one that waits.
	wanted   uint64
	wantedAt time.Time
	// wantedForced: the request is one of the two stills after a wake
	// action. It may start the video inside consoleWakeInterval.
	wantedForced bool
	working      bool

	// wakeAction is what the page does to wake the computer's screen when
	// a person opens or touches it. lastWakeAction is when it last did.
	wakeAction     consoleWakeAction
	lastWakeAction time.Time
	wakeTimers     []consoleTimer
	wakeGeneration uint64
	// touchTimer runs from a touch to its wake action.
	touchTimer consoleTimer

	rotateTimer      consoleTimer
	rotateGeneration uint64
	// homeSeen: the home page was up when the time of the rotation was
	// started. The rotation goes to the console page only then, so the home
	// page is up for a whole interval first. Without it a home page that
	// came up late, as it does after a start and when the native process
	// starts again, is replaced the moment it appears.
	homeSeen      bool
	ageTimer      consoleTimer
	ageGeneration uint64
	ownerTimer    consoleTimer

	// Tests replace these.
	mainScreen func() string
	now        func() time.Time
	afterFunc  func(time.Duration, func()) consoleTimer
	run        func(func())
	// wake does the wake action. wakeBusy and wakeUnready give the reason
	// not to do it, empty when there is none.
	wake        func(consoleWakeAction) error
	wakeBusy    func() string
	wakeUnready func(consoleWakeAction) string
}

func newConsolePage() *consolePageState {
	return &consolePageState{
		mode:       ConsolePageOff,
		mainScreen: mainScreenName,
		now:        time.Now,
		afterFunc: func(d time.Duration, f func()) consoleTimer {
			return time.AfterFunc(d, f)
		},
		run:         func(f func()) { go f() },
		wakeAction:  consoleWakeDefault,
		wake:        performConsoleWake,
		wakeBusy:    consoleWakeBusy,
		wakeUnready: consoleWakeUnready,
	}
}

var (
	consolePage = newConsolePage()
	// consoleDisplayLit: the backlight is at its full level, neither dimmed
	// nor off. Nothing rotates and no still is made otherwise.
	consoleDisplayLit atomic.Bool

	// consolePageSettingLock makes a change of the setting one step: the
	// mode that is saved last is the mode that is applied last.
	consolePageSettingLock sync.Mutex
	// consolePageSave saves the config. Tests replace it.
	consolePageSave = SaveConfig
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
	consolePageSettingLock.Lock()
	defer consolePageSettingLock.Unlock()
	return &ConsolePageSettings{Mode: consolePageMode(config.ConsolePage)}, nil
}

func rpcSetConsolePage(params ConsolePageSettings) error {
	if consolePageMode(params.Mode) != params.Mode {
		return fmt.Errorf("the console page mode must be %q, %q or %q", ConsolePageOff, ConsolePageSwipe, ConsolePageRotate)
	}
	consolePageSettingLock.Lock()
	defer consolePageSettingLock.Unlock()
	previous := config.ConsolePage
	config.ConsolePage = params.Mode
	if err := consolePageSave(); err != nil {
		config.ConsolePage = previous
		return fmt.Errorf("failed to save config: %w", err)
	}
	consolePage.setMode(params.Mode)
	return nil
}

// applyConsolePageConfig gives the page the mode of the config when the
// display starts.
func applyConsolePageConfig() {
	consolePageSettingLock.Lock()
	defer consolePageSettingLock.Unlock()
	consolePage.setMode(config.ConsolePage)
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

// consolePageVideoOwnerChanged: OS Services took the video, or gave it back.
func consolePageVideoOwnerChanged() {
	consolePage.run(consolePage.videoOwnerChanged)
}

func (c *consolePageState) setMode(mode string) {
	mode = consolePageMode(mode)
	c.mu.Lock()
	defer c.mu.Unlock()

	previous := c.mode
	c.mode = mode
	consoleLogger.Debug().Str("mode", mode).Str("previous", previous).Msg("mode set")
	c.stopRotationLocked()
	switch mode {
	case ConsolePageOff:
		c.endShowingLocked()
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
	// A person opened the page: the screen of the computer is woken first,
	// and the stills are taken after that.
	now := c.now()
	wake := c.mayWakeLocked(now)
	if c.showLocked(now, wake) && wake {
		c.startWakeLocked(now)
	}
	c.armRotationLocked()
}

// touched restarts the time of the page that is up. The touch itself has
// lit the backlight before.
func (c *consolePageState) touched() {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A person is at the display. The interval runs from their last touch,
	// whatever page that touch leaves up.
	c.startRotationLocked(true)
	c.touchWakeLocked()
}

func (c *consolePageState) backlightChanged() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mode == ConsolePageOff {
		return
	}
	if !consoleDisplayLit.Load() {
		// The display does not rest on the console page: a dim display
		// shows the main screen, and when it is lit again it starts there.
		consoleLogger.Debug().Msg("the backlight is dim or off: no rotation, no still, back to the main screen")
		c.stopRotationLocked()
		c.endShowingLocked()
		nativeInstance.SwitchToScreenIf(c.mainScreen(), []string{consoleScreen})
		return
	}
	consoleLogger.Debug().Msg("the backlight is lit")
	now := c.now()
	c.armRotationLocked()
	if nativeInstance.UIGetCurrentScreen() == consoleScreen {
		c.beginShowingLocked(now)
		c.requestStillLocked(now, false)
	}
}

// videoOwnerChanged puts the page that is up in step with the owner of the
// video: the message while OS Services has it, a new still after that.
func (c *consolePageState) videoOwnerChanged() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ownerTimer != nil {
		c.ownerTimer.Stop()
		c.ownerTimer = nil
	}
	if c.mode == ConsolePageOff || nativeInstance.UIGetCurrentScreen() != consoleScreen {
		return
	}
	now := c.now()
	c.beginShowingLocked(now)
	if osServicesOwnsVideo() {
		return
	}
	// The computer needs time to set its output for the hardware capture
	// again; the capture of a viewer waits as long. The last still is up
	// with its age meanwhile.
	c.agePending = false
	c.renderLocked(now)
	showing := c.showing
	c.ownerTimer = c.afterFunc(hardwareCaptureRestartDelay, func() { c.ownerSettled(showing) })
}

func (c *consolePageState) ownerSettled(showing uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if showing != c.showing || c.mode == ConsolePageOff || nativeInstance.UIGetCurrentScreen() != consoleScreen {
		return
	}
	now := c.now()
	c.beginShowingLocked(now)
	c.requestStillLocked(now, false)
}

// nativeRestarted: the still was in the native process and is gone with it.
func (c *consolePageState) nativeRestarted() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	c.showing++
	c.wanted = 0
	c.view = consoleViewEmpty
	c.haveStill = false
	c.stillForShowing = false
	c.agePending = false
	c.lastWake = time.Time{}
	// The new process starts on its boot screen. The interval starts again,
	// and the home page that comes up gets a whole one.
	c.armRotationLocked()
}

func (c *consolePageState) stopRotationLocked() {
	c.rotateGeneration++
	if c.rotateTimer != nil {
		c.rotateTimer.Stop()
		c.rotateTimer = nil
	}
}

func (c *consolePageState) armRotationLocked() {
	c.startRotationLocked(false)
}

// startRotationLocked starts the time of the page that is up. touched: a
// touch started it, which is a call for each event of the touch panel, so
// the display is not asked which screen is up.
func (c *consolePageState) startRotationLocked(touched bool) {
	c.stopRotationLocked()
	c.homeSeen = false
	if c.mode != ConsolePageRotate || !consoleDisplayLit.Load() {
		return
	}
	c.homeSeen = touched || nativeInstance.UIGetCurrentScreen() == consoleHomeScreen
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
// other screen it waits for the next interval, and so it does on a home
// page that was not up when the interval started.
func (c *consolePageState) rotate(generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.rotateGeneration || c.mode != ConsolePageRotate || !consoleDisplayLit.Load() {
		return
	}
	now := c.now()
	switch screen := nativeInstance.UIGetCurrentScreen(); screen {
	case consoleHomeScreen:
		if c.homeSeen {
			consoleLogger.Debug().Msg("rotation: to the console page")
			c.showLocked(now, false)
		} else {
			consoleLogger.Debug().Msg("rotation waits: the home page was not up for an interval")
		}
	case consoleScreen:
		consoleLogger.Debug().Msg("rotation: to the main screen")
		c.endShowingLocked()
		nativeInstance.SwitchToScreenIf(c.mainScreen(), []string{consoleScreen})
	default:
		consoleLogger.Debug().Str("screen", screen).Msg("rotation waits: another screen is up")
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

// showLocked brings the page up from the home page and says if it is up.
// The page has its texts before the switch; it asks for a still only when
// the switch has happened, and not with stillLater: the caller asks then.
func (c *consolePageState) showLocked(now time.Time, stillLater bool) bool {
	c.beginShowingLocked(now)
	nativeInstance.SwitchToScreenIf(consoleScreen, []string{consoleHomeScreen})
	if screen := nativeInstance.UIGetCurrentScreen(); screen != consoleScreen {
		// Another screen came up meanwhile and the switch did not happen.
		consoleLogger.Debug().Str("screen", screen).Msg("the console page did not come up")
		c.endShowingLocked()
		return false
	}
	if !stillLater {
		c.requestStillLocked(now, false)
	}
	return true
}

// mayWakeLocked: the wake action may be done now.
func (c *consolePageState) mayWakeLocked(now time.Time) bool {
	if c.wakeAction == consoleWakeNone || c.mode == ConsolePageOff || !consoleDisplayLit.Load() {
		return false
	}
	reason := ""
	switch {
	case !c.lastWakeAction.IsZero() && now.Sub(c.lastWakeAction) < consoleWakeActionInterval:
		reason = "one was done a moment ago"
	case c.wakeBusy() != "":
		reason = c.wakeBusy()
	default:
		reason = c.wakeUnready(c.wakeAction)
	}
	if reason != "" {
		consoleLogger.Debug().Str("reason", reason).Msg("no wake action")
		return false
	}
	return true
}

// startWakeLocked does the wake action for the showing that is up, and asks
// for a still when the screen had time to wake, and for one more after
// that. Until the first the page keeps its last still, or says that it
// waits: a still of now would show the blank screen, or no signal.
func (c *consolePageState) startWakeLocked(now time.Time) {
	action := c.wakeAction
	c.lastWakeAction = now
	consoleLogger.Debug().Uint64("showing", c.showing).Int("action", int(action)).Msg("wake action")
	c.run(func() {
		if err := c.wake(action); err != nil {
			consoleLogger.Warn().Err(err).Int("action", int(action)).Msg("the wake action failed")
		}
	})

	if c.view == consoleViewEmpty || c.view == consoleViewNoSignal {
		c.view = consoleViewWaking
	}
	c.wanted = 0
	c.agePending = false
	c.renderLocked(now)
	c.armAgeLocked()

	c.stopWakeLocked()
	generation, showing := c.wakeGeneration, c.showing
	for _, wait := range []time.Duration{consoleWakeSettle, consoleWakeSettle + consoleWakeRefresh} {
		c.wakeTimers = append(c.wakeTimers, c.afterFunc(wait, func() { c.wakeStill(generation, showing) }))
	}
}

func (c *consolePageState) stopWakeLocked() {
	c.wakeGeneration++
	for _, timer := range c.wakeTimers {
		timer.Stop()
	}
	c.wakeTimers = nil
}

// wakeStill asks for one of the stills after a wake action, for the showing
// that the action was done for.
func (c *consolePageState) wakeStill(generation, showing uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.wakeGeneration || showing != c.showing || !c.shownLocked(c.epoch) {
		return
	}
	c.requestStillLocked(c.now(), true)
}

// touchWakeLocked: the display was touched. When the console page is still
// up a moment later, the touch was on it and not a swipe away from it, and
// the screen of the computer is woken. The display is not asked which
// screen is up here: this runs for each event of the touch panel.
func (c *consolePageState) touchWakeLocked() {
	if c.wakeAction == consoleWakeNone || c.mode == ConsolePageOff || c.touchTimer != nil || !consoleDisplayLit.Load() {
		return
	}
	if !c.lastWakeAction.IsZero() && c.now().Sub(c.lastWakeAction) < consoleWakeActionInterval {
		return
	}
	c.touchTimer = c.afterFunc(consoleTouchSettle, c.touchSettled)
}

func (c *consolePageState) touchSettled() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.touchTimer = nil
	if !c.shownLocked(c.epoch) {
		return
	}
	if now := c.now(); c.mayWakeLocked(now) {
		c.startWakeLocked(now)
	}
}

// beginShowingLocked: the page comes up at now, or the backlight has lit it
// again, or the owner of the video changed. This is a new showing. The page
// shows what it showed last until a new still is there.
func (c *consolePageState) beginShowingLocked(now time.Time) {
	c.showing++
	c.wanted = 0
	c.stillForShowing = false
	if osServicesOwnsVideo() {
		c.view = consoleViewUnavailable
	} else if c.view == consoleViewUnavailable || c.view == consoleViewWaking {
		c.restoreStillLocked()
	}
	c.agePending = consoleDisplayLit.Load() && c.view != consoleViewUnavailable
	consoleLogger.Debug().Uint64("showing", c.showing).Bool("lit", consoleDisplayLit.Load()).
		Bool("os_services", c.view == consoleViewUnavailable).Msg("showing begins")
	c.renderLocked(now)
}

// endShowingLocked: the page is no longer shown lit. A request that waits
// is dropped, and one that the worker has taken finds that it is old.
func (c *consolePageState) endShowingLocked() {
	c.showing++
	c.wanted = 0
	c.agePending = false
	c.stopAgeLocked()
	c.stopWakeLocked()
	if c.view == consoleViewWaking {
		c.restoreStillLocked()
	}
}

// requestStillLocked asks for a still for the showing that is up. forced:
// it is a still after a wake action.
func (c *consolePageState) requestStillLocked(now time.Time, forced bool) {
	if !consoleDisplayLit.Load() || osServicesOwnsVideo() {
		return
	}
	c.armAgeLocked()
	c.wanted = c.showing
	c.wantedAt = now
	c.wantedForced = forced
	consoleLogger.Debug().Uint64("showing", c.showing).Bool("after_wake_action", forced).Msg("still wanted")
	if c.working {
		return
	}
	c.working = true
	c.run(c.work)
}

func (c *consolePageState) restoreStillLocked() {
	c.view = consoleViewEmpty
	if c.haveStill {
		c.view = consoleViewStill
	}
}

// shownLocked: the page is up and lit, with the mode on, in the native
// process that has the number epoch. The worker asks this, with the lock
// held, before each step that has an effect outside of it.
func (c *consolePageState) shownLocked(epoch uint64) bool {
	return c.epoch == epoch && c.mode != ConsolePageOff && consoleDisplayLit.Load() &&
		nativeInstance.UIGetCurrentScreen() == consoleScreen
}

type consoleRequest struct {
	showing uint64
	epoch   uint64
	shownAt time.Time
	// forced: a still after a wake action. A person asked for it, so it
	// starts the video also inside consoleWakeInterval. The wake action is
	// done at most once in consoleWakeActionInterval, which bounds these.
	forced bool
}

type consoleCapture struct {
	view  consoleView
	still *native.ConsoleStill
	// keep: the page keeps what it shows.
	keep bool
}

// work serves the requests for a still until none waits.
func (c *consolePageState) work() {
	for {
		c.mu.Lock()
		request := consoleRequest{showing: c.wanted, epoch: c.epoch, shownAt: c.wantedAt, forced: c.wantedForced}
		c.wanted = 0
		c.wantedForced = false
		if request.showing == 0 {
			c.working = false
			c.mu.Unlock()
			return
		}
		c.mu.Unlock()

		result := c.takeStill(request)

		c.mu.Lock()
		c.publishLocked(request, result)
		c.mu.Unlock()
	}
}

// currentLocked: the request is for the showing that is up.
func (c *consolePageState) currentLocked(request consoleRequest) bool {
	return request.showing == c.showing && c.shownLocked(request.epoch)
}

func (c *consolePageState) publishLocked(request consoleRequest, result consoleCapture) {
	// The page went away, the backlight dimmed, the mode went off or the
	// native process is another one: the result is for nobody. A still
	// that was made stays in the native process and never comes up.
	if !c.shownLocked(request.epoch) {
		consoleLogger.Debug().Uint64("showing", request.showing).Msg("the page is not shown any more: the result is dropped")
		return
	}
	now := c.now()
	current := request.showing == c.showing
	owned := osServicesOwnsVideo()
	switch {
	case owned:
		// The message is up, and the hardware capture's frame is not for
		// the page while OS Services has the video.
	case result.still != nil:
		shown, err := nativeInstance.UIConsoleStillShow(result.still.ID)
		if err != nil || !shown {
			consoleLogger.Warn().Err(err).Uint64("showing", request.showing).Uint32("id", result.still.ID).
				Msg("the still is gone: a later one replaced it, or the native process started again")
			break
		}
		consoleLogger.Debug().Uint64("showing", request.showing).Uint32("id", result.still.ID).Bool("for_this_showing", current).
			Int("width", result.still.SourceWidth).Int("height", result.still.SourceHeight).Msg("still shown")
		c.view = consoleViewStill
		c.haveStill = true
		c.stillAt = now
		c.stillWidth = result.still.SourceWidth
		c.stillHeight = result.still.SourceHeight
		// A still of an earlier showing is the last still, with its age:
		// it was not made for the showing that is up.
		c.stillForShowing = current
	case result.keep:
		if c.view == consoleViewWaking {
			// Nothing came of the wait, and nothing is known about the
			// signal: the page shows what it has.
			c.restoreStillLocked()
		}
	default:
		// The video was started and no picture came. That is news for the
		// showing that is up, also when an earlier one asked.
		consoleLogger.Debug().Uint64("showing", request.showing).Msg("no signal")
		c.view = result.view
	}
	if current {
		c.agePending = false
	}
	c.renderLocked(now)
}

func (c *consolePageState) takeStill(request consoleRequest) consoleCapture {
	c.mu.Lock()
	current := c.currentLocked(request)
	c.mu.Unlock()
	log := consoleLogger.With().Uint64("showing", request.showing).Logger()
	if !current || osServicesOwnsVideo() {
		log.Debug().Bool("current", current).Msg("no still: the showing ended, or OS Services has the video")
		return consoleCapture{keep: true}
	}

	// This starts nothing: a frame comes only while the video runs.
	still, err := nativeInstance.VideoConsoleStill(screenshotFrameTimeout)
	if err == nil {
		log.Debug().Uint32("id", still.ID).Msg("frame taken from the running video, no video start")
		return consoleCapture{still: still}
	}
	if !errors.Is(err, native.ErrSnapshotNoFrame) {
		log.Warn().Err(err).Msg("the native process refused the still")
		return consoleCapture{keep: true}
	}

	// No frame: the video is stopped, or the computer sends no picture.
	// The lock is held from the check to the start of the video, so the
	// video does not start for a page that went away, for a dim display or
	// with the mode off.
	c.mu.Lock()
	if !c.currentLocked(request) {
		c.mu.Unlock()
		log.Debug().Msg("no video start: the showing ended")
		return consoleCapture{keep: true}
	}
	if !request.forced && !c.lastWake.IsZero() && request.shownAt.Sub(c.lastWake) < consoleWakeInterval {
		since := request.shownAt.Sub(c.lastWake)
		c.mu.Unlock()
		log.Debug().Dur("since_last_start", since).Dur("limit", consoleWakeInterval).
			Msg("no video start: one start for a still in this time, the page keeps what it shows")
		return consoleCapture{keep: true}
	}
	release, ok := startVideoForStill()
	if !ok {
		// The video was not started: the next showing may try again.
		c.mu.Unlock()
		log.Info().Msg("no video start: a viewer paused the video, or OS Services has it")
		return consoleCapture{keep: true}
	}
	log.Debug().Msg("video started for a still")
	c.lastWake = request.shownAt
	// The last still stays up with its age while the capture starts.
	c.agePending = false
	c.renderLocked(c.now())
	c.mu.Unlock()

	still, err = nativeInstance.VideoConsoleStill(screenshotStartTimeout)
	release()
	switch {
	case err == nil:
		log.Debug().Uint32("id", still.ID).Msg("frame taken after the video start, video released")
		return consoleCapture{still: still}
	case errors.Is(err, native.ErrSnapshotNoFrame):
		log.Debug().Dur("waited", screenshotStartTimeout).Msg("no frame after the video start, video released")
		return consoleCapture{view: consoleViewNoSignal}
	}
	log.Warn().Err(err).Msg("the native process refused the still after the video start")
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
	message := func(title string) {
		n.UpdateLabelIfChanged("console_message_title", title)
		_, _ = n.UIObjHide("console_image")
		_, _ = n.UIObjShow("console_message")
		n.UpdateLabelIfChanged("console_resolution", "")
	}
	switch c.view {
	case consoleViewNoSignal:
		message("No signal")
	case consoleViewUnavailable:
		message("Not available")
	case consoleViewWaking:
		message("Waking...")
	case consoleViewStill:
		_, _ = n.UIObjHide("console_message")
		_, _ = n.UIObjShow("console_image")
		n.UpdateLabelIfChanged("console_resolution", fmt.Sprintf("%d x %d", c.stillWidth, c.stillHeight))
	default:
		_, _ = n.UIObjHide("console_message")
		_, _ = n.UIObjHide("console_image")
		n.UpdateLabelIfChanged("console_resolution", "")
	}
	n.UpdateLabelIfChanged("console_age", c.ageTextLocked(now))
}
