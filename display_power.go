package kvm

import (
	"errors"
	"time"

	"github.com/jetkvm/kvm/internal/sync"
)

// The Advanced menu of the built-in display has an item that switches the
// output of the DC power extension. It names the opposite of what the output
// is, opens a page with a button to hold, and is there only while the state of
// the output is known. The page and the hold are native code (action_power).

const (
	displayPowerScreen = "power_screen"
	displayPowerHint   = "Press and hold for\n5 seconds"
	displayPowerSilent = "No answer from\nthe extension"

	displayPowerPoll = 500 * time.Millisecond
)

var errDisplayPowerNoAnswer = errors.New("the DC power extension did not report the new state")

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
	// busy: a command is on its way and its answer is not in.
	busy bool
	// message: the page says why the last command did not work.
	message    bool
	generation uint64
}

var displayPower = &displayPowerState{}

// lastReadingAt is when the extension last sent a reading, and if that was so
// lately that its state still counts as known.
func (l *dcPowerLink) lastReadingAt() (time.Time, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lastReading, l.broken == nil && l.aliveLocked(time.Now())
}

// dcOutput is the state of the output of the DC power extension, when that
// extension is the active one and has sent a reading lately, with the time of
// that reading.
func dcOutput() (on bool, at time.Time, known bool) {
	link := extPort.dcPower()
	if link == nil {
		return false, time.Time{}, false
	}
	at, known = link.lastReadingAt()
	return getDCState().IsOn, at, known
}

// refresh brings the menu item and its page up to the state of the output.
func (p *displayPowerState) refresh() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refreshLocked()
}

func (p *displayPowerState) refreshLocked() {
	on, _, known := dcOutput()
	view := displayPowerHidden
	if known && on {
		view = displayPowerOutputOn
	} else if known {
		view = displayPowerOutputOff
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
// starts with the item hidden.
func (p *displayPowerState) nativeRestarted() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.shown = displayPowerUnsent
}

// confirm sends the command of a completed hold, the one that the button named.
// It does not wait for the answer.
func (p *displayPowerState) confirm(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy {
		return
	}
	p.busy = true
	p.message = false
	p.generation++
	setDisplayPowerLabel(displayPowerHint)

	go p.send(on)
}

func (p *displayPowerState) send(on bool) {
	displayLogger.Info().Bool("enabled", on).Msg("Setting DC power state from the display")
	asked := time.Now()
	// The path of the web UI's control, with its refusals.
	err := rpcSetDCPowerState(on)
	if err == nil {
		err = awaitDCOutput(on, asked)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.busy = false

	if err == nil {
		leaveDisplayPowerPage()
		p.refreshLocked()
		return
	}

	displayLogger.Warn().Err(err).Bool("enabled", on).Msg("DC power command from the display failed")
	text := "Power off failed"
	if on {
		text = "Power on failed"
	}
	if errors.Is(err, errDisplayPowerNoAnswer) {
		text = displayPowerSilent
	}
	p.message = true
	p.generation++
	generation := p.generation
	setDisplayPowerLabel(text)
	time.AfterFunc(displayPowerMessageTime, func() { p.endMessage(generation) })
}

func (p *displayPowerState) endMessage(generation uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if generation != p.generation {
		return
	}
	p.message = false
	setDisplayPowerLabel(displayPowerHint)
	p.refreshLocked()
	p.leaveIfHiddenLocked()
}

func setDisplayPowerLabel(text string) {
	if _, err := nativeInstance.UIObjSetLabelText("power_label", text); err != nil {
		displayLogger.Debug().Err(err).Msg("failed to update the power page")
	}
}

// awaitDCOutput waits for a reading, sent after asked, that shows the output
// as asked for.
func awaitDCOutput(on bool, asked time.Time) error {
	deadline := time.Now().Add(displayPowerAnswerTimeout)
	for {
		got, at, known := dcOutput()
		if known && got == on && at.After(asked) {
			return nil
		}
		if time.Now().After(deadline) {
			return errDisplayPowerNoAnswer
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// displayPowerEvent takes the events of the power page from the native
// process. It says if the event was one of them.
func displayPowerEvent(event string) bool {
	switch event {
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
