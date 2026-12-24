package native

import (
	"slices"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// UIVarCurrentScreen is a read-only variable that is not in the UI project: the name of
// the screen on the display. It is empty when the screen has no name.
const UIVarCurrentScreen = "current_screen"

func (n *Native) setUIVars() {
	uiSetVar("app_version", n.appVersion.String())
	uiSetVar("system_version", n.systemVersion.String())
}

func (n *Native) initUI() {
	uiInit(n.displayRotation)
	logUIMemory(diagnosticsLogger, uiMemory)
	n.setUIVars()
}

// uiMemoryLow: the display library halts in a silent loop when its memory
// pool is empty, and drawing takes a few KiB more for a moment. Less than
// this free after the screens are built is a warning.
const uiMemoryLow = 16 * 1024

// logUIMemory says how much of the memory pool of the display library is
// free after the screens are built. The size of the pool is
// CONFIG_LV_MEM_SIZE_KILOBYTES in lvgl_defconfig.
func logUIMemory(logger *zerolog.Logger, memory func() (free uint32, total uint32)) {
	free, total := memory()
	if total == 0 {
		// Not the device.
		return
	}
	event := logger.Info()
	message := "lvgl memory after the screens"
	if free < uiMemoryLow {
		event = logger.Warn()
		message = "lvgl memory after the screens is low, raise CONFIG_LV_MEM_SIZE_KILOBYTES"
	}
	event.Uint32("free", free).Uint32("total", total).Msg(message)
}

func (n *Native) tickUI() {
	const (
		minWait = 5 * time.Millisecond
		maxWait = 33 * time.Millisecond
	)
	timer := time.NewTimer(minWait)
	defer timer.Stop()
	for {
		waitMs := uiTick()
		wait := time.Duration(waitMs) * time.Millisecond
		if wait < minWait {
			wait = minWait
		} else if wait > maxWait {
			wait = maxWait
		}
		timer.Reset(wait)
		<-timer.C
	}
}

// GetLVGLVersion returns the LVGL version
func (n *Native) GetLVGLVersion() (string, error) {
	return uiGetLVGLVersion(), nil
}

// UIObjHide hides the object
func (n *Native) UIObjHide(objName string) (bool, error) {
	return uiObjHide(objName)
}

// UIObjShow shows the object
func (n *Native) UIObjShow(objName string) (bool, error) {
	return uiObjShow(objName)
}

// UISetVar sets the variable
func (n *Native) UISetVar(name string, value string) {
	uiSetVar(name, value)
}

// UIGetVar gets the variable
func (n *Native) UIGetVar(name string) string {
	if name == UIVarCurrentScreen {
		return uiGetCurrentScreen()
	}
	return uiGetVar(name)
}

// UIObjAddState adds the state to the object
func (n *Native) UIObjAddState(objName string, state string) (bool, error) {
	return uiObjAddState(objName, state)
}

// UIObjClearState clears the state from the object
func (n *Native) UIObjClearState(objName string, state string) (bool, error) {
	return uiObjClearState(objName, state)
}

// UIObjAddFlag adds the flag to the object
func (n *Native) UIObjAddFlag(objName string, flag string) (bool, error) {
	return uiObjAddFlag(objName, flag)
}

// UIObjClearFlag clears the flag from the object
func (n *Native) UIObjClearFlag(objName string, flag string) (bool, error) {
	return uiObjClearFlag(objName, flag)
}

// UIObjSetOpacity sets the opacity of the object
func (n *Native) UIObjSetOpacity(objName string, opacity int) (bool, error) {
	return uiObjSetOpacity(objName, opacity)
}

// UIObjFadeIn fades in the object
func (n *Native) UIObjFadeIn(objName string, duration uint32) (bool, error) {
	return uiObjFadeIn(objName, duration)
}

// UIObjFadeOut fades out the object
func (n *Native) UIObjFadeOut(objName string, duration uint32) (bool, error) {
	return uiObjFadeOut(objName, duration)
}

// UIObjSetLabelText sets the text of the object
func (n *Native) UIObjSetLabelText(objName string, text string) (bool, error) {
	return uiLabelSetText(objName, text)
}

// UIObjSetImageSrc sets the image of the object
func (n *Native) UIObjSetImageSrc(objName string, image string) (bool, error) {
	return uiImgSetSrc(objName, image)
}

// DisplaySetRotation sets the rotation of the display
func (n *Native) DisplaySetRotation(rotation uint16) (bool, error) {
	return uiDispSetRotation(rotation)
}

// UpdateLabelIfChanged updates the label if the text has changed
func (n *Native) UpdateLabelIfChanged(objName string, newText string) {
	l := n.lD.Trace().Str("obj", objName).Str("text", newText)

	changed, err := n.UIObjSetLabelText(objName, newText)
	if err != nil {
		n.lD.Warn().Str("obj", objName).Str("text", newText).Err(err).Msg("failed to update label")
		return
	}

	if changed {
		l.Msg("label changed")
	} else {
		l.Msg("label not changed")
	}
}

// UpdateLabelAndChangeVisibility updates the label and changes the visibility of the object
func (n *Native) UpdateLabelAndChangeVisibility(objName string, newText string) {
	n.UpdateLabelIfChanged(objName, newText)

	containerName := objName + "_container"
	if newText == "" {
		_, _ = n.UIObjHide(objName)
		_, _ = n.UIObjHide(containerName)
	} else {
		_, _ = n.UIObjShow(objName)
		_, _ = n.UIObjShow(containerName)
	}
}

// switchScreenIf loads screenName unless it is the current screen, or shouldSwitch is not
// empty and leaves the current screen out. It holds lock from the check to the load. The
// UI tick handles a touch under the same lock, so a touch cannot open another screen
// between the two.
func switchScreenIf(lock sync.Locker, current func() string, load func(string), screenName string, shouldSwitch []string) (from string, switched bool) {
	lock.Lock()
	defer lock.Unlock()

	from = current()
	if from == screenName {
		return from, false
	}
	if len(shouldSwitch) > 0 && !slices.Contains(shouldSwitch, from) {
		return from, false
	}
	load(screenName)
	return from, true
}

// SwitchToScreenIf switches to the screen if the screen name is different from the current screen and the screen name is in the shouldSwitch list
func (n *Native) SwitchToScreenIf(screenName string, shouldSwitch []string) {
	currentScreen, switched := uiSwitchToScreenIf(screenName, shouldSwitch)
	if switched {
		n.lD.Info().Str("from", currentScreen).Str("to", screenName).Msg("switched screen")
	} else if currentScreen != screenName {
		n.lD.Trace().Str("from", currentScreen).Str("to", screenName).Msg("skipping screen switch")
	}
}

// UIConsoleStillShow puts the still with this ID into the picture of the
// console page. It returns false when a later still has replaced it.
func (n *Native) UIConsoleStillShow(id uint32) (bool, error) {
	return uiConsoleStillShow(id)
}

// UIGetCurrentScreen returns the name of the screen that is shown
func (n *Native) UIGetCurrentScreen() string {
	return uiGetCurrentScreen()
}

// SwitchToScreenIfDifferent switches to the screen if the screen name is different from the current screen
func (n *Native) SwitchToScreenIfDifferent(screenName string) {
	n.SwitchToScreenIf(screenName, []string{})
}
