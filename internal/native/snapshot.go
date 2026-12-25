package native

import (
	"errors"
	"sync"
	"time"
)

type SnapshotOptions struct {
	CropX      int
	CropY      int
	CropWidth  int
	CropHeight int
	Timeout    time.Duration

	FingerprintOnly bool
}

type Snapshot struct {
	JPEG         []byte
	SourceWidth  int
	SourceHeight int
	Width        int
	Height       int
	Fingerprint  uint64
	// OSServices: OS Services made the image from its video. Otherwise the
	// image is from the capture.
	OSServices bool
}

var (
	snapshotLock sync.Mutex

	ErrSnapshotNoFrame = errors.New("the video capture has no frame")
)

// ConsoleStill is a still that the capture made for the console page of the
// built-in display. The pixels stay in the native process, and they are not
// on the display until UIConsoleStillShow is called with the ID.
type ConsoleStill struct {
	ID           uint32
	SourceWidth  int
	SourceHeight int
	// Region is the part of the captured frame that the still shows.
	Region ConsoleStillRect
	// Picture is where that part is in the still, without the black bars.
	Picture ConsoleStillRect
}

// ConsoleStillRect is a rectangle of pixels, in a frame or in the still.
type ConsoleStillRect struct {
	X, Y, Width, Height int
}

// ConsoleStillZoomDivisor: a zoomed still shows a part of the frame with the
// width and the height of the frame divided by this. It is
// CONSOLE_STILL_ZOOM_DIVISOR of cgo/console_still.h.
const ConsoleStillZoomDivisor = 4

// ConsoleStillView says what a still is to show: the whole frame, or with
// Zoom the part of it around the point X, Y of the frame.
type ConsoleStillView struct {
	Zoom bool
	X, Y int
}

type JPEGStream struct {
	Enabled bool
	FPS     int
	Quality int
}
