package kvm

import (
	"errors"
	"sync/atomic"
	"time"

	"github.com/jetkvm/kvm/internal/sync"
)

// The Advanced menu of the built-in display has an item that switches the
// output of the DC power extension. It names the opposite of what the output
// is, opens a page with a button to hold, and is there only while the state of
// the output is known. The page and the hold are native code (action_power).
//
// The command cuts the power of a computer, so it is sent only for what the
// person saw: the native process says when a hold begins, and the command of a
// completed hold goes to the link and for the state of that moment, or not at
// all.

const (
	displayPowerScreen = "power_screen"
	displayPowerSilent = "No answer from\nthe extension"

	displayPowerPoll = 500 * time.Millisecond
)

var (
	errDisplayPowerNoAnswer = errors.New("the DC power extension did not report the new state")
	errDisplayPowerChanged  = errors.New("the state of the output changed or became unknown during the hold")
)

var (
	// displayPowerAnswerTimeout bounds the wait for a reading that shows
	// what was asked for. The extension sends about one a second.
	displayPowerAnswerTimeout = 3 * time.Second
	// displayPowerMessageTime is how long the page says why it did not work.
	displayPowerMessageTime = 4 * time.Second
)

type displayPowerView int

const (
	// displayPowerUnsent: the display was told nothing yet.
	displayPowerUnsent displayPowerView = iota
	displayPowerHidden
	displayPowerOutputOn
	displayPowerOutputOff
)

type displayPowerState struct {
	mu    sync.Mutex
	shown displayPowerView
	// link is the one whose state the item shows.
	link *dcPowerLink
	// armed is what the person saw when the hold under way began.
	armed *displayPowerArm
	// busy: a command is on its way and its answer is not in.
	busy bool
	// message: the page says why the last command did not work. messageLink
	// is the link in use when it began to, and messageTimer ends it.
	message      bool
	messageLink  *dcPowerLink
	messageTimer *time.Timer
	generation   uint64

	// sending counts the commands on their way. closed: nothing that was
	// started before does anything any more.
	sending sync.WaitGroup
	closed  bool

	// dim: the display is not fully lit. dimShown is what the native
	// process was told, nil when nothing.
	dim      atomic.Bool
	dimShown *bool
}

type displayPowerArm struct {
	link *dcPowerLink
	// view is what the item showed.
	view displayPowerView
	at   time.Time
}

var displayPower = &displayPowerState{}

// lastReadingAt is when the extension last sent a reading, and if that was so
// lately that its state still counts as known.
func (l *dcPowerLink) lastReadingAt() (time.Time, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastReading, l.broken == nil && l.aliveLocked(time.Now())
}

// dcOutput is the state of the output of the DC power extension behind link,
// with the time of the last reading. It is not known when the link is not the
// one in use or has sent no reading lately.
func dcOutput(link *dcPowerLink) (view displayPowerView, at time.Time) {
	if link == nil {
		return displayPowerHidden, time.Time{}
	}
	at, known := link.lastReadingAt()
	on := getDCState().IsOn
	// Looked at last: the state is that of the link only while it is in use.
	if !known || extPort.dcPower() != link {
		return displayPowerHidden, at
	}
	if on {
		return displayPowerOutputOn, at
	}
	return displayPowerOutputOff, at
}

// refresh brings the menu item and its page up to the state of the output.
func (p *displayPowerState) refresh() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refreshLocked()
}

func (p *displayPowerState) refreshLocked() {
	p.refreshDimLocked()

	link := extPort.dcPower()
	view, _ := dcOutput(link)
	if link != p.link {
		p.link = link
		p.armed = nil
	}
	// A message about another link has had its day.
	if p.message && link != p.messageLink {
		p.stopMessageLocked()
		showDisplayPowerMessage("")
		p.leaveIfHiddenLocked()
	}
	if view == p.shown {
		return
	}
	if err := showDisplayPower(view); err != nil {
		// Tried again at the next look.
		displayLogger.Debug().Err(err).Msg("failed to update the power item")
		p.shown = displayPowerUnsent
		return
	}
	p.shown = view
	p.leaveIfHiddenLocked()
}

// leaveIfHiddenLocked leaves the power page when the state of the output is
// not known: the page has nothing to offer then. It stays while it waits for an
// answer or says that none came.
func (p *displayPowerState) leaveIfHiddenLocked() {
	if p.shown == displayPowerHidden && !p.busy && !p.message {
		leaveDisplayPowerPage()
	}
}

// refreshDimLocked tells the page if the display is fully lit: no hold is good
// on a display that is not.
func (p *displayPowerState) refreshDimLocked() {
	dim := p.dim.Load()
	// The backlight may be set before there is a display to tell.
	if nativeInstance == nil {
		return
	}
	if p.dimShown != nil && *p.dimShown == dim {
		return
	}
	change := nativeInstance.UIObjClearState
	if dim {
		change = nativeInstance.UIObjAddState
	}
	if _, err := change("power_button", "LV_STATE_USER_2"); err != nil {
		displayLogger.Debug().Err(err).Msg("failed to update the power page")
		p.dimShown = nil
		return
	}
	p.dimShown = &dim
}

// backlight takes whether the display is fully lit.
func (p *displayPowerState) backlight(lit bool) {
	if p.dim.Swap(!lit) == !lit {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !lit {
		p.armed = nil
	}
	p.refreshDimLocked()
}

// showDisplayPower writes the item and its page. action_power reads the text
// of the button to know which command a hold is for.
func showDisplayPower(view displayPowerView) error {
	if view == displayPowerHidden {
		_, err := nativeInstance.UIObjHide("menu_btn_advanced_power")
		return err
	}

	item, button := "Power off", "Hold to power off"
	if view == displayPowerOutputOff {
		item, button = "Power on", "Hold to power on"
	}
	for _, label := range [][2]string{
		{"menu_btn_advanced_power_label", item},
		{"power_header_label", item},
		{"power_button_label", button},
	} {
		if _, err := nativeInstance.UIObjSetLabelText(label[0], label[1]); err != nil {
			return err
		}
	}
	_, err := nativeInstance.UIObjShow("menu_btn_advanced_power")
	return err
}

func leaveDisplayPowerPage() {
	nativeInstance.SwitchToScreenIf("menu_advanced_screen", []string{displayPowerScreen})
}

// nativeRestarted forgets what the display was told: a new native process
// starts with the item hidden and no message.
func (p *displayPowerState) nativeRestarted() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.shown = displayPowerUnsent
	p.dimShown = nil
	p.armed = nil
	p.stopMessageLocked()
}

// stopMessageLocked forgets the message and stops its timer. A timer that has
// fired already finds another generation and does nothing.
func (p *displayPowerState) stopMessageLocked() {
	if p.messageTimer != nil {
		p.messageTimer.Stop()
		p.messageTimer = nil
	}
	p.message = false
	p.generation++
}

// close ends what the state has under way: it returns when no timer and no
// command of it will look at the link or the display again.
func (p *displayPowerState) close() {
	p.mu.Lock()
	p.closed = true
	p.stopMessageLocked()
	p.mu.Unlock()
	p.sending.Wait()
}

// hold notes what the person sees as a hold begins.
func (p *displayPowerState) hold() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed = nil
	if p.busy || p.message || p.dim.Load() {
		return
	}
	view, _ := dcOutput(p.link)
	if view == displayPowerHidden || view != p.shown {
		return
	}
	p.armed = &displayPowerArm{link: p.link, view: view, at: time.Now()}
}

// confirm sends the command of a completed hold, the one that the button named.
// It does not wait for the answer.
func (p *displayPowerState) confirm(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy {
		return
	}
	armed := p.armed
	p.armed = nil

	// The same link, still known, with a reading from the time of the hold,
	// and still in the state that the person saw and asked to change.
	wanted := displayPowerOutputOn
	if on {
		wanted = displayPowerOutputOff
	}
	ok := armed != nil && armed.view == wanted
	if ok {
		view, at := dcOutput(armed.link)
		ok = view == armed.view && at.After(armed.at)
	}
	if !ok {
		p.failLocked(on, errDisplayPowerChanged)
		return
	}

	p.busy = true
	p.sending.Add(1)
	go p.send(armed.link, on)
}

func (p *displayPowerState) send(link *dcPowerLink, on bool) {
	defer p.sending.Done()
	displayLogger.Info().Bool("enabled", on).Msg("Setting DC power state from the display")
	asked := time.Now()
	// As the web UI's control sends it, with the same refusals, but to the
	// link that the person saw and to no other.
	err := link.send(dcPowerCommand(on))
	if err == nil {
		err = awaitDCOutput(link, on, asked)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.busy = false
	if p.closed {
		return
	}

	if err == nil {
		leaveDisplayPowerPage()
		p.refreshLocked()
		return
	}
	p.failLocked(on, err)
}

// failLocked says on the page why the command did not work. No hold is good
// while it does.
func (p *displayPowerState) failLocked(on bool, err error) {
	displayLogger.Warn().Err(err).Bool("enabled", on).Msg("DC power command from the display failed")
	text := "Power off failed"
	if on {
		text = "Power on failed"
	}
	if errors.Is(err, errDisplayPowerNoAnswer) {
		text = displayPowerSilent
	}
	p.stopMessageLocked()
	p.message = true
	p.messageLink = extPort.dcPower()
	generation := p.generation
	showDisplayPowerMessage(text)
	p.messageTimer = time.AfterFunc(displayPowerMessageTime, func() { p.endMessage(generation) })
}

func (p *displayPowerState) endMessage(generation uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if generation != p.generation {
		return
	}
	p.stopMessageLocked()
	showDisplayPowerMessage("")
	p.refreshLocked()
	p.leaveIfHiddenLocked()
}

// showDisplayPowerMessage puts the message in the place of the hold's prompt,
// which the native code writes; "" puts the prompt back.
func showDisplayPowerMessage(text string) {
	show, hide := "power_message", "power_label"
	var err error
	if text == "" {
		show, hide = hide, show
	} else {
		_, err = nativeInstance.UIObjSetLabelText("power_message", text)
	}
	if err == nil {
		_, err = nativeInstance.UIObjHide(hide)
	}
	if err == nil {
		_, err = nativeInstance.UIObjShow(show)
	}
	if err != nil {
		displayLogger.Debug().Err(err).Msg("failed to update the power page")
	}
}

// awaitDCOutput waits for a reading of link, sent after asked, that shows the
// output as asked for. A reading of another link is no answer.
func awaitDCOutput(link *dcPowerLink, on bool, asked time.Time) error {
	want := displayPowerOutputOff
	if on {
		want = displayPowerOutputOn
	}
	deadline := time.Now().Add(displayPowerAnswerTimeout)
	for {
		view, at := dcOutput(link)
		if view == want && at.After(asked) {
			return nil
		}
		if extPort.dcPower() != link || time.Now().After(deadline) {
			return errDisplayPowerNoAnswer
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// displayPowerEvent takes the events of the power page from the native
// process. It says if the event was one of them.
func displayPowerEvent(event string) bool {
	switch event {
	case "dcPowerHold":
		displayPower.hold()
	case "dcPowerOn":
		displayPower.confirm(true)
	case "dcPowerOff":
		displayPower.confirm(false)
	default:
		return false
	}
	return true
}

func startDisplayPower() {
	go func() {
		ticker := time.NewTicker(displayPowerPoll)
		defer ticker.Stop()
		for range ticker.C {
			displayPower.refresh()
		}
	}()
}
