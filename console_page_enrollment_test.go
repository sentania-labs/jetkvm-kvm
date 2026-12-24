package kvm

import (
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/native"
)

// The display of these tests answers the cloud enrollment page too.

func (n *consoleNative) UIGetVar(name string) string {
	if name == native.UIVarCurrentScreen {
		return n.UIGetCurrentScreen()
	}
	return ""
}

func (n *consoleNative) UIObjSetLabelText(name, text string) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	changed := n.labels[name] != text
	n.labels[name] = text
	return changed, nil
}

// useConsolePageWithEnrollment is a display with the console page in the given mode, and a
// cloud that takes an enrollment.
func useConsolePageWithEnrollment(t *testing.T, mode string) *consoleTest {
	t.Helper()
	h := useConsolePage(t, mode)
	// This takes the display and the config for the enrollment; the console page keeps
	// its mode, and gets its display back.
	setupCloudEnrollmentDisplayTest(t)
	nativeInstance = h.native
	h.native.running = true
	return h
}

func (h *consoleTest) enrollmentDisplay() {
	updateCloudEnrollmentDisplay()
	h.drain()
}

func (h *consoleTest) startEnrollment() {
	h.t.Helper()
	startEnrollmentOnDisplay(h.t)
	h.drain()
}

func (h *consoleTest) endEnrollment() {
	h.t.Helper()
	if err := rpcCancelCloudEnrollment(); err != nil {
		h.t.Fatal(err)
	}
	h.enrollmentDisplay()
}

func (h *consoleTest) expectEnrollmentCode(want string) {
	h.t.Helper()
	h.expectLabel(cloudEnrollmentCodeLabel, want)
}

func TestCloudEnrollmentTakesTheDisplayFromTheConsolePage(t *testing.T) {
	for _, mode := range []string{ConsolePageSwipe, ConsolePageRotate} {
		t.Run(mode, func(t *testing.T) {
			h := useConsolePageWithEnrollment(t, mode)
			h.swipeRight()
			h.expectScreen(consoleScreen)
			h.expectPicture()
			h.expectCounts(1, 0, 0)
			asked := h.asks()

			// An enrollment starts while the console page is up: its code takes the
			// display.
			h.startEnrollment()
			h.expectScreen(cloudEnrollmentPage)
			h.expectEnrollmentCode("BCDF-GHJK")

			// While the code shows nothing rotates and no still is taken, and the page
			// is not taken for one that the user left.
			h.advance(10 * time.Minute)
			h.enrollmentDisplay()
			h.expectScreen(cloudEnrollmentPage)
			h.expectEnrollmentCode("BCDF-GHJK")
			h.expectCounts(1, 0, 0)
			if got := h.asks(); got != asked {
				t.Fatalf("the console page asked the capture %d times while the code showed", got-asked)
			}

			// The enrollment ends: the display returns to its main screen, without the
			// code. The network of the test is down, so that is the no-network screen.
			h.endEnrollment()
			h.expectScreen("no_network_screen")
			h.expectEnrollmentCode("")
			h.expectCounts(1, 0, 0)

			// The console page works as before from the home page.
			h.native.setScreen(consoleHomeScreen)
			h.swipeRight()
			h.expectScreen(consoleScreen)
			h.expectCounts(2, 0, 0)
			h.expectPicture()
		})
	}
}

func TestCloudEnrollmentTakesTheDisplayWhileAStillIsOnItsWay(t *testing.T) {
	h := useConsolePageWithEnrollment(t, ConsolePageSwipe)
	h.native.running = false
	// The video is stopped. The enrollment starts while the page waits for a frame.
	h.native.duringStill = func(call int) {
		if call == 1 {
			startEnrollmentOnDisplay(t)
		}
	}
	h.swipeRight()
	h.expectScreen(cloudEnrollmentPage)
	// The console page did not start the video behind the code.
	h.expectCounts(0, 0, 0)
	h.expectShown(0)
}

func TestConsolePageWaitsWhileTheEnrollmentCodeShows(t *testing.T) {
	h := useConsolePageWithEnrollment(t, ConsolePageRotate)

	// The code comes up on the home page.
	h.startEnrollment()
	h.expectScreen(cloudEnrollmentPage)

	// Nothing rotates, and a swipe event that comes late opens nothing.
	h.advance(10 * time.Minute)
	h.page.open()
	h.drain()
	h.enrollmentDisplay()
	h.expectScreen(cloudEnrollmentPage)
	h.expectEnrollmentCode("BCDF-GHJK")
	h.expectCounts(0, 0, 0)
	if asks := h.asks(); asks != 0 {
		t.Fatalf("the console page asked the capture %d times while the code showed", asks)
	}

	// The user leaves the code's page. The rotation goes on, and the enrollment, which
	// still waits, does not take the display back from the console page.
	h.native.setScreen(consoleHomeScreen)
	h.page.touched()
	h.enrollmentDisplay()
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleScreen)
	h.expectCounts(1, 0, 0)
	h.enrollmentDisplay()
	h.expectScreen(consoleScreen)
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleHomeScreen)

	// The enrollment ends while the console page is up: the page stays, and the code
	// is gone.
	h.advance(consoleRotateInterval)
	h.expectScreen(consoleScreen)
	h.endEnrollment()
	h.expectScreen(consoleScreen)
	h.expectEnrollmentCode("")
}

// The enrollment ends while its page is up and the home page comes back. The rotation gives
// that home page a whole interval: the console page does not replace it at once.
func TestConsolePageGivesTheHomePageAfterAnEnrollmentAWholeInterval(t *testing.T) {
	h := useConsolePageWithEnrollment(t, ConsolePageRotate)
	h.native.running = true

	h.advance(consoleRotateInterval - 2*time.Second)
	h.startEnrollment()
	h.expectScreen(cloudEnrollmentPage)

	// The interval ends on the page of the code, and the next one starts there.
	h.advance(2 * time.Second)
	h.expectScreen(cloudEnrollmentPage)
	h.advance(consoleRotateInterval - time.Second)
	h.endEnrollment()
	// The test has no network: the main screen is the page without one. The home page
	// comes up right after it.
	h.expectScreen("no_network_screen")
	h.native.setScreen(consoleHomeScreen)

	h.advance(time.Second)
	h.expectScreen(consoleHomeScreen)
	h.advance(consoleRotateInterval - time.Second)
	h.expectScreen(consoleHomeScreen)
	h.advance(time.Second)
	h.expectScreen(consoleScreen)
	h.expectCounts(1, 0, 0)
}
