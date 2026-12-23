package kvm

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"image"
	"image/jpeg"
	"math/rand"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/native"
)

// enrollmentTestJPEG is a JPEG of noise, which compresses badly, or of one color.
func enrollmentTestJPEG(t *testing.T, width int, height int, noise bool) []byte {
	t.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, width, height))
	for i := range picture.Pix {
		picture.Pix[i] = 0x80
	}
	if noise {
		_, _ = rand.New(rand.NewSource(1)).Read(picture.Pix)
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, picture, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// fakeEnrollmentCapture makes the capture answer with image or err. It returns the number of captures.
func fakeEnrollmentCapture(t *testing.T, image []byte, err error) *atomic.Int32 {
	t.Helper()
	var captures atomic.Int32
	// setupCloudEnrollmentTest puts the capture back.
	cloudEnrollmentCapture = func(time.Duration) (*native.Snapshot, error) {
		captures.Add(1)
		if err != nil {
			return nil, err
		}
		return &native.Snapshot{JPEG: image}, nil
	}
	return &captures
}

func setEnrollmentVideoState(t *testing.T, state native.VideoState) {
	t.Helper()
	vncScreenMu.Lock()
	previous := lastVideoState
	lastVideoState = state
	vncScreenMu.Unlock()
	t.Cleanup(func() {
		vncScreenMu.Lock()
		lastVideoState = previous
		vncScreenMu.Unlock()
	})
}

// sentEnrollmentScreen is the image in the one start request the cloud got, or nil.
func sentEnrollmentScreen(t *testing.T, f *fakeEnrollmentCloud) []byte {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.starts) != 1 {
		t.Fatalf("cloud got %d starts, want 1", len(f.starts))
	}
	screen, found := f.starts[0]["screen"]
	if !found {
		return nil
	}
	decoded, err := base64.StdEncoding.DecodeString(screen)
	if err != nil || len(decoded) == 0 {
		t.Fatalf("the screen is not base64 of an image: %v", err)
	}
	return decoded
}

func expectEnrollmentWithoutScreen(t *testing.T, f *fakeEnrollmentCloud) {
	t.Helper()
	if screen := sentEnrollmentScreen(t, f); screen != nil {
		t.Fatalf("start sent a screen of %d bytes", len(screen))
	}
	if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentPending || state.ScreenSent {
		t.Fatalf("state is %+v, want pending without a screen", state)
	}
}

func TestCloudEnrollmentSendsTheScreen(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	setEnrollmentVideoState(t, native.VideoState{Ready: true, Width: 1920, Height: 1080})
	captures := fakeEnrollmentCapture(t, enrollmentTestJPEG(t, 1280, 720, true), nil)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	screen := sentEnrollmentScreen(t, f)
	if screen == nil {
		t.Fatal("start sent no screen")
	}
	if len(screen) > 64<<10 {
		t.Fatalf("the screen is %d bytes, want at most 64 KiB", len(screen))
	}
	size, err := jpeg.DecodeConfig(bytes.NewReader(screen))
	if err != nil {
		t.Fatalf("the screen is not a JPEG: %v", err)
	}
	if size.Width != 640 || size.Height != 360 {
		t.Fatalf("the screen is %dx%d, want 640x360", size.Width, size.Height)
	}
	if captures.Load() != 1 {
		t.Fatalf("start took %d captures, want 1", captures.Load())
	}
	if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentPending || !state.ScreenSent {
		t.Fatalf("state is %+v, want pending with a screen", state)
	}
}

func TestCloudEnrollmentSendsASmallScreenAsItIs(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	small := enrollmentTestJPEG(t, 320, 200, false)
	fakeEnrollmentCapture(t, small, nil)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	if screen := sentEnrollmentScreen(t, f); !bytes.Equal(screen, small) {
		t.Fatalf("start sent %d bytes, want the %d bytes of the capture", len(screen), len(small))
	}
}

func TestCloudEnrollmentScreenAndSecretHashGoInOneRequest(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	fakeEnrollmentCapture(t, enrollmentTestJPEG(t, 640, 360, false), nil)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for f.pollCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if sentEnrollmentScreen(t, f) == nil {
		t.Fatal("start sent no screen")
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.polls) == 0 {
		t.Fatal("cloud got no poll")
	}
	sum := sha256.Sum256([]byte(f.polls[0]["secret"]))
	if f.starts[0]["secretHash"] != hex.EncodeToString(sum[:]) {
		t.Fatal("the request with the screen does not carry the hash of the poll secret")
	}
	for _, poll := range f.polls {
		if _, found := poll["screen"]; found {
			t.Fatal("a poll carried the screen")
		}
	}
}

func TestCloudEnrollmentScreenTurnedOff(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	captures := fakeEnrollmentCapture(t, enrollmentTestJPEG(t, 640, 360, false), nil)

	sendScreen := false
	if _, err := rpcStartCloudEnrollment(&sendScreen); err != nil {
		t.Fatal(err)
	}
	expectEnrollmentWithoutScreen(t, f)
	if captures.Load() != 0 {
		t.Fatal("start took a capture although the screen was turned off")
	}
}

func TestCloudEnrollmentScreenParameter(t *testing.T) {
	for _, test := range []struct {
		name   string
		params map[string]any
		want   bool
	}{
		{"not sent", map[string]any{}, true},
		{"true", map[string]any{"sendScreen": true}, true},
		{"false", map[string]any{"sendScreen": false}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := setupCloudEnrollmentTest(t)
			fakeEnrollmentCapture(t, enrollmentTestJPEG(t, 640, 360, false), nil)

			if _, err := callRPCHandler(*logger, rpcHandlers["startCloudEnrollment"], test.params, nil, nil); err != nil {
				t.Fatal(err)
			}
			if sent := sentEnrollmentScreen(t, f) != nil; sent != test.want {
				t.Fatalf("screen sent is %t, want %t", sent, test.want)
			}
		})
	}
}

func TestCloudEnrollmentNoSignalSendsNoScreen(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	setEnrollmentVideoState(t, native.VideoState{Error: "no_signal"})
	captures := fakeEnrollmentCapture(t, enrollmentTestJPEG(t, 640, 360, false), nil)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatalf("start failed without a video signal: %v", err)
	}
	expectEnrollmentWithoutScreen(t, f)
	if captures.Load() != 0 {
		t.Fatal("start took a capture without a video signal")
	}
}

func TestCloudEnrollmentCaptureErrorDoesNotFailTheEnrollment(t *testing.T) {
	for name, capture := range map[string]struct {
		image []byte
		err   error
	}{
		"error":       {nil, errors.New("the capture failed")},
		"not a JPEG":  {[]byte("not a JPEG"), nil},
		"empty image": {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := setupCloudEnrollmentTest(t)
			captures := fakeEnrollmentCapture(t, capture.image, capture.err)

			if _, err := rpcStartCloudEnrollment(nil); err != nil {
				t.Fatalf("start failed with the capture: %v", err)
			}
			expectEnrollmentWithoutScreen(t, f)
			if captures.Load() != 1 {
				t.Fatalf("start took %d captures, want 1", captures.Load())
			}
		})
	}
}

func TestCloudEnrollmentScreenTooLargeToFitIsNotSent(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	previous := cloudEnrollmentScreenMaxBytes
	cloudEnrollmentScreenMaxBytes = 2 << 10
	t.Cleanup(func() { cloudEnrollmentScreenMaxBytes = previous })
	fakeEnrollmentCapture(t, enrollmentTestJPEG(t, 1280, 720, true), nil)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatalf("start failed with an image that does not fit: %v", err)
	}
	expectEnrollmentWithoutScreen(t, f)
}

func TestFitCloudEnrollmentScreenLowersTheQualityUntilItFits(t *testing.T) {
	noise := enrollmentTestJPEG(t, 1280, 720, true)
	best, err := fitCloudEnrollmentScreen(noise)
	if err != nil {
		t.Fatal(err)
	}

	previous := cloudEnrollmentScreenMaxBytes
	cloudEnrollmentScreenMaxBytes = len(best) - 1
	t.Cleanup(func() { cloudEnrollmentScreenMaxBytes = previous })
	smaller, err := fitCloudEnrollmentScreen(noise)
	if err != nil {
		t.Fatal(err)
	}
	if len(smaller) >= len(best) {
		t.Fatalf("the image is %d bytes with a limit of %d", len(smaller), len(best)-1)
	}
}

func TestFitCloudEnrollmentScreenRefusesAnImageLargerThanAScreenshot(t *testing.T) {
	if _, err := fitCloudEnrollmentScreen(enrollmentTestJPEG(t, 1920, 1080, false)); err == nil {
		t.Fatal("an image larger than a screenshot was accepted")
	}
}

func TestShrinkRGBAAveragesTheSourcePixels(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 4, 2))
	for i := 0; i < len(src.Pix); i += 4 {
		// The left half is black and white in turn, the right half is white.
		if x := i / 4 % 4; x >= 2 || x == (i/16)%2 {
			src.Pix[i], src.Pix[i+1], src.Pix[i+2] = 0xff, 0xff, 0xff
		}
		src.Pix[i+3] = 0xff
	}
	dst := shrinkRGBA(src, 2, 1)
	if want := []uint8{0x7f, 0x7f, 0x7f, 0xff, 0xff, 0xff, 0xff, 0xff}; !bytes.Equal(dst.Pix, want) {
		t.Fatalf("pixels are %v, want %v", dst.Pix, want)
	}
}

func TestCloudEnrollmentDoesNotSendAnImageThatWasCutOff(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	whole := enrollmentTestJPEG(t, 320, 200, true)
	cut := whole[:len(whole)/2]
	if _, err := jpeg.DecodeConfig(bytes.NewReader(cut)); err != nil {
		t.Fatalf("the header of the image does not read: %v", err)
	}
	fakeEnrollmentCapture(t, cut, nil)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatalf("start failed with an image that was cut off: %v", err)
	}
	expectEnrollmentWithoutScreen(t, f)
}

// stallEnrollmentCapture makes the capture wait. It returns a channel that gets a value when
// a capture begins, the function that lets the captures end with image, and their number.
func stallEnrollmentCapture(t *testing.T, image []byte) (chan struct{}, func(), *atomic.Int32) {
	t.Helper()
	var captures atomic.Int32
	entered := make(chan struct{}, 8)
	stalled := make(chan struct{})
	// setupCloudEnrollmentTest puts the capture back.
	cloudEnrollmentCapture = func(time.Duration) (*native.Snapshot, error) {
		captures.Add(1)
		entered <- struct{}{}
		<-stalled
		return &native.Snapshot{JPEG: image}, nil
	}
	release := sync.OnceFunc(func() { close(stalled) })
	t.Cleanup(release)
	return entered, release, &captures
}

type enrollmentStartResult struct {
	start CloudEnrollmentStart
	err   error
}

// startEnrollmentInBackground starts an enrollment that may not come back.
func startEnrollmentInBackground() chan enrollmentStartResult {
	done := make(chan enrollmentStartResult, 1)
	go func() {
		start, err := rpcStartCloudEnrollment(nil)
		done <- enrollmentStartResult{start, err}
	}()
	return done
}

func TestCloudEnrollmentDoesNotWaitForACaptureThatStalls(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	previous := cloudEnrollmentCaptureTimeout
	cloudEnrollmentCaptureTimeout = 50 * time.Millisecond
	t.Cleanup(func() { cloudEnrollmentCaptureTimeout = previous })
	_, release, captures := stallEnrollmentCapture(t, enrollmentTestJPEG(t, 320, 200, false))

	select {
	case result := <-startEnrollmentInBackground():
		if result.err != nil {
			t.Fatalf("start failed with a capture that stalls: %v", result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("start still waits for the capture")
	}
	expectEnrollmentWithoutScreen(t, f)

	// A second start must not leave a second capture behind.
	if err := rpcCancelCloudEnrollment(); err != nil {
		t.Fatal(err)
	}
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	if captures.Load() != 1 {
		t.Fatalf("%d captures run, want 1", captures.Load())
	}

	// The image of the capture that was left behind goes nowhere.
	release()
	for cloudEnrollmentCapturing.Load() {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, start := range f.starts {
		if _, found := start["screen"]; found {
			t.Fatal("a late image was sent")
		}
	}
	if state := rpcGetCloudEnrollmentState(); state.ScreenSent {
		t.Fatal("the state tells of an image that was not sent")
	}
}

func TestCloudEnrollmentStopsAtOnceDuringTheCapture(t *testing.T) {
	other := httptest.NewServer(nil)
	t.Cleanup(other.Close)
	for name, stop := range map[string]func() error{
		"cancel":           rpcCancelCloudEnrollment,
		"cloud URL change": func() error { return rpcSetCloudUrl(other.URL, "https://app.example.test") },
	} {
		t.Run(name, func(t *testing.T) {
			f := setupCloudEnrollmentTest(t)
			entered, _, _ := stallEnrollmentCapture(t, enrollmentTestJPEG(t, 320, 200, false))

			done := startEnrollmentInBackground()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("start took no capture")
			}
			if err := stop(); err != nil {
				t.Fatal(err)
			}
			// The capture is still stalled, and its time is not up for some seconds.
			select {
			case result := <-done:
				if result.err == nil {
					t.Fatal("a start that was stopped gave an enrollment")
				}
			case <-time.After(time.Second):
				t.Fatal("start still waits for the capture")
			}
			f.mu.Lock()
			starts := len(f.starts)
			f.mu.Unlock()
			if starts != 0 {
				t.Fatalf("cloud got %d starts, want 0", starts)
			}
			if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
				t.Fatalf("state is %+v, want idle", state)
			}
		})
	}
}

// productionCloudEnrollmentCapture is the capture as the firmware has it, before a test replaces it.
var productionCloudEnrollmentCapture = cloudEnrollmentCapture

// enrollmentScreenNative is a video capture that has a frame while the video runs.
type enrollmentScreenNative struct {
	native.EmptyNativeInterface
	mu      sync.Mutex
	calls   []string
	running bool
	image   []byte
}

func (n *enrollmentScreenNative) call(name string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, name)
	switch name {
	case "start":
		n.running = true
	case "stop":
		n.running = false
	}
}

func (n *enrollmentScreenNative) VideoStart() error { n.call("start"); return nil }
func (n *enrollmentScreenNative) VideoStop() error  { n.call("stop"); return nil }

func (n *enrollmentScreenNative) VideoSnapshot(native.SnapshotOptions) (*native.Snapshot, error) {
	n.call("snapshot")
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.running || n.image == nil {
		return nil, native.ErrSnapshotNoFrame
	}
	return &native.Snapshot{JPEG: n.image}, nil
}

func (n *enrollmentScreenNative) expectCalls(t *testing.T, want ...string) {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	if !reflect.DeepEqual(n.calls, want) {
		t.Fatalf("the capture got %v, want %v", n.calls, want)
	}
}

// useEnrollmentScreenNative makes n the video capture of a device that nobody looks at.
func useEnrollmentScreenNative(t *testing.T, n *enrollmentScreenNative) {
	t.Helper()
	screenshotMu.Lock()
	videoPauseMu.Lock()
	activeSessionsMutex.Lock()
	hostDisplayAdvertiseLock.Lock()
	previousNative, previousConfig, previousSessions, previousAdvertised := nativeInstance, config, actionSessions, hostDisplayAdvertised
	previousPausedBy, previousHiddenTab, previousUntil := videoPausedBy, videoPauseForHiddenTab, screenshotUntil
	nativeInstance, actionSessions = n, 0
	if config == nil {
		config = &Config{}
	}
	videoPausedBy, videoPauseForHiddenTab, screenshotUntil = nil, false, time.Time{}
	hostDisplayAdvertiseLock.Unlock()
	activeSessionsMutex.Unlock()
	videoPauseMu.Unlock()
	screenshotMu.Unlock()
	setEnrollmentVideoState(t, native.VideoState{Ready: true, Width: 1920, Height: 1080})
	t.Cleanup(func() {
		stopVideoSleepModeTicker()
		screenshotMu.Lock()
		videoPauseMu.Lock()
		activeSessionsMutex.Lock()
		hostDisplayAdvertiseLock.Lock()
		nativeInstance, config, actionSessions, hostDisplayAdvertised = previousNative, previousConfig, previousSessions, previousAdvertised
		videoPausedBy, videoPauseForHiddenTab, screenshotUntil = previousPausedBy, previousHiddenTab, previousUntil
		hostDisplayAdvertiseLock.Unlock()
		activeSessionsMutex.Unlock()
		videoPauseMu.Unlock()
		screenshotMu.Unlock()
	})
}

func expectNoScreenshotHold(t *testing.T) {
	t.Helper()
	screenshotMu.Lock()
	defer screenshotMu.Unlock()
	if !screenshotUntil.IsZero() || screenshotOnce != 0 {
		t.Fatalf("the video is held: until %v, %d captures", screenshotUntil, screenshotOnce)
	}
}

// The tests of the enrollment replace the capture. This one fails when the firmware does
// not take the image from the video capture.
func TestCloudEnrollmentTakesTheScreenFromTheVideoCapture(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	cloudEnrollmentCapture = productionCloudEnrollmentCapture
	n := &enrollmentScreenNative{running: true, image: enrollmentTestJPEG(t, 320, 200, false)}
	useEnrollmentScreenNative(t, n)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	if screen := sentEnrollmentScreen(t, f); !bytes.Equal(screen, n.image) {
		t.Fatalf("start sent %d bytes, want the %d bytes of the video capture", len(screen), len(n.image))
	}
	n.expectCalls(t, "snapshot")
}

func TestCaptureScreenshotOnceStopsTheVideoItStarted(t *testing.T) {
	for name, image := range map[string][]byte{
		"with a frame":    enrollmentTestJPEG(t, 320, 200, false),
		"without a frame": nil,
	} {
		t.Run(name, func(t *testing.T) {
			n := &enrollmentScreenNative{image: image}
			useEnrollmentScreenNative(t, n)

			snapshot, err := captureScreenshotOnce(time.Second)
			if image == nil && err == nil {
				t.Fatal("a capture without a frame gave an image")
			}
			if image != nil && (err != nil || !bytes.Equal(snapshot.JPEG, image)) {
				t.Fatalf("the capture did not give the frame: %v", err)
			}
			n.expectCalls(t, "snapshot", "start", "snapshot", "stop")
			expectNoScreenshotHold(t)
		})
	}
}

func TestCaptureScreenshotOnceDoesNotStartVideoThatASessionPaused(t *testing.T) {
	for name, hiddenTab := range map[string]bool{"dialog": false, "hidden tab": true} {
		t.Run(name, func(t *testing.T) {
			n := &enrollmentScreenNative{image: enrollmentTestJPEG(t, 320, 200, false)}
			useEnrollmentScreenNative(t, n)
			videoPauseMu.Lock()
			videoPausedBy, videoPauseForHiddenTab = &Session{}, hiddenTab
			videoPauseMu.Unlock()
			activeSessionsMutex.Lock()
			actionSessions = 1
			activeSessionsMutex.Unlock()

			if _, err := captureScreenshotOnce(time.Second); err == nil {
				t.Fatal("the capture gave an image of video that is paused")
			}
			n.expectCalls(t, "snapshot")
			expectNoScreenshotHold(t)
		})
	}
}

func TestCaptureScreenshotOnceLeavesTheVideoOfAViewerAsItIs(t *testing.T) {
	n := &enrollmentScreenNative{running: true, image: enrollmentTestJPEG(t, 320, 200, false)}
	useEnrollmentScreenNative(t, n)
	activeSessionsMutex.Lock()
	actionSessions = 1
	activeSessionsMutex.Unlock()
	// A person took a screenshot a while ago. Its hold must not get longer.
	until := time.Now().Add(time.Second)
	screenshotMu.Lock()
	screenshotUntil = until
	screenshotMu.Unlock()

	if _, err := captureScreenshotOnce(time.Second); err != nil {
		t.Fatal(err)
	}
	n.expectCalls(t, "snapshot")
	screenshotMu.Lock()
	defer screenshotMu.Unlock()
	if !screenshotUntil.Equal(until) || screenshotOnce != 0 {
		t.Fatalf("the hold changed: until %v, want %v, %d captures", screenshotUntil, until, screenshotOnce)
	}
}

// The race detector fails this test when the capture reads the video state without its lock.
func TestCaptureScreenshotOnceReadsTheVideoStateUnderItsLock(t *testing.T) {
	n := &enrollmentScreenNative{}
	useEnrollmentScreenNative(t, n)

	stop := make(chan struct{})
	var writer sync.WaitGroup
	writer.Add(1)
	go func() {
		defer writer.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			vncScreenMu.Lock()
			lastVideoState = native.VideoState{Error: "no_signal"}
			vncScreenMu.Unlock()
		}
	}()
	for range 20 {
		if _, err := captureScreenshotOnce(time.Second); err == nil {
			t.Fatal("a capture without a frame gave an image")
		}
	}
	close(stop)
	writer.Wait()
}
