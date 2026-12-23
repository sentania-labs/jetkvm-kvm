package kvm

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/draw"
	"image/jpeg"
	"sync/atomic"
	"time"
)

// The cloud shows the image beside the user code, so a small one is enough.
const cloudEnrollmentScreenMaxWidth = 640

// cloudEnrollmentScreenMaxBytes is the largest image the cloud accepts. Tests make it smaller.
var cloudEnrollmentScreenMaxBytes = 64 << 10

// cloudEnrollmentScreenQualities are the JPEG qualities tried in turn until the image fits.
var cloudEnrollmentScreenQualities = []int{80, 65, 50, 35, 20}

// cloudEnrollmentCaptureTimeout is the longest a start waits for the image. Tests make it shorter.
var cloudEnrollmentCaptureTimeout = 5 * time.Second

// cloudEnrollmentCapture takes a picture of the connected computer's screen. It waits for a
// frame for at most wait. Tests replace it.
var cloudEnrollmentCapture = captureScreenshotOnce

// cloudEnrollmentCapturing is set while a capture runs, also one that a start has left behind.
var cloudEnrollmentCapturing atomic.Bool

// cloudEnrollmentNoSignal reports that the capture has said the computer sends no usable
// picture. A capture would then only wait for a frame that does not come.
func cloudEnrollmentNoSignal() bool {
	return !osServicesOwnsVideo() && hardwareVideoState().Error != ""
}

// cloudEnrollmentScreen is the image for the start request, as base64, or "" when there is
// none to send. It gives up when ctx ends or the image takes longer than
// cloudEnrollmentCaptureTimeout. The image is never logged.
func cloudEnrollmentScreen(ctx context.Context) string {
	if !cloudEnrollmentCapturing.CompareAndSwap(false, true) {
		cloudLogger.Warn().Msg("cloud enrollment has no screen image: an earlier capture has not ended")
		return ""
	}
	// The capture cannot be interrupted, so it runs on its own. An image that comes after
	// this function has given up stays in the channel and is never sent.
	result := make(chan string, 1)
	go func() {
		defer cloudEnrollmentCapturing.Store(false)
		result <- captureCloudEnrollmentScreen()
	}()

	timeout := time.NewTimer(cloudEnrollmentCaptureTimeout)
	defer timeout.Stop()
	select {
	case screen := <-result:
		return screen
	case <-ctx.Done():
		return ""
	case <-timeout.C:
		cloudLogger.Warn().Msg("cloud enrollment has no screen image: the capture took too long")
		return ""
	}
}

func captureCloudEnrollmentScreen() string {
	if cloudEnrollmentNoSignal() {
		return ""
	}
	snapshot, err := cloudEnrollmentCapture(cloudEnrollmentCaptureTimeout)
	if err == nil && snapshot == nil {
		err = errors.New("the capture gave no image")
	}
	if err != nil {
		cloudLogger.Warn().Err(err).Msg("cloud enrollment has no screen image: capture failed")
		return ""
	}
	fitted, err := fitCloudEnrollmentScreen(snapshot.JPEG)
	if err != nil {
		cloudLogger.Warn().Err(err).Msg("cloud enrollment has no screen image")
		return ""
	}
	return base64.StdEncoding.EncodeToString(fitted)
}

// fitCloudEnrollmentScreen makes a JPEG at most cloudEnrollmentScreenMaxWidth wide and
// cloudEnrollmentScreenMaxBytes long. It lowers the quality until the image fits.
func fitCloudEnrollmentScreen(data []byte) ([]byte, error) {
	size, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("the capture gave an image that cannot be read")
	}
	if size.Width <= 0 || size.Height <= 0 || int64(size.Width)*int64(size.Height) > screenshotMaxWidth*screenshotMaxHeight {
		return nil, errors.New("the capture gave an image of an unusable size")
	}
	// The whole image is decoded, also one that is sent as it is: the header of an image
	// that was cut off still reads.
	decoded, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("the capture gave an image that cannot be read")
	}
	if size.Width <= cloudEnrollmentScreenMaxWidth && len(data) <= cloudEnrollmentScreenMaxBytes {
		return data, nil
	}
	bounds := decoded.Bounds()
	picture := image.NewRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	draw.Draw(picture, picture.Bounds(), decoded, bounds.Min, draw.Src)
	if width := bounds.Dx(); width > cloudEnrollmentScreenMaxWidth {
		height := max(bounds.Dy()*cloudEnrollmentScreenMaxWidth/width, 1)
		picture = shrinkRGBA(picture, cloudEnrollmentScreenMaxWidth, height)
	}

	for _, quality := range cloudEnrollmentScreenQualities {
		var out bytes.Buffer
		if err := jpeg.Encode(&out, picture, &jpeg.Options{Quality: quality}); err != nil {
			return nil, errors.New("the image could not be encoded")
		}
		if out.Len() <= cloudEnrollmentScreenMaxBytes {
			return out.Bytes(), nil
		}
	}
	return nil, errors.New("the image does not fit the size the cloud accepts")
}

// shrinkRGBA scales src down to width x height. Each pixel is the average of the source
// pixels it covers. Neither side may be larger than the side of src.
func shrinkRGBA(src *image.RGBA, width int, height int) *image.RGBA {
	srcWidth, srcHeight := src.Bounds().Dx(), src.Bounds().Dy()
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		top, bottom := y*srcHeight/height, (y+1)*srcHeight/height
		for x := range width {
			left, right := x*srcWidth/width, (x+1)*srcWidth/width
			var r, g, b uint32
			for row := top; row < bottom; row++ {
				pixels := src.Pix[row*src.Stride+left*4 : row*src.Stride+right*4]
				for i := 0; i < len(pixels); i += 4 {
					r += uint32(pixels[i])
					g += uint32(pixels[i+1])
					b += uint32(pixels[i+2])
				}
			}
			count := uint32((bottom - top) * (right - left))
			at := dst.Pix[y*dst.Stride+x*4:]
			at[0], at[1], at[2], at[3] = uint8(r/count), uint8(g/count), uint8(b/count), 0xff
		}
	}
	return dst
}
