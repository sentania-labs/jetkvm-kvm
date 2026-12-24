package kvm

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/jetkvm/kvm/internal/native"
)

const (
	screenshotFrameTimeout = 500 * time.Millisecond
	screenshotStartTimeout = 8 * time.Second
	screenshotVideoHold    = 30 * time.Second
	screenshotRegionMin    = 32
	// The largest screenshot: JETKVM_VIDEO_SNAPSHOT_MAX_WIDTH and
	// JETKVM_VIDEO_SNAPSHOT_MAX_HEIGHT of the native snapshot.
	screenshotMaxWidth  = 1280
	screenshotMaxHeight = 720
)

var (
	screenshotMu    sync.Mutex
	screenshotUntil time.Time
	// screenshotOnce counts the captures of captureScreenshotOnce that hold the video.
	screenshotOnce  int
	screenshotTimer *time.Timer
)

func startScreenshotVideo() bool {
	screenshotMu.Lock()
	defer screenshotMu.Unlock()
	return startScreenshotVideoLocked(false)
}

// startVideoForStill starts the video as a screenshot does, for one frame
// of the built-in display's console page. The caller runs release when it
// has the frame. The video then stops at once and not after
// screenshotVideoHold, unless a screenshot held the video before or has used
// it since: that hold ends as it always does.
//
// It differs from a screenshot in what it leaves alone:
//   - It does not start the video while a person has paused it, also not
//     for a hidden tab. The encoder is shared, and its frames would go to
//     the browser that asked for none.
//   - It does not start the video while OS Services owns it.
//   - It does not put off the HDMI sleep. The sleep that was due stays due
//     at the same time, and a capture chip that slept sleeps again.
func startVideoForStill() (release func(), ok bool) {
	screenshotMu.Lock()
	defer screenshotMu.Unlock()
	began := screenshotUntil.IsZero()
	sleepAt, sleepDue := videoSleepModeDeadline()
	if !startScreenshotVideoLocked(true) {
		return nil, false
	}
	until := screenshotUntil
	return func() {
		screenshotMu.Lock()
		defer screenshotMu.Unlock()
		if !began || !screenshotUntil.Equal(until) {
			return
		}
		if screenshotTimer != nil {
			screenshotTimer.Stop()
		}
		screenshotUntil = time.Time{}
		videoPauseMu.Lock()
		defer videoPauseMu.Unlock()
		releaseVideoLocked("still_done")
		if sleepDue {
			resumeVideoSleepModeTicker(sleepAt)
		}
	}, true
}

// startScreenshotVideoLocked starts the video for a screenshot, or with
// forStill for the still of the console page.
func startScreenshotVideoLocked(forStill bool) bool {
	videoPauseMu.Lock()
	defer videoPauseMu.Unlock()
	if videoPausedBy != nil && (forStill || !videoPauseForHiddenTab) {
		return false
	}
	// OS Services sets its ownership before it stops the hardware capture
	// with this lock held: a start after this check is stopped by it.
	if forStill && osServicesOwnsVideo() {
		return false
	}

	stopVideoSleepModeTicker()
	_ = setHostDisplayAdvertised(true, "screenshot", false)
	_ = nativeInstance.VideoStart()
	if screenshotUntil.IsZero() {
		screenshotTimer = time.AfterFunc(screenshotVideoHold, releaseScreenshotVideo)
	}
	screenshotUntil = time.Now().Add(screenshotVideoHold)
	return true
}

func extendScreenshotVideo() {
	screenshotMu.Lock()
	defer screenshotMu.Unlock()
	if !screenshotUntil.IsZero() {
		screenshotUntil = time.Now().Add(screenshotVideoHold)
	}
}

func releaseScreenshotVideo() {
	screenshotMu.Lock()
	defer screenshotMu.Unlock()

	if rest := time.Until(screenshotUntil); rest > 0 {
		screenshotTimer = time.AfterFunc(rest, releaseScreenshotVideo)
		return
	}
	screenshotUntil = time.Time{}
	videoPauseMu.Lock()
	defer videoPauseMu.Unlock()
	releaseVideoLocked("screenshot_done")
}

func captureScreenshot(opts native.SnapshotOptions) (*native.Snapshot, error) {
	if osServicesOwnsVideo() {
		return osServicesScreenshot(opts, 0)
	}

	extendScreenshotVideo()
	opts.Timeout = screenshotFrameTimeout
	snapshot, err := nativeInstance.VideoSnapshot(opts)
	if !errors.Is(err, native.ErrSnapshotNoFrame) {
		return snapshot, err
	}

	if !startScreenshotVideo() {
		return nil, errors.New("a screenshot is not available while a person uploads a file or has the virtual media dialog open in the web UI. Try again when that is done")
	}
	opts.Timeout = screenshotStartTimeout
	snapshot, err = nativeInstance.VideoSnapshot(opts)
	if errors.Is(err, native.ErrSnapshotNoFrame) {
		return nil, screenshotNoPictureError()
	}
	return snapshot, err
}

func screenshotNoPictureError() error {
	if state := hardwareVideoState(); state.Error != "" {
		return fmt.Errorf("the connected computer sends no picture: %s", state.Error)
	}
	return errors.New("the connected computer sends no picture")
}

// captureScreenshotOnce takes one screenshot for a caller that takes no second one soon.
// Unlike captureScreenshot it does not start video that a session has paused, it does not
// lengthen the hold of captureScreenshot, and video that it starts stops when the capture
// ends. It waits for a frame for at most wait.
func captureScreenshotOnce(wait time.Duration) (*native.Snapshot, error) {
	if osServicesOwnsVideo() {
		return osServicesScreenshot(native.SnapshotOptions{}, 0)
	}

	deadline := time.Now().Add(wait)
	snapshot, err := nativeInstance.VideoSnapshot(native.SnapshotOptions{Timeout: min(wait, screenshotFrameTimeout)})
	if !errors.Is(err, native.ErrSnapshotNoFrame) {
		return snapshot, err
	}

	wait = time.Until(deadline)
	if wait <= 0 {
		return nil, screenshotNoPictureError()
	}
	if !startScreenshotVideoOnce() {
		return nil, errors.New("a screenshot is not available while a session has paused the video")
	}
	defer releaseScreenshotVideoOnce()
	snapshot, err = nativeInstance.VideoSnapshot(native.SnapshotOptions{Timeout: wait})
	if errors.Is(err, native.ErrSnapshotNoFrame) {
		return nil, screenshotNoPictureError()
	}
	return snapshot, err
}

func startScreenshotVideoOnce() bool {
	screenshotMu.Lock()
	defer screenshotMu.Unlock()
	videoPauseMu.Lock()
	defer videoPauseMu.Unlock()
	if videoPausedBy != nil {
		return false
	}

	screenshotOnce++
	stopVideoSleepModeTicker()
	_ = setHostDisplayAdvertised(true, "screenshot", false)
	_ = nativeInstance.VideoStart()
	return true
}

func releaseScreenshotVideoOnce() {
	screenshotMu.Lock()
	defer screenshotMu.Unlock()
	videoPauseMu.Lock()
	defer videoPauseMu.Unlock()
	screenshotOnce--
	releaseVideoLocked("screenshot_done")
}

type screenView struct {
	sourceW, sourceH int
	viewW, viewH     int
}

func currentScreenView() (*screenView, error) {
	if osServicesOwnsVideo() {
		return osServicesScreenView()
	}
	snapshot, err := captureScreenshot(native.SnapshotOptions{FingerprintOnly: true})
	if err != nil {
		return nil, err
	}
	return &screenView{sourceW: snapshot.SourceWidth, sourceH: snapshot.SourceHeight, viewW: snapshot.Width, viewH: snapshot.Height}, nil
}

// shows tells if the snapshot is of a screen with the size of the view. A
// crop that was made for another size shows another part of the screen.
func (v *screenView) shows(snapshot *native.Snapshot) error {
	if snapshot.SourceWidth != v.sourceW || snapshot.SourceHeight != v.sourceH {
		return errors.New("the screen changed its size. Take a new screenshot")
	}
	return nil
}

func (v *screenView) region(x, y, width, height int) (native.SnapshotOptions, error) {
	if width < 1 || height < 1 || x < 0 || y < 0 || x > v.viewW-width || y > v.viewH-height {
		return native.SnapshotOptions{}, fmt.Errorf("the region must be inside the %dx%d screenshot", v.viewW, v.viewH)
	}
	cropW := min(v.sourceW, max(screenshotRegionMin, width*v.sourceW/v.viewW))
	cropH := min(v.sourceH, max(screenshotRegionMin, height*v.sourceH/v.viewH))
	return native.SnapshotOptions{
		CropX:      min(x*v.sourceW/v.viewW, v.sourceW-cropW),
		CropY:      min(y*v.sourceH/v.viewH, v.sourceH-cropH),
		CropWidth:  cropW,
		CropHeight: cropH,
	}, nil
}

// viewArea is the part of the screenshot that a crop of the source shows:
// each pixel of the screenshot that the crop touches.
func (v *screenView) viewArea(crop native.SnapshotOptions) [4]int {
	left := crop.CropX * v.viewW / v.sourceW
	top := crop.CropY * v.viewH / v.sourceH
	right := ((crop.CropX+crop.CropWidth)*v.viewW + v.sourceW - 1) / v.sourceW
	bottom := ((crop.CropY+crop.CropHeight)*v.viewH + v.sourceH - 1) / v.sourceH
	return [4]int{left, top, right - left, bottom - top}
}

func parseScreenshotRegion(raw string) (region [4]int, err error) {
	parts := strings.Split(raw, ",")
	if len(parts) != len(region) {
		return region, errors.New("region must be x,y,width,height in pixels of the screenshot")
	}
	for i, part := range parts {
		if region[i], err = strconv.Atoi(strings.TrimSpace(part)); err != nil {
			return region, errors.New("region must be x,y,width,height in pixels of the screenshot")
		}
	}
	return region, nil
}

func handleAPIScreenshot(c *gin.Context) {
	token, apiErr := authenticateAPIToken(c.GetHeader("Authorization"))
	if apiErr != nil {
		writeAPIError(c, nil, apiErr)
		return
	}
	badRequest := func(err error) {
		writeAPIError(c, nil, &apiError{Status: http.StatusBadRequest, Code: -32602, Message: err.Error()})
	}
	unavailable := func(err error) {
		apiLogger.Warn().Err(err).Str("token", token.Name).Msg("screenshot failed")
		writeAPIError(c, nil, &apiError{Status: http.StatusServiceUnavailable, Code: -32603, Message: err.Error()})
	}

	var opts native.SnapshotOptions
	var view *screenView
	if raw := c.Query("region"); raw != "" {
		region, err := parseScreenshotRegion(raw)
		if err != nil {
			badRequest(err)
			return
		}
		if view, err = currentScreenView(); err != nil {
			unavailable(err)
			return
		}
		if opts, err = view.region(region[0], region[1], region[2], region[3]); err != nil {
			badRequest(err)
			return
		}
	}
	snapshot, err := captureScreenshot(opts)
	if err == nil && view != nil {
		err = view.shows(snapshot)
	}
	if err != nil {
		unavailable(err)
		return
	}
	reportAPIActivity(token, "Took a screenshot", nil, false)
	c.Header("Cache-Control", "no-store")
	c.Data(http.StatusOK, "image/jpeg", snapshot.JPEG)
}
