package kvm

import (
	"bytes"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/native"
	"github.com/rs/zerolog"
)

// enrollmentDisplayNative is a display that keeps its labels and its screen.
type enrollmentDisplayNative struct {
	native.EmptyNativeInterface
	mu     sync.Mutex
	screen string
	labels map[string]string
	hidden map[string]bool
	// logged are the texts that went through a call that logs them.
	logged   []string
	labelErr error
	// switchFails makes the display ignore a screen switch, as when the call does not
	// reach the native process.
	switchFails bool
}

func (n *enrollmentDisplayNative) UIObjSetLabelText(objName string, text string) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.labelErr != nil {
		return false, n.labelErr
	}
	changed := n.labels[objName] != text
	n.labels[objName] = text
	return changed, nil
}

func (n *enrollmentDisplayNative) UIObjHide(objName string) (bool, error) {
	return true, n.setHidden(objName, true)
}

func (n *enrollmentDisplayNative) UIObjShow(objName string) (bool, error) {
	return true, n.setHidden(objName, false)
}

func (n *enrollmentDisplayNative) setHidden(objName string, hidden bool) error {
	n.set(func(n *enrollmentDisplayNative) {
		if n.hidden == nil {
			n.hidden = map[string]bool{}
		}
		n.hidden[objName] = hidden
	})
	return nil
}

func (n *enrollmentDisplayNative) UpdateLabelIfChanged(objName string, newText string) {
	n.mu.Lock()
	n.logged = append(n.logged, newText)
	n.mu.Unlock()
	_, _ = n.UIObjSetLabelText(objName, newText)
}

func (n *enrollmentDisplayNative) UIGetVar(name string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if name == native.UIVarCurrentScreen {
		return n.screen
	}
	return ""
}

func (n *enrollmentDisplayNative) SwitchToScreenIf(screenName string, shouldSwitch []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.switchFails {
		return
	}
	if n.screen == screenName || (len(shouldSwitch) > 0 && !slices.Contains(shouldSwitch, n.screen)) {
		return
	}
	n.screen = screenName
}

func (n *enrollmentDisplayNative) set(change func(n *enrollmentDisplayNative)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	change(n)
}

func (n *enrollmentDisplayNative) setScreen(screen string) {
	n.set(func(n *enrollmentDisplayNative) { n.screen = screen })
}

// restart is what a restarted native process looks like: an empty page behind the home
// screen.
func (n *enrollmentDisplayNative) restart() {
	n.set(func(n *enrollmentDisplayNative) { n.screen, n.labels = "home_screen", map[string]string{} })
}

func (n *enrollmentDisplayNative) label(objName string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.labels[objName]
}

func (n *enrollmentDisplayNative) shows(screen, code string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.screen == screen && n.labels["cloud_enrollment_code"] == code
}

func (n *enrollmentDisplayNative) expect(t *testing.T, screen, code string) {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.screen != screen {
		t.Fatalf("the display shows %q, want %q", n.screen, screen)
	}
	if got := n.labels["cloud_enrollment_code"]; got != code {
		t.Fatalf("the code label is %q, want %q", got, code)
	}
}

// expectSoon waits for a display that is updated by the hooks.
func (n *enrollmentDisplayNative) expectSoon(t *testing.T, screen, code string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !n.shows(screen, code) {
		time.Sleep(5 * time.Millisecond)
	}
	n.expect(t, screen, code)
}

func resetCloudEnrollmentDisplay() {
	cloudEnrollmentDisplayMu.Lock()
	defer cloudEnrollmentDisplayMu.Unlock()
	setCloudEnrollmentShown("")
	cloudEnrollmentDismissed = ""
}

// setupCloudEnrollmentDisplayTest gives the enrollment a fake cloud and a fake display on
// its main screen. The display is not inited, so only the test updates it.
func setupCloudEnrollmentDisplayTest(t *testing.T) (*fakeEnrollmentCloud, *enrollmentDisplayNative) {
	t.Helper()
	useBacklightTestState(t, false, windowsAroundNow(false, false))
	f := setupCloudEnrollmentTest(t)
	config.DisplayMaxBrightness = 64

	display := &enrollmentDisplayNative{screen: "no_network_screen", labels: map[string]string{}}
	previousNative := nativeInstance
	nativeInstance = display
	resetCloudEnrollmentDisplay()
	t.Cleanup(func() {
		nativeInstance = previousNative
		resetCloudEnrollmentDisplay()
	})
	return f, display
}

// setupLiveCloudEnrollmentDisplayTest also inits the display, so it is updated by the
// hooks and not by the test.
func setupLiveCloudEnrollmentDisplayTest(t *testing.T) (*fakeEnrollmentCloud, *enrollmentDisplayNative) {
	t.Helper()
	f, display := setupCloudEnrollmentDisplayTest(t)
	setDisplayInited(true)
	t.Cleanup(func() {
		// No update is started after this, and the running ones end before the display
		// and the config of the test are taken away.
		setDisplayInited(false)
		displayUpdates.Wait()
	})
	return f, display
}

func setDisplayInited(inited bool) {
	displayUpdateLock.Lock()
	defer displayUpdateLock.Unlock()
	displayInited = inited
}

func startEnrollmentOnDisplay(t *testing.T) {
	t.Helper()
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	updateCloudEnrollmentDisplay()
}

// nativeRestartedOnDisplay is a native restart as the display sees it, with the display
// update that follows it.
func nativeRestartedOnDisplay(display *enrollmentDisplayNative) {
	display.restart()
	configureDisplayOnNativeRestart()
	updateCloudEnrollmentDisplay()
}

func TestCloudEnrollmentDisplayShowsThePendingCode(t *testing.T) {
	_, display := setupCloudEnrollmentDisplayTest(t)
	config.CloudAppURL = "https://app.example.com/devices"

	updateCloudEnrollmentDisplay()
	display.expect(t, "no_network_screen", "")

	startEnrollmentOnDisplay(t)
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")
	if host := display.label("cloud_enrollment_host"); host != "app.example.com" {
		t.Fatalf("the host label is %q, want the host of the cloud app", host)
	}
}

func TestCloudEnrollmentDisplayHost(t *testing.T) {
	previousConfig := config
	t.Cleanup(func() { config = previousConfig })

	for _, c := range []struct{ appURL, cloudURL, want string }{
		{"https://app.example.com", "https://api.example.com", "app.example.com"},
		{"https://app.example.com:8443/path", "https://api.example.com", "app.example.com:8443"},
		{"", "https://api.example.com/v1", "api.example.com"},
		{"not a url", "https://api.example.com", "api.example.com"},
		{"", "", ""},
	} {
		config = &Config{CloudAppURL: c.appURL, CloudURL: c.cloudURL}
		if got := cloudEnrollmentDisplayHost(); got != c.want {
			t.Errorf("app %q, cloud %q: host %q, want %q", c.appURL, c.cloudURL, got, c.want)
		}
	}
}

func TestCloudEnrollmentDisplayWakesTheBacklight(t *testing.T) {
	setupCloudEnrollmentDisplayTest(t)
	config.DisplayDimAfterSec = 120
	config.DisplayOffAfterSec = 1800

	backlightLock.Lock()
	backlightWokeAt = time.Now().Add(-time.Hour)
	backlightLock.Unlock()
	if level := backlightLevelAfterTimer(); level != 0 {
		t.Fatalf("the idle display has brightness %d, want 0", level)
	}

	startEnrollmentOnDisplay(t)
	if level := backlightLevelAfterTimer(); level != 64 {
		t.Fatalf("a pending enrollment gave brightness %d, want 64", level)
	}
}

func TestCloudEnrollmentDisplayReturnsWhenTheEnrollmentEnds(t *testing.T) {
	approved := approvedAnswer("device-token", "audience:subject")
	for name, c := range map[string]struct {
		answers []fakeEnrollmentAnswer
		end     func()
		want    CloudEnrollmentStatus
	}{
		"approved":  {answers: approved, want: CloudEnrollmentApproved},
		"rejected":  {answers: []fakeEnrollmentAnswer{{http.StatusOK, map[string]any{"status": "rejected"}}}, want: CloudEnrollmentRejected},
		"failed":    {answers: []fakeEnrollmentAnswer{{http.StatusNotFound, nil}}, want: CloudEnrollmentFailed},
		"cancelled": {end: func() { _ = rpcCancelCloudEnrollment() }, want: CloudEnrollmentIdle},
	} {
		t.Run(name, func(t *testing.T) {
			f, display := setupCloudEnrollmentDisplayTest(t)
			// The poll waits until the code is on the display.
			f.pollBlock = make(chan struct{})
			if c.answers != nil {
				f.answers = c.answers
			}

			startEnrollmentOnDisplay(t)
			display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")

			close(f.pollBlock)
			if c.end != nil {
				c.end()
			}
			waitForEnrollmentStatus(t, c.want)
			updateCloudEnrollmentDisplay()
			display.expect(t, "no_network_screen", "")
		})
	}
}

func TestCloudEnrollmentDisplayReturnsWhenTheEnrollmentExpires(t *testing.T) {
	f, display := setupCloudEnrollmentDisplayTest(t)
	f.lifetime = 300 * time.Millisecond

	startEnrollmentOnDisplay(t)
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")

	waitForEnrollmentStatus(t, CloudEnrollmentExpired)
	updateCloudEnrollmentDisplay()
	display.expect(t, "no_network_screen", "")
}

func TestCloudEnrollmentDisplayLetsTheUserLeaveThePage(t *testing.T) {
	_, display := setupCloudEnrollmentDisplayTest(t)

	startEnrollmentOnDisplay(t)
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")

	// A display update for another reason keeps the page.
	updateDisplay()
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")

	// The back caret and the swipe load the main screen. Later updates leave the user there.
	display.setScreen("no_network_screen")
	updateDisplay()
	display.expect(t, "no_network_screen", "BCDF-GHJK")
	if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentPending {
		t.Fatalf("leaving the page made the enrollment %q", state.Status)
	}

	// When it ends, a user who is on another page stays there.
	display.setScreen("menu_screen")
	_ = rpcCancelCloudEnrollment()
	updateCloudEnrollmentDisplay()
	display.expect(t, "menu_screen", "")
}

func TestCloudEnrollmentDisplayLeavesAHoldPageAlone(t *testing.T) {
	_, display := setupCloudEnrollmentDisplayTest(t)
	display.setScreen("reset_config_screen")

	startEnrollmentOnDisplay(t)
	display.expect(t, "reset_config_screen", "BCDF-GHJK")
	updateCloudEnrollmentDisplay()
	display.expect(t, "reset_config_screen", "BCDF-GHJK")

	// The page was not shown, so the code is still to be shown when the user leaves the
	// hold page.
	display.setScreen("menu_screen")
	updateCloudEnrollmentDisplay()
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")
}

func TestCloudEnrollmentDisplayHostFollowsTheConfiguredURL(t *testing.T) {
	_, display := setupCloudEnrollmentDisplayTest(t)
	config.CloudAppURL = "https://app.example.com"

	startEnrollmentOnDisplay(t)
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")

	config.CloudAppURL = "https://console.example.net:8443"
	updateCloudEnrollmentDisplay()
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")
	if host := display.label("cloud_enrollment_host"); host != "console.example.net:8443" {
		t.Fatalf("the host label is %q, want the host of the new cloud app URL", host)
	}

	// It also follows the URL for a user who left the page.
	display.setScreen("no_network_screen")
	updateCloudEnrollmentDisplay()
	config.CloudAppURL = "https://app.example.org"
	updateCloudEnrollmentDisplay()
	display.expect(t, "no_network_screen", "BCDF-GHJK")
	if host := display.label("cloud_enrollment_host"); host != "app.example.org" {
		t.Fatalf("the host label is %q, want the host of the new cloud app URL", host)
	}
}

func TestCloudEnrollmentDisplayShowsTheCodeOfANewEnrollment(t *testing.T) {
	f, display := setupCloudEnrollmentDisplayTest(t)

	startEnrollmentOnDisplay(t)
	display.setScreen("home_screen")

	// The display did not see the first enrollment end before the second one started.
	_ = rpcCancelCloudEnrollment()
	f.mu.Lock()
	f.userCode = "LMNP-QRST"
	f.mu.Unlock()
	startEnrollmentOnDisplay(t)
	display.expect(t, cloudEnrollmentPage, "LMNP-QRST")
}

func TestCloudEnrollmentDisplayTriesAgainAfterAFailedUpdate(t *testing.T) {
	_, display := setupCloudEnrollmentDisplayTest(t)
	display.labelErr = errors.New("native process is not running")

	startEnrollmentOnDisplay(t)
	display.expect(t, "no_network_screen", "")

	display.set(func(n *enrollmentDisplayNative) { n.labelErr = nil })
	updateCloudEnrollmentDisplay()
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")
}

func TestCloudEnrollmentDisplayLeavesThePageWhenTheLabelIsNotCleared(t *testing.T) {
	_, display := setupCloudEnrollmentDisplayTest(t)

	startEnrollmentOnDisplay(t)
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")

	// The code cannot be removed, so at least the page that shows it is left.
	display.set(func(n *enrollmentDisplayNative) { n.labelErr = errors.New("native process is not running") })
	_ = rpcCancelCloudEnrollment()
	updateCloudEnrollmentDisplay()
	display.expect(t, "no_network_screen", "BCDF-GHJK")

	display.set(func(n *enrollmentDisplayNative) { n.labelErr = nil })
	updateCloudEnrollmentDisplay()
	display.expect(t, "no_network_screen", "")
}

func TestCloudEnrollmentDisplayTriesAgainToLeaveThePage(t *testing.T) {
	_, display := setupCloudEnrollmentDisplayTest(t)

	startEnrollmentOnDisplay(t)
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")

	display.set(func(n *enrollmentDisplayNative) { n.switchFails = true })
	_ = rpcCancelCloudEnrollment()
	updateCloudEnrollmentDisplay()
	display.expect(t, cloudEnrollmentPage, "")

	display.set(func(n *enrollmentDisplayNative) { n.switchFails = false })
	updateCloudEnrollmentDisplay()
	display.expect(t, "no_network_screen", "")
}

func TestCloudEnrollmentDisplayTriesAgainToShowThePage(t *testing.T) {
	_, display := setupCloudEnrollmentDisplayTest(t)

	display.set(func(n *enrollmentDisplayNative) { n.switchFails = true })
	startEnrollmentOnDisplay(t)
	display.expect(t, "no_network_screen", "BCDF-GHJK")

	display.set(func(n *enrollmentDisplayNative) { n.switchFails = false })
	updateCloudEnrollmentDisplay()
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")
}

func TestCloudEnrollmentDisplayShowsTheCodeAgainAfterANativeRestart(t *testing.T) {
	_, display := setupCloudEnrollmentDisplayTest(t)

	startEnrollmentOnDisplay(t)
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")

	nativeRestartedOnDisplay(display)
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")

	// The page is the user's to leave again.
	display.setScreen("home_screen")
	updateCloudEnrollmentDisplay()
	updateCloudEnrollmentDisplay()
	display.expect(t, "home_screen", "BCDF-GHJK")
}

func TestCloudEnrollmentDisplayKeepsADismissedCodeAwayAfterANativeRestart(t *testing.T) {
	_, display := setupCloudEnrollmentDisplayTest(t)

	startEnrollmentOnDisplay(t)
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")

	// The user leaves the page, and a display update sees it.
	display.setScreen("no_network_screen")
	updateCloudEnrollmentDisplay()

	nativeRestartedOnDisplay(display)
	display.expect(t, "home_screen", "BCDF-GHJK")
	nativeRestartedOnDisplay(display)
	display.expect(t, "home_screen", "BCDF-GHJK")

	// When it ends, the code is removed from the page nobody looks at.
	_ = rpcCancelCloudEnrollment()
	updateCloudEnrollmentDisplay()
	display.expect(t, "home_screen", "")
}

// The restart is handled on its own goroutine, so a display update can reach the new
// process first. An enrollment that ended still leaves the page and takes its code along.
func TestCloudEnrollmentDisplayEndsAfterALateNativeRestartHandling(t *testing.T) {
	_, display := setupCloudEnrollmentDisplayTest(t)

	// The process restarts, and a display update writes the code of a new enrollment
	// into it before the restart is handled.
	display.restart()
	startEnrollmentOnDisplay(t)
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")

	_ = rpcCancelCloudEnrollment()
	configureDisplayOnNativeRestart()
	updateCloudEnrollmentDisplay()
	display.expect(t, "no_network_screen", "")
}

// A touch is how the user leaves the page. It is noticed at once, so a native restart
// with no display update in between does not bring the page back.
func TestCloudEnrollmentDisplayNoticesATouchThatLeavesThePage(t *testing.T) {
	_, display := setupLiveCloudEnrollmentDisplayTest(t)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	display.expectSoon(t, cloudEnrollmentPage, "BCDF-GHJK")
	displayUpdates.Wait()

	// A touch that stays on the page changes nothing.
	cloudEnrollmentDisplayTouched()
	displayUpdates.Wait()
	display.restart()
	configureDisplayOnNativeRestart()
	display.expectSoon(t, cloudEnrollmentPage, "BCDF-GHJK")
	displayUpdates.Wait()

	display.setScreen("no_network_screen")
	cloudEnrollmentDisplayTouched()
	displayUpdates.Wait()

	display.restart()
	configureDisplayOnNativeRestart()
	displayUpdates.Wait()
	display.expect(t, "no_network_screen", "BCDF-GHJK")
}

// The next two tests do not update the display themselves: they fail when the enrollment
// state or the native restart no longer leads to a display update.
func TestCloudEnrollmentStateChangeUpdatesTheDisplay(t *testing.T) {
	_, display := setupLiveCloudEnrollmentDisplayTest(t)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	display.expectSoon(t, cloudEnrollmentPage, "BCDF-GHJK")

	_ = rpcCancelCloudEnrollment()
	display.expectSoon(t, "no_network_screen", "")
}

func TestNativeRestartShowsTheCloudEnrollmentCodeAgain(t *testing.T) {
	_, display := setupLiveCloudEnrollmentDisplayTest(t)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	display.expectSoon(t, cloudEnrollmentPage, "BCDF-GHJK")
	displayUpdates.Wait()

	display.restart()
	configureDisplayOnNativeRestart()
	display.expectSoon(t, cloudEnrollmentPage, "BCDF-GHJK")
}

func TestCloudEnrollmentDisplayKeepsTheCodeOutOfTheLog(t *testing.T) {
	f, display := setupCloudEnrollmentDisplayTest(t)
	f.pollBlock = make(chan struct{})
	f.answers = []fakeEnrollmentAnswer{{http.StatusNotFound, nil}}

	var logged bytes.Buffer
	previousDisplayLogger, previousCloudLogger := displayLogger, cloudLogger
	logger := zerolog.New(&logged).Level(zerolog.TraceLevel)
	displayLogger, cloudLogger = &logger, &logger
	t.Cleanup(func() { displayLogger, cloudLogger = previousDisplayLogger, previousCloudLogger })

	// A display that refuses the label is the one case that logs.
	display.labelErr = errors.New("native process is not running")
	startEnrollmentOnDisplay(t)
	display.set(func(n *enrollmentDisplayNative) { n.labelErr = nil })
	updateCloudEnrollmentDisplay()
	display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")

	close(f.pollBlock)
	waitForEnrollmentStatus(t, CloudEnrollmentFailed)
	updateCloudEnrollmentDisplay()
	expectPollEnded(t)

	if !strings.Contains(logged.String(), "failed to update the cloud enrollment code") {
		t.Fatalf("the refused label was not logged: %s", logged.String())
	}
	if strings.Contains(logged.String(), "BCDF") {
		t.Fatalf("the log holds the code: %s", logged.String())
	}
	display.mu.Lock()
	defer display.mu.Unlock()
	for _, text := range display.logged {
		if strings.Contains(text, "BCDF") {
			t.Fatalf("the code went through a call that logs its text: %q", text)
		}
	}
}
