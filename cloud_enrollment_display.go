package kvm

import (
	"net/url"
	"sync/atomic"

	"github.com/jetkvm/kvm/internal/native"
	"github.com/jetkvm/kvm/internal/sync"
)

const (
	cloudEnrollmentPage          = "cloud_enrollment_screen"
	cloudEnrollmentCodeLabel     = "cloud_enrollment_code"
	cloudEnrollmentHostLabel     = "cloud_enrollment_host"
	cloudEnrollmentHeadlineLabel = "cloud_enrollment_headline"
	cloudEnrollmentHomeLabel     = "home_info_cloud_code"

	// The line under the headline is the host of the cloud, or the address that asked
	// for a pairing. The display has no cloud to name for a pairing: the configured one
	// is not the one that asked.
	cloudEnrollmentHeadline = "Enter this code at"
	cloudPairingHeadline    = "Cloud code, asked by"
)

// cloudEnrollmentScreenFrom are the screens the enrollment page may replace. A page that
// waits for a press and hold, and the reboot notice, are left alone.
var cloudEnrollmentScreenFrom = []string{
	"home_screen",
	"no_network_screen",
	"menu_screen",
	"menu_advanced_screen",
	"menu_network_screen",
	"about_screen",
	"status_screen",
	// The console page shows no code and waits for no press: the enrollment page takes
	// the display from it. The console page neither rotates nor takes a still meanwhile,
	// because it does both only while its own screen or the home screen is up.
	consoleScreen,
}

var (
	cloudEnrollmentDisplayMu sync.Mutex
	// cloudEnrollmentShown is the user code whose page the running native process was
	// seen to show, until the user leaves the page. Empty means none.
	cloudEnrollmentShown string
	// cloudEnrollmentDismissed is the user code whose page the user left. It is kept when
	// the native process restarts.
	cloudEnrollmentDismissed string
	// cloudEnrollmentPageUp says, without the lock, that cloudEnrollmentShown is set.
	cloudEnrollmentPageUp atomic.Bool
	// cloudEnrollmentTouchQueued says that a touch waits for a look at the page.
	cloudEnrollmentTouchQueued atomic.Bool
)

// cloudEnrollmentDisplayHost is where the user enters the code: the host of the cloud app,
// or of the cloud API when no app URL is set.
func cloudEnrollmentDisplayHost() string {
	for _, raw := range []string{cloudAppURL(), cloudAPIURL()} {
		if parsed, err := url.Parse(raw); err == nil && parsed.Host != "" {
			return parsed.Host
		}
	}
	return ""
}

// cloudEnrollmentDisplayContent is what the page has to show. Without a code there is
// nothing to show. An enrollment can wait for days, so only a new one has the page: after
// that its code is on the home screen alone. An enrollment and a pairing are never pending
// at the same time.
func cloudEnrollmentDisplayContent() (code, headline, line string) {
	if code, isNew := cloudEnrollment.displayCode(); isNew {
		return code, cloudEnrollmentHeadline, cloudEnrollmentDisplayHost()
	}
	if state := cloudPairing.getState(); state.Code != "" {
		return state.Code, cloudPairingHeadline, state.AskedBy
	}
	return "", "", ""
}

// cloudEnrollmentHomeText is what stands before the code on the home screen. A display that is
// upright (0 and 180) has less width.
func cloudEnrollmentHomeText(rotation uint16) string {
	if rotation == 90 || rotation == 270 {
		return "Cloud code: "
	}
	return "Code "
}

// updateCloudEnrollmentHomeLine shows the user code on the home screen for as long as the
// enrollment is pending. The caller holds cloudEnrollmentDisplayMu.
func updateCloudEnrollmentHomeLine() {
	text := ""
	if code, _ := cloudEnrollment.displayCode(); code != "" {
		text = cloudEnrollmentHomeText(config.GetDisplayRotation()) + code
	}
	// Set directly, as on the page: the code must not reach a log.
	if _, err := nativeInstance.UIObjSetLabelText(cloudEnrollmentHomeLabel, text); err != nil && text != "" {
		displayLogger.Warn().Err(err).Msg("failed to update the cloud enrollment code of the home screen")
	}
	if text == "" {
		_, _ = nativeInstance.UIObjHide(cloudEnrollmentHomeLabel)
		_, _ = nativeInstance.UIObjShow("home_info_mac_addr")
		return
	}
	// The home screen has room for three lines. With an IPv6 address the code takes the
	// place of the MAC address.
	if homeInfoShowsIPv6() {
		_, _ = nativeInstance.UIObjHide("home_info_mac_addr")
	} else {
		_, _ = nativeInstance.UIObjShow("home_info_mac_addr")
	}
	_, _ = nativeInstance.UIObjShow(cloudEnrollmentHomeLabel)
}

// homeInfoShowsIPv6 reports that the home screen has a line with an IPv6 address. Tests
// replace it.
var homeInfoShowsIPv6 = func() bool {
	return networkManager != nil && networkManager.IPv6String() != ""
}

// updateCloudEnrollmentDisplay shows the user code while a new enrollment waits for approval,
// or the code of a pending pairing,
// and returns to the main screen when it ends. It shows the page once for each code, so a
// user who leaves the page is not brought back to it.
//
// The native process is asked what it shows, and nothing is done when it restarts: its code
// label is empty then, which is how a page that has to be shown again is told from a page
// the user left.
func updateCloudEnrollmentDisplay() {
	cloudEnrollmentDisplayMu.Lock()
	defer cloudEnrollmentDisplayMu.Unlock()

	// A touch after this point gets its own look at the page.
	cloudEnrollmentTouchQueued.Store(false)

	updateCloudEnrollmentHomeLine()

	userCode, headline, line := cloudEnrollmentDisplayContent()
	if userCode == "" {
		endCloudEnrollmentDisplay()
		return
	}

	// The host is read again on every update: the URL can change while the code is pending.
	nativeInstance.UpdateLabelIfChanged(cloudEnrollmentHeadlineLabel, headline)
	nativeInstance.UpdateLabelIfChanged(cloudEnrollmentHostLabel, line)

	// The screen is read before the label is set. When the label then turns out to be
	// unchanged, both answers came from the process that showed the page.
	screen := nativeInstance.UIGetVar(native.UIVarCurrentScreen)

	// UpdateLabelIfChanged logs the text. The code must not reach a log.
	changed, err := nativeInstance.UIObjSetLabelText(cloudEnrollmentCodeLabel, userCode)
	if err != nil {
		// What the process holds is not known: the next display update finds out.
		setCloudEnrollmentShown("")
		displayLogger.Warn().Err(err).Msg("failed to update the cloud enrollment code")
		return
	}
	if changed {
		// The process did not hold this code: the code is new, or the process restarted
		// with an empty page. It has not shown this code.
		setCloudEnrollmentShown("")
	}

	if userCode == cloudEnrollmentDismissed {
		return
	}
	cloudEnrollmentDismissed = ""

	if cloudEnrollmentShown == userCode {
		if screen != "" && screen != cloudEnrollmentPage {
			// The user left the page.
			cloudEnrollmentDismissed = userCode
			setCloudEnrollmentShown("")
		}
		return
	}

	nativeInstance.SwitchToScreenIf(cloudEnrollmentPage, cloudEnrollmentScreenFrom)
	if nativeInstance.UIGetVar(native.UIVarCurrentScreen) != cloudEnrollmentPage {
		// A page that must not be replaced is open, or the switch failed. The code is not
		// recorded as shown: the next display update tries again.
		return
	}
	setCloudEnrollmentShown(userCode)
	noticeDisplay("cloud_enrollment")
}

// endCloudEnrollmentDisplay removes the code and leaves the page. It keeps no record of
// what it did: every display update without a pending code repeats both steps, so a step
// that failed is tried again, and the code is not left on a page whatever happened to the
// native process. The caller holds cloudEnrollmentDisplayMu.
func endCloudEnrollmentDisplay() {
	// Without a code on record this is the repeat that most updates are: not a warning.
	failed := displayLogger.Debug()
	if cloudEnrollmentShown != "" || cloudEnrollmentDismissed != "" {
		failed = displayLogger.Warn()
	}
	setCloudEnrollmentShown("")
	cloudEnrollmentDismissed = ""

	if _, err := nativeInstance.UIObjSetLabelText(cloudEnrollmentCodeLabel, ""); err != nil {
		failed.Err(err).Msg("failed to remove the cloud enrollment code")
	}

	// The page is left even when the label was not cleared.
	mainScreen := "no_network_screen"
	if networkManager != nil && networkManager.IsUp() {
		mainScreen = "home_screen"
	}
	nativeInstance.SwitchToScreenIf(mainScreen, []string{cloudEnrollmentPage})
}

// setCloudEnrollmentShown records the code on the display. The caller holds
// cloudEnrollmentDisplayMu.
func setCloudEnrollmentShown(userCode string) {
	cloudEnrollmentShown = userCode
	cloudEnrollmentPageUp.Store(userCode != "")
}

// cloudEnrollmentDisplayTouched is called for every touch event. A touch is how the user
// leaves the page, so the page is looked at right away: a native restart long after the
// touch must not bring the user back to a page they left.
func cloudEnrollmentDisplayTouched() {
	if !cloudEnrollmentPageUp.Load() || !cloudEnrollmentTouchQueued.CompareAndSwap(false, true) {
		return
	}
	if !startDisplayUpdate(updateCloudEnrollmentDisplay) {
		cloudEnrollmentTouchQueued.Store(false)
	}
}
