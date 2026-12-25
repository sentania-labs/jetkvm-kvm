package kvm

import (
	"bufio"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jetkvm/kvm/internal/sync"
)

// The DC power extension reports its firmware version and, from the firmware
// that supports it, takes a new firmware image over the same serial link that
// carries its readings and the power commands.
//
// Lines from the extension are of three kinds. A reading is
// "<state>;<mV>;<mA>;<mW>[;<restore_mode>]" and arrives about once a second.
// "EXTVER;<name>;<version>" answers VERSION and is also sent unasked, once, by
// a firmware that has just been installed. Every reply to an update command
// starts with "UPD;". One goroutine reads the port (runDCControl) and hands
// each line that is not a reading to the dcPowerLink, which passes it to the
// command that waits for it.
//
// Replies to the commands for the values start with "STAT;", see dc_values.go.
//
// Everything written to the extension goes through the dcPowerLink. Between
// UPD_APPLY and the result of the install nothing is written, and the port
// is not closed: see dcPowerLink.gate.

const (
	dcFirmwareMagic        = "JKDC"
	dcFirmwareHeaderSize   = 16
	dcFirmwareMaxFileSize  = 1 << 20
	dcFirmwareMaxChunk     = 1024
	dcFirmwareChunkRetries = 3
	dcFirmwareProtocol     = 1
	dcFirmwareMinChunk     = 128
	dcFirmwareProbeTries   = 2
	dcFirmwareVersionLimit = 64
	dcFirmwareCodeLimit    = 16
	// dcLineLimit is far above every line of the protocol. A longer line is
	// dropped whole.
	dcLineLimit = 512
)

const (
	dcFirmwarePhaseChecking  = "checking"
	dcFirmwarePhaseSending   = "sending"
	dcFirmwarePhaseVerifying = "verifying"
	dcFirmwarePhaseApplying  = "applying"
	dcFirmwarePhaseDone      = "done"
	dcFirmwarePhaseFailed    = "failed"
)

const (
	dcFirmwareSupportUnknown     = "unknown"
	dcFirmwareSupportSupported   = "supported"
	dcFirmwareSupportUnsupported = "unsupported"
)

type dcLinkTimeouts struct {
	// reply bounds the wait for UPD_INFO, VERSION, UPD_DATA and UPD_ABORT.
	reply time.Duration
	// slowReply bounds the wait for UPD_BEGIN and UPD_END, where the
	// extension may erase or read back its flash before it answers.
	slowReply time.Duration
	// apply bounds the wait for the version line of the new firmware.
	apply time.Duration
	// silence is the time without readings after which nothing is known
	// about the extension any more: it may be unplugged, restarted or
	// replaced, and is asked again when its readings come back.
	silence time.Duration
	// write bounds one line on its way into the serial port.
	write time.Duration
	// poll is the time between two rounds of reading the values, and
	// pollWaiting while the extension watches the load after a power
	// command. Without poll the values are not read.
	poll        time.Duration
	pollWaiting time.Duration
	// quiet is how long the values are not asked for after a power command.
	quiet time.Duration
	// settle is how long the extension can be busy with a question about the
	// values. A command that comes earlier may be lost without a word.
	settle time.Duration
	// recheck is the time between two looks whether a firmware that did not
	// report values has been replaced by one that does.
	recheck time.Duration
	// stale is the age from which values no longer count as current.
	stale time.Duration
}

var dcLinkDefaultTimeouts = dcLinkTimeouts{
	reply:       2 * time.Second,
	slowReply:   10 * time.Second,
	apply:       30 * time.Second,
	silence:     5 * time.Second,
	write:       2 * time.Second,
	poll:        10 * time.Second,
	pollWaiting: 2 * time.Second,
	quiet:       500 * time.Millisecond,
	settle:      600 * time.Millisecond,
	recheck:     time.Minute,
	stale:       time.Minute,
}

// dcFirmwareInstallMarkerPath names a small file that exists from UPD_APPLY
// to the result of the install, so that a KVM that restarts in between still
// keeps its hands off the extension until the install has ended.
var dcFirmwareInstallMarkerPath = "/userdata/jetkvm/dc_firmware_install.json"

var (
	errDCNoReply           = errors.New("no reply from the DC power extension")
	errDCFirmwareApplying  = errors.New("the DC power extension is installing a firmware update")
	errDCFirmwareCancelled = errors.New("the update was cancelled")
	errDCNotActive         = errors.New("the DC power extension is not active")
	errDCPortStalled       = errors.New("the serial port to the DC power extension takes no data")
	errDCPortReadFailed    = errors.New("the serial port of the DC power extension cannot be read")
)

type DCFirmwareUpdateState struct {
	Phase      string `json:"phase"`
	BytesSent  int    `json:"bytesSent"`
	BytesTotal int    `json:"bytesTotal"`
	Error      string `json:"error,omitempty"`
	OldVersion string `json:"oldVersion"`
	NewVersion string `json:"newVersion,omitempty"`
}

type DCFirmwareState struct {
	// Version is empty when the extension did not report one.
	Version string `json:"version"`
	// Support is "supported" when the extension answered UPD_INFO,
	// "unsupported" when it sends readings but did not, and "unknown" until
	// the extension has been asked and whenever its readings have stopped.
	Support string `json:"support"`
	MaxSize int    `json:"maxSize"`
	// Update is the running update or the result of the last one.
	Update *DCFirmwareUpdateState `json:"update"`
}

type dcUpdateInfo struct {
	maxSize int
	chunk   int
	state   string
}

func parseDCUpdateInfo(line string) (dcUpdateInfo, bool) {
	fields := strings.Split(line, ";")
	if len(fields) != 6 || fields[0] != "UPD" || fields[1] != "INFO" {
		return dcUpdateInfo{}, false
	}
	proto, err := strconv.Atoi(fields[2])
	if err != nil || proto != dcFirmwareProtocol {
		return dcUpdateInfo{}, false
	}
	maxSize, err := strconv.Atoi(fields[3])
	if err != nil || maxSize <= 0 {
		return dcUpdateInfo{}, false
	}
	chunk, err := strconv.Atoi(fields[4])
	if err != nil || chunk < dcFirmwareMinChunk {
		return dcUpdateInfo{}, false
	}
	switch fields[5] {
	case "idle", "receiving", "verified":
	default:
		return dcUpdateInfo{}, false
	}
	return dcUpdateInfo{maxSize: maxSize, chunk: chunk, state: fields[5]}, true
}

// parseDCVersionLine takes "EXTVER;<name>;<version>" apart. A line with
// other fields, or without a name or a version, is not a version line.
func parseDCVersionLine(line string) (version string, ok bool) {
	fields := strings.Split(line, ";")
	if len(fields) != 3 || fields[0] != "EXTVER" || cleanDCText(fields[1], dcFirmwareVersionLimit) == "" {
		return "", false
	}
	version = cleanDCText(fields[2], dcFirmwareVersionLimit)
	return version, version != ""
}

// cleanDCText keeps the printable ASCII of text the extension sent, up to
// limit characters, before it is stored or shown.
func cleanDCText(text string, limit int) string {
	text = strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return -1
		}
		return r
	}, text)
	if len(text) > limit {
		text = text[:limit]
	}
	return text
}

// readDCLine returns the next line of at most dcLineLimit bytes, without its
// line end. A longer line is skipped, so input without a line end cannot
// grow without bound.
func readDCLine(reader *bufio.Reader) (string, error) {
	tooLong := false
	for {
		part, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			tooLong = true
			continue
		}
		if err != nil {
			return "", err
		}
		if tooLong {
			tooLong = false
			continue
		}
		return strings.TrimSpace(string(part)), nil
	}
}

// checkDCFirmwareImage tells whether data is a whole, intact firmware file
// for the DC power extension.
func checkDCFirmwareImage(data []byte) error {
	if len(data) < dcFirmwareHeaderSize || string(data[:4]) != dcFirmwareMagic {
		return errors.New("not a firmware file for the DC power extension")
	}
	if version := binary.LittleEndian.Uint32(data[4:8]); version != 1 {
		return fmt.Errorf("the firmware file has format version %d, not 1", version)
	}
	payload := data[dcFirmwareHeaderSize:]
	if size := binary.LittleEndian.Uint32(data[8:12]); len(payload) == 0 || uint64(size) != uint64(len(payload)) {
		return fmt.Errorf("the firmware file is incomplete: its header says %d bytes, it holds %d", size, len(payload))
	}
	if binary.LittleEndian.Uint32(data[12:16]) != crc32.ChecksumIEEE(payload) {
		return errors.New("the firmware file is damaged: checksum mismatch")
	}
	return nil
}

func dcExtensionError(step string, code string) error {
	reasons := map[string]string{
		"busy":     "the extension is busy with another update",
		"size":     "the extension does not accept a firmware of this size",
		"offset":   "the extension received the data out of order",
		"encoding": "the extension could not decode the data it received",
		"crc":      "the firmware did not arrive intact",
		"image":    "the extension cannot run this firmware",
		"state":    "the extension was not ready for this step",
		"flash":    "the extension could not write its flash memory",
	}
	reason, known := reasons[code]
	if !known {
		reason = "the extension reported an error"
	}
	return fmt.Errorf("%s (error %q on %s)", reason, cleanDCText(code, dcFirmwareCodeLimit), step)
}

// dcSilent carries errDCNoReply inside an error without adding to its text.
type dcSilent struct{ err error }

func (dcSilent) Error() string   { return "" }
func (e dcSilent) Unwrap() error { return e.err }

type dcInstallMarker struct {
	// Deadline is when the wait for the new firmware ends, in Unix seconds.
	Deadline   int64  `json:"deadline"`
	OldVersion string `json:"oldVersion"`
	BytesTotal int    `json:"bytesTotal"`
}

type dcLocker interface {
	Lock()
	Unlock()
}

type dcNoGate struct{}

func (dcNoGate) Lock()   {}
func (dcNoGate) Unlock() {}

// dcPowerLink is the command side of the serial link to the DC power
// extension. It lives as long as the port is open for that extension.
type dcPowerLink struct {
	port       io.Writer
	stop       <-chan struct{}
	timeouts   dcLinkTimeouts
	markerPath string

	// gate is the lock under which the serial port is opened and closed.
	// UPD_APPLY is written with it held, and the install is marked as
	// running before it is released. Whoever takes the gate afterwards to
	// switch the extension finds the install and leaves the port alone.
	// Lock order: gate, txMu, mu.
	gate dcLocker

	// txMu is held for every line written, and by a command that expects a
	// reply until that reply has arrived or timed out. The extension gets
	// one command at a time, and a power command is never written while it
	// is busy with an update command.
	txMu sync.Mutex
	// midLine says that a write failed and may have left part of a line on
	// the wire; the next line starts by ending it. Guarded by txMu.
	midLine bool
	// lastSent is when the last power command was written. Guarded by txMu.
	lastSent time.Time
	// busyUntil is when the extension is done with the last question about
	// the values at the latest. Guarded by txMu.
	busyUntil time.Time
	// powerOn is the last PWR_ON that was written. Guarded by txMu.
	powerOn dcSentPowerOn
	// urgent counts the commands that wait for txMu, all but the questions
	// about the values, and hurry wakes a question that holds it.
	urgent atomic.Int32
	hurry  chan struct{}

	values *dcValues

	mu     sync.Mutex
	waiter chan string
	// question is set while waiter belongs to a question about the values,
	// and holds the starts of its replies. Lines that answer something else
	// take no place in waiter.
	question    []string
	version     string
	info        *dcUpdateInfo
	probed      bool
	probing     bool
	lastReading time.Time
	// broken is set when the port cannot be used any more. Nothing is
	// written after that.
	broken error

	updating        bool
	applying        bool
	cancelRequested bool
	cancel          chan struct{}
	update          *DCFirmwareUpdateState
}

func newDCPowerLink(port io.Writer, stop <-chan struct{}) *dcPowerLink {
	return &dcPowerLink{
		port:       port,
		stop:       stop,
		timeouts:   dcLinkDefaultTimeouts,
		markerPath: dcFirmwareInstallMarkerPath,
		gate:       dcNoGate{},
		values:     newDCValues(dcLinkDefaultTimeouts),
		hurry:      make(chan struct{}, 1),
	}
}

// handleLine takes a line the extension sent and reports whether it was a
// version line or a reply to another command, and so not a reading.
func (l *dcPowerLink) handleLine(line string) bool {
	isVersion, isValue := strings.HasPrefix(line, "EXTVER;"), strings.HasPrefix(line, "STAT;")
	if !isVersion && !isValue && !strings.HasPrefix(line, "UPD;") {
		return false
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if isVersion {
		version, ok := parseDCVersionLine(line)
		if !ok {
			return true
		}
		l.version = version
	}
	wanted := isValue == (l.question != nil)
	if wanted && isValue {
		wanted = hasAnyPrefix(line, l.question)
	}
	if l.waiter != nil && wanted {
		select {
		case l.waiter <- line:
		default:
		}
	}
	return true
}

// sawReading notes that the extension is alive. The first reading, and the
// first one after a silence, makes the link ask for the version and for the
// update capability: the extension may have been plugged in, restarted or
// given another firmware since the last answer.
func (l *dcPowerLink) sawReading() {
	now := time.Now()

	l.mu.Lock()
	if !l.updating && !l.aliveLocked(now) {
		l.probed = false
	}
	l.lastReading = now
	start := !l.probed && !l.probing && !l.updating && l.broken == nil
	if start {
		l.probing = true
	}
	l.mu.Unlock()

	if start {
		go l.probe()
	}
}

// aliveLocked tells whether the extension sent a reading lately.
func (l *dcPowerLink) aliveLocked(now time.Time) bool {
	return !l.lastReading.IsZero() && now.Sub(l.lastReading) < l.timeouts.silence
}

func (l *dcPowerLink) probe() {
	gotVersion := false
	for try := 0; try < dcFirmwareProbeTries && !gotVersion && !l.isUpdating(); try++ {
		_, err := l.exchange("\nVERSION", l.timeouts.reply, nil, func(line string) bool {
			_, ok := parseDCVersionLine(line)
			return ok
		})
		gotVersion = err == nil
	}

	var info *dcUpdateInfo
	for try := 0; try < dcFirmwareProbeTries && info == nil && !l.isUpdating(); try++ {
		if got, err := l.queryInfo(nil); err == nil {
			info = &got
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.probing = false
	if l.updating {
		// The update asked for itself, and the extension is asked again
		// when it ends.
		return
	}
	if !gotVersion {
		l.version = ""
	}
	l.info = info
	l.values.forgetFirmware()
	l.probed = true
	l.values.nudge()
	serialLogger.Info().
		Str("version", l.version).
		Bool("updatable", info != nil).
		Msg("DC power extension firmware")
}

func (l *dcPowerLink) queryInfo(cancel <-chan struct{}) (dcUpdateInfo, error) {
	var info dcUpdateInfo
	_, err := l.exchange("\nUPD_INFO", l.timeouts.reply, cancel, func(line string) bool {
		got, ok := parseDCUpdateInfo(line)
		if ok {
			info = got
		}
		return ok
	})
	return info, err
}

func (l *dcPowerLink) isUpdating() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.updating
}

func (l *dcPowerLink) isApplying() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.applying
}

// fail marks the port as unusable.
func (l *dcPowerLink) fail(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.broken == nil {
		l.broken = err
		serialLogger.Error().Err(err).Msg("DC power extension link failed")
	}
}

// shutdown returns when no write to the port is under way. The stop channel
// is closed by then, so no later write starts: the port can be closed.
func (l *dcPowerLink) shutdown() {
	l.txMu.Lock()
	defer l.txMu.Unlock()
}

func (l *dcPowerLink) listen() chan string {
	waiter := make(chan string, 8)
	l.mu.Lock()
	l.waiter, l.question = waiter, nil
	l.mu.Unlock()
	return waiter
}

func (l *dcPowerLink) unlisten() {
	l.mu.Lock()
	l.waiter, l.question = nil, nil
	l.mu.Unlock()
}

// writeLine writes one line to the port and gives up after the write
// timeout. The caller holds txMu.
//
// A write that does not return is a port that takes no data. It cannot be
// interrupted, so the link is marked broken and nothing else is written to
// this port; the stuck write ends when the port is closed by unloading the
// extension, or stays behind until the process ends if the driver does not
// let go even then.
func (l *dcPowerLink) writeLine(line string) error {
	select {
	case <-l.stop:
		return errSerialPortClosed
	default:
	}
	l.mu.Lock()
	broken := l.broken
	l.mu.Unlock()
	if broken != nil {
		return broken
	}

	data := []byte(line + "\n")
	if l.midLine {
		data = append([]byte("\n"), data...)
	}
	done := make(chan error, 1)
	go func() {
		for rest := data; len(rest) > 0; {
			n, err := l.port.Write(rest)
			if err == nil && (n <= 0 || n > len(rest)) {
				err = io.ErrShortWrite
			}
			if err != nil {
				done <- err
				return
			}
			rest = rest[n:]
		}
		done <- nil
	}()

	timer := time.NewTimer(l.timeouts.write)
	defer timer.Stop()
	select {
	case err := <-done:
		l.midLine = err != nil
		if err != nil {
			return fmt.Errorf("writing to the DC power extension failed: %w", err)
		}
		return nil
	case <-timer.C:
		l.fail(errDCPortStalled)
		return errDCPortStalled
	}
}

// await returns the first line that accept takes. Other lines are replies
// that came too late for the command they answered, and are dropped.
func (l *dcPowerLink) await(waiter <-chan string, timeout time.Duration, cancel <-chan struct{}, accept func(line string) bool) (string, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		// A reply that is already here counts, whatever else happened.
		select {
		case line := <-waiter:
			if accept(line) {
				return line, nil
			}
			continue
		default:
		}
		select {
		case line := <-waiter:
			if accept(line) {
				return line, nil
			}
		case <-timer.C:
			return "", errDCNoReply
		case <-cancel:
			return "", errDCFirmwareCancelled
		case <-l.stop:
			return "", errSerialPortClosed
		}
	}
}

// claim takes txMu for a power or update command. A question about the values
// that holds it lets go as soon as the extension is done with it, which is
// after settle at the latest. The extension can take a command when claim
// returns.
func (l *dcPowerLink) claim() error {
	l.urgent.Add(1)
	select {
	case l.hurry <- struct{}{}:
	default:
	}
	l.txMu.Lock()
	l.urgent.Add(-1)

	if wait := time.Until(l.busyUntil); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-l.stop:
			l.txMu.Unlock()
			return errSerialPortClosed
		}
	}
	return nil
}

// exchange sends one command and waits for its reply. Nothing else is
// written to the extension in between.
func (l *dcPowerLink) exchange(command string, timeout time.Duration, cancel <-chan struct{}, accept func(line string) bool) (string, error) {
	if err := l.claim(); err != nil {
		return "", err
	}
	defer l.txMu.Unlock()

	if l.isApplying() {
		return "", errDCFirmwareApplying
	}
	waiter := l.listen()
	defer l.unlisten()
	if err := l.writeLine(command); err != nil {
		return "", err
	}
	return l.await(waiter, timeout, cancel, accept)
}

// send writes a command that has no reply, such as PWR_ON.
func (l *dcPowerLink) send(command string) error {
	if err := l.claim(); err != nil {
		return err
	}
	defer l.txMu.Unlock()

	if l.isApplying() {
		return errDCFirmwareApplying
	}
	// The empty line ends whatever the extension may hold of a broken line.
	err := l.writeLine("\n" + command)
	l.lastSent = time.Now()
	if command == "PWR_ON" && err == nil {
		l.powerOn = dcSentPowerOn{count: l.powerOn.count + 1, at: l.lastSent}
	}
	l.values.nudge()
	return err
}

// step runs one update command whose reply is "UPD;OK;<want>" or
// "UPD;ERR;<code>".
func (l *dcPowerLink) step(name string, command string, timeout time.Duration, cancel <-chan struct{}, want string) error {
	reply, err := l.exchange(command, timeout, cancel, func(line string) bool {
		return line == "UPD;OK;"+want || strings.HasPrefix(line, "UPD;ERR;")
	})
	if errors.Is(err, errDCNoReply) {
		return fmt.Errorf("the extension did not answer %s within %s%w", name, timeout, dcSilent{err})
	}
	if err != nil {
		return err
	}
	if code, isError := strings.CutPrefix(reply, "UPD;ERR;"); isError {
		return dcExtensionError(name, code)
	}
	return nil
}

func (l *dcPowerLink) firmwareState() DCFirmwareState {
	l.mu.Lock()
	defer l.mu.Unlock()

	state := DCFirmwareState{Support: dcFirmwareSupportUnknown}
	if l.update != nil {
		update := *l.update
		state.Update = &update
	}
	// Without readings nothing is known about what is plugged in.
	if l.broken != nil || (!l.updating && !l.aliveLocked(time.Now())) {
		return state
	}
	state.Version = l.version
	if l.probed || l.updating {
		state.Support = dcFirmwareSupportUnsupported
		if l.info != nil {
			state.Support = dcFirmwareSupportSupported
			state.MaxSize = l.info.maxSize
		}
	}
	return state
}

func (l *dcPowerLink) startUpdate(image []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.updating {
		return errors.New("a firmware update of the DC power extension is already running")
	}
	if l.broken != nil {
		return l.broken
	}
	if !l.aliveLocked(time.Now()) {
		return errors.New("the DC power extension sends no readings")
	}
	if !l.probed {
		return errors.New("the DC power extension has not answered yet")
	}
	if l.info == nil {
		return errors.New("the DC power extension needs one update by USB first")
	}
	if len(image) > l.info.maxSize {
		return fmt.Errorf("the firmware file has %d bytes and the extension takes at most %d", len(image), l.info.maxSize)
	}

	l.updating = true
	l.cancelRequested = false
	l.cancel = make(chan struct{})
	l.update = &DCFirmwareUpdateState{
		Phase:      dcFirmwarePhaseChecking,
		BytesTotal: len(image),
		OldVersion: l.version,
	}
	go l.runUpdate(image, l.cancel)
	return nil
}

func (l *dcPowerLink) cancelUpdate() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.updating {
		return errors.New("no firmware update is running")
	}
	if l.applying {
		return errors.New("the extension is installing the firmware")
	}
	if !l.cancelRequested {
		l.cancelRequested = true
		close(l.cancel)
	}
	return nil
}

func (l *dcPowerLink) setPhase(phase string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.update.Phase = phase
}

func (l *dcPowerLink) runUpdate(image []byte, cancel <-chan struct{}) {
	serialLogger.Info().Int("bytes", len(image)).Msg("DC power extension firmware update started")
	newVersion, err := l.transfer(image, cancel)
	l.finishUpdate(newVersion, err)
}

// finishUpdate records the result and gives the extension back to the power
// commands.
func (l *dcPowerLink) finishUpdate(newVersion string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.applying {
		if removeErr := os.Remove(l.markerPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			serialLogger.Warn().Err(removeErr).Msg("cannot remove the DC firmware install marker")
		}
	}
	l.updating = false
	l.applying = false
	// The extension is asked again on its next reading: after an update it
	// runs another firmware, and after a failure its answer shows its state.
	l.probed = false
	if err != nil {
		l.update.Phase = dcFirmwarePhaseFailed
		l.update.Error = err.Error()
		serialLogger.Warn().Err(err).Msg("DC power extension firmware update failed")
		return
	}
	l.update.Phase = dcFirmwarePhaseDone
	l.update.NewVersion = newVersion
	serialLogger.Info().
		Str("from", l.update.OldVersion).
		Str("to", newVersion).
		Msg("DC power extension firmware updated")
}

// abort drops the transfer on the extension. The extension drops a command
// that arrives while it still runs the one before, which is where a cancel
// or an error can catch it, so UPD_ABORT is repeated like a chunk. When the
// extension has stopped answering altogether, once is enough: it drops a
// transfer by itself after 30 s without data.
func (l *dcPowerLink) abort(silent bool) {
	for attempt := 0; ; attempt++ {
		err := l.step("UPD_ABORT", "UPD_ABORT", l.timeouts.reply, nil, "ABORTED")
		if silent || !errors.Is(err, errDCNoReply) || attempt == dcFirmwareChunkRetries {
			return
		}
	}
}

func (l *dcPowerLink) transfer(image []byte, cancel <-chan struct{}) (newVersion string, err error) {
	begun, applied := false, false
	defer func() {
		// Up to UPD_APPLY the extension still runs its old firmware, and
		// dropping the transfer leaves it as it was.
		if err != nil && begun && !applied {
			l.abort(errors.Is(err, errDCNoReply))
		}
	}()
	cancelled := func() bool {
		select {
		case <-cancel:
			return true
		default:
			return false
		}
	}

	info, err := l.queryInfo(cancel)
	if errors.Is(err, errDCNoReply) {
		return "", errors.New("the extension did not answer")
	}
	if err != nil {
		return "", err
	}
	if len(image) > info.maxSize {
		return "", fmt.Errorf("the firmware file has %d bytes and the extension takes at most %d", len(image), info.maxSize)
	}
	if cancelled() {
		return "", errDCFirmwareCancelled
	}

	// A transfer may exist on the extension even when the reply is lost.
	begun = true
	command := fmt.Sprintf("UPD_BEGIN;%d;%08x", len(image), crc32.ChecksumIEEE(image))
	if err := l.step("UPD_BEGIN", command, l.timeouts.slowReply, cancel, "0"); err != nil {
		return "", err
	}

	l.setPhase(dcFirmwarePhaseSending)
	chunk := min(info.chunk, dcFirmwareMaxChunk)
	for offset := 0; offset < len(image); {
		next := min(offset+chunk, len(image))
		command := fmt.Sprintf("UPD_DATA;%d;%s", offset, base64.StdEncoding.EncodeToString(image[offset:next]))
		for attempt := 0; ; attempt++ {
			if cancelled() {
				return "", errDCFirmwareCancelled
			}
			err = l.step("UPD_DATA", command, l.timeouts.reply, cancel, strconv.Itoa(next))
			if !errors.Is(err, errDCNoReply) || attempt == dcFirmwareChunkRetries {
				break
			}
		}
		if errors.Is(err, errDCNoReply) {
			return "", fmt.Errorf("the extension stopped answering at byte %d of %d%w", offset, len(image), dcSilent{err})
		}
		if err != nil {
			return "", err
		}
		offset = next
		l.mu.Lock()
		l.update.BytesSent = offset
		l.mu.Unlock()
	}

	if cancelled() {
		return "", errDCFirmwareCancelled
	}
	l.setPhase(dcFirmwarePhaseVerifying)
	if err := l.step("UPD_END", "UPD_END", l.timeouts.slowReply, cancel, "VERIFIED"); err != nil {
		return "", err
	}

	// From here the update cannot be cancelled, the extension gets no other
	// command and the port stays open until the install has a result.
	waiter, err := l.beginInstall(len(image))
	if errors.Is(err, errDCFirmwareCancelled) || errors.Is(err, errSerialPortClosed) {
		return "", err
	}
	applied = true
	defer l.unlisten()
	if err != nil {
		return "", err
	}
	return l.awaitInstall(waiter, l.timeouts.apply)
}

// beginInstall marks the install as running and writes UPD_APPLY, both with
// the gate of the port held. A switch of the extension that got the gate
// first has closed the port, and nothing is written; one that gets it
// afterwards finds the install running and is refused.
func (l *dcPowerLink) beginInstall(bytesTotal int) (chan string, error) {
	l.gate.Lock()
	defer l.gate.Unlock()
	if err := l.claim(); err != nil {
		return nil, err
	}
	defer l.txMu.Unlock()

	select {
	case <-l.stop:
		return nil, errSerialPortClosed
	default:
	}
	l.mu.Lock()
	if l.cancelRequested {
		l.mu.Unlock()
		return nil, errDCFirmwareCancelled
	}
	l.applying = true
	l.update.Phase = dcFirmwarePhaseApplying
	oldVersion := l.update.OldVersion
	l.mu.Unlock()

	l.writeInstallMarker(dcInstallMarker{
		Deadline:   time.Now().Add(l.timeouts.apply).Unix() + 1,
		OldVersion: oldVersion,
		BytesTotal: bytesTotal,
	})
	waiter := l.listen()
	return waiter, l.writeLine("UPD_APPLY")
}

// awaitInstall waits for the result of UPD_APPLY: the version line that the
// new firmware sends unasked, after the extension confirmed the command.
//
// The extension answers in the order of the commands, so once its reply to
// UPD_APPLY is here, every reply to an earlier VERSION has passed. No
// VERSION is sent while the install runs. A version line after the
// confirmation is therefore the announcement of the firmware that now runs,
// also when it names the version that ran before.
func (l *dcPowerLink) awaitInstall(waiter <-chan string, timeout time.Duration) (string, error) {
	confirmed := false
	reply, err := l.await(waiter, timeout, nil, func(line string) bool {
		if line == "UPD;OK;APPLYING" {
			confirmed = true
			return false
		}
		if strings.HasPrefix(line, "UPD;ERR;") {
			return true
		}
		_, isVersion := parseDCVersionLine(line)
		return isVersion && confirmed
	})
	if errors.Is(err, errDCNoReply) {
		if !confirmed {
			return "", fmt.Errorf("the extension did not confirm the install within %s", timeout)
		}
		return "", fmt.Errorf("the new firmware did not report within %s", timeout)
	}
	if err != nil {
		return "", err
	}
	if code, isError := strings.CutPrefix(reply, "UPD;ERR;"); isError {
		return "", dcExtensionError("UPD_APPLY", code)
	}
	version, _ := parseDCVersionLine(reply)
	return version, nil
}

func (l *dcPowerLink) writeInstallMarker(marker dcInstallMarker) {
	data, err := json.Marshal(marker)
	if err == nil {
		err = os.WriteFile(l.markerPath, data, 0o600)
	}
	if err != nil {
		// The install goes on; only a restart of the KVM during it would
		// not know about it.
		serialLogger.Warn().Err(err).Msg("cannot write the DC firmware install marker")
	}
}

// resumeInstall is called when the port opens. If the KVM stopped while the
// extension installed a firmware and the time for that has not passed, the
// install still counts as running: nothing is written until the new
// firmware reports its version or the time is up. Nothing was sent since
// UPD_APPLY, so a version line in that time is the announcement.
func (l *dcPowerLink) resumeInstall() {
	data, err := os.ReadFile(l.markerPath)
	if err != nil {
		return
	}
	var marker dcInstallMarker
	remaining := time.Duration(0)
	if json.Unmarshal(data, &marker) == nil {
		remaining = time.Until(time.Unix(marker.Deadline, 0))
	}
	if remaining <= 0 {
		_ = os.Remove(l.markerPath)
		return
	}
	// A clock that was set back cannot stretch the wait.
	remaining = min(remaining, l.timeouts.apply)

	l.mu.Lock()
	l.updating = true
	l.applying = true
	l.update = &DCFirmwareUpdateState{
		Phase:      dcFirmwarePhaseApplying,
		BytesSent:  marker.BytesTotal,
		BytesTotal: marker.BytesTotal,
		OldVersion: cleanDCText(marker.OldVersion, dcFirmwareVersionLimit),
	}
	l.mu.Unlock()
	waiter := l.listen()
	serialLogger.Warn().Dur("remaining", remaining).Msg("a DC power extension firmware install was running when the KVM stopped; waiting for its result")

	go func() {
		reply, err := l.await(waiter, remaining, nil, func(line string) bool {
			_, isVersion := parseDCVersionLine(line)
			return isVersion
		})
		l.unlisten()
		if errors.Is(err, errDCNoReply) {
			err = errors.New("the KVM restarted during the install and the new firmware did not report")
		}
		version, _ := parseDCVersionLine(reply)
		l.finishUpdate(version, err)
	}()
}

// sendDCCommand writes a power or restore-mode command to the extension.
func sendDCCommand(command string) error {
	link := extPort.dcPower()
	if link == nil {
		return errDCNotActive
	}
	return link.send(command)
}

// dcFirmwareUploadIdle is how long an upload that nobody continues keeps
// others from starting one.
var dcFirmwareUploadIdle = time.Minute

// dcFirmwareCaller names who uploads a firmware file: a session of the web
// UI or an API token.
type dcFirmwareCaller struct {
	session *Session
	token   string
}

func newDCFirmwareCaller(session *Session, token *APIToken) dcFirmwareCaller {
	caller := dcFirmwareCaller{session: session}
	if token != nil {
		caller.token = token.ID
	}
	return caller
}

// dcFirmwareUpload holds the firmware file while one client sends it in
// pieces, so that a file of some hundred KB fits every RPC transport. It
// belongs to the caller that started it.
var dcFirmwareUpload struct {
	mu      sync.Mutex
	owner   dcFirmwareCaller
	data    []byte
	touched time.Time
}

// dropDCFirmwareUpload forgets the uploaded file: of one session when that
// session ends, of everybody when session is nil.
func dropDCFirmwareUpload(session *Session) {
	dcFirmwareUpload.mu.Lock()
	defer dcFirmwareUpload.mu.Unlock()
	if session == nil || dcFirmwareUpload.owner.session == session {
		dcFirmwareUpload.data = nil
		dcFirmwareUpload.owner = dcFirmwareCaller{}
	}
}

func rpcGetDCFirmwareState() (DCFirmwareState, error) {
	link := extPort.dcPower()
	if link == nil {
		return DCFirmwareState{Support: dcFirmwareSupportUnknown}, nil
	}
	return link.firmwareState(), nil
}

// rpcUploadDCFirmwareChunk stores a piece of the firmware file. The piece at
// offset 0 starts a new file; every other one must follow the last piece of
// the same caller. One caller uploads at a time.
func rpcUploadDCFirmwareChunk(session *Session, token *APIToken, offset int, data string) (int, error) {
	if extPort.dcPower() == nil {
		return 0, errDCNotActive
	}
	piece, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return 0, fmt.Errorf("the data is not valid base64: %w", err)
	}
	caller := newDCFirmwareCaller(session, token)

	dcFirmwareUpload.mu.Lock()
	defer dcFirmwareUpload.mu.Unlock()
	upload := &dcFirmwareUpload
	theirs := len(upload.data) > 0 && upload.owner != caller
	if theirs && time.Since(upload.touched) < dcFirmwareUploadIdle {
		return 0, errors.New("someone else is uploading a firmware file")
	}
	if offset == 0 || theirs {
		upload.data = nil
		upload.owner = caller
	}
	if offset != len(upload.data) {
		return 0, fmt.Errorf("expected the piece at offset %d, got offset %d", len(upload.data), offset)
	}
	if len(upload.data)+len(piece) > dcFirmwareMaxFileSize {
		upload.data = nil
		return 0, fmt.Errorf("the firmware file is larger than %d bytes", dcFirmwareMaxFileSize)
	}
	upload.data = append(upload.data, piece...)
	upload.touched = time.Now()
	return len(upload.data), nil
}

// rpcStartDCFirmwareUpdate starts sending the file the caller uploaded to the
// extension. size and crc32 (of the whole file, 8 hex digits) say which file
// the caller means: the one the user chose and confirmed. Anything else in
// the upload, such as a file that is not complete, is refused.
func rpcStartDCFirmwareUpdate(session *Session, token *APIToken, size int, checksum string) error {
	link := extPort.dcPower()
	if link == nil {
		return errDCNotActive
	}
	caller := newDCFirmwareCaller(session, token)

	dcFirmwareUpload.mu.Lock()
	var image []byte
	if dcFirmwareUpload.owner == caller {
		image = dcFirmwareUpload.data
		dcFirmwareUpload.data = nil
		dcFirmwareUpload.owner = dcFirmwareCaller{}
	}
	dcFirmwareUpload.mu.Unlock()

	if len(image) == 0 {
		return errors.New("no firmware file of yours is uploaded")
	}
	if len(image) != size || !strings.EqualFold(fmt.Sprintf("%08x", crc32.ChecksumIEEE(image)), checksum) {
		return errors.New("the uploaded file is not the one that was chosen")
	}
	if err := checkDCFirmwareImage(image); err != nil {
		return err
	}
	return link.startUpdate(image)
}

func rpcCancelDCFirmwareUpdate() error {
	link := extPort.dcPower()
	if link == nil {
		return errDCNotActive
	}
	return link.cancelUpdate()
}
