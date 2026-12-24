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
}

type JPEGStream struct {
	Enabled bool
	FPS     int
	Quality int
}
