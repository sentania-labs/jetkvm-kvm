package kvm

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jetkvm/kvm/internal/sync"
)

// The DC power extension reports its firmware version and, from the firmware
// that supports it, takes a new firmware image over the same serial link that
// carries its readings and the power commands.
//
// Lines from the extension are of three kinds. A reading is
// "<state>;<mV>;<mA>;<mW>[;<restore_mode>]" and arrives about once a second.
// "EXTVER;<name>;<version>" answers VERSION and is also sent unasked by a
// firmware that has just been installed. Every reply to an update command
// starts with "UPD;". One goroutine reads the port (runDCControl) and hands
// each line that is not a reading to the dcPowerLink, which passes it to the
// command that waits for it.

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
	// silence is the gap between readings after which the extension is
	// taken to have been restarted or replaced, and is asked again.
	silence time.Duration
}

var dcLinkDefaultTimeouts = dcLinkTimeouts{
	reply:     2 * time.Second,
	slowReply: 10 * time.Second,
	apply:     30 * time.Second,
	silence:   5 * time.Second,
}

var (
	errDCNoReply           = errors.New("no reply from the DC power extension")
	errDCFirmwareApplying  = errors.New("the DC power extension is installing a firmware update and takes no commands until it has finished; try again in a moment")
	errDCFirmwareCancelled = errors.New("the update was cancelled; the extension keeps its current firmware")
	errDCNotActive         = errors.New("the DC power extension is not active")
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
	// the extension has been asked.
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
	return dcUpdateInfo{maxSize: maxSize, chunk: chunk, state: fields[5]}, true
}

// checkDCFirmwareImage tells whether data is a whole, intact firmware file
// for the DC power extension.
func checkDCFirmwareImage(data []byte) error {
	if len(data) < dcFirmwareHeaderSize || string(data[:4]) != dcFirmwareMagic {
		return errors.New("this is not a firmware file for the DC power extension (.upd)")
	}
	if version := binary.LittleEndian.Uint32(data[4:8]); version != 1 {
		return fmt.Errorf("this firmware file has format version %d, and only version 1 is understood", version)
	}
	payload := data[dcFirmwareHeaderSize:]
	if size := binary.LittleEndian.Uint32(data[8:12]); len(payload) == 0 || uint64(size) != uint64(len(payload)) {
		return fmt.Errorf("the firmware file is incomplete or damaged: its header announces %d bytes of firmware and it holds %d", size, len(payload))
	}
	if binary.LittleEndian.Uint32(data[12:16]) != crc32.ChecksumIEEE(payload) {
		return errors.New("the firmware file is damaged: its checksum does not match its content")
	}
	return nil
}

func dcExtensionError(step string, code string) error {
	reasons := map[string]string{
		"busy":     "the extension is busy with another update",
		"size":     "the extension does not accept a firmware of this size",
		"offset":   "the extension received the data out of order",
		"encoding": "the extension could not decode the data it received",
		"crc":      "the firmware did not arrive intact (checksum mismatch)",
		"image":    "the extension refused the file: it is not a firmware it can run",
		"state":    "the extension was not ready for this step",
		"flash":    "the extension could not write its flash memory",
	}
	reason, known := reasons[code]
	if !known {
		reason = "the extension reported an error"
	}
	return fmt.Errorf("%s (error %q on %s)", reason, code, step)
}

// dcPowerLink is the command side of the serial link to the DC power
// extension. It lives as long as the port is open for that extension.
type dcPowerLink struct {
	port     io.Writer
	stop     <-chan struct{}
	timeouts dcLinkTimeouts

	// txMu is held for every line written, and by a command that expects a
	// reply until that reply has arrived or timed out. The extension gets
	// one command at a time, and a power command is never written while it
	// is busy with an update command.
	txMu sync.Mutex

	mu          sync.Mutex
	waiter      chan string
	version     string
	info        *dcUpdateInfo
	probed      bool
	probing     bool
	lastReading time.Time

	updating        bool
	applying        bool
	cancelRequested bool
	update          *DCFirmwareUpdateState
}

func newDCPowerLink(port io.Writer, stop <-chan struct{}) *dcPowerLink {
	return &dcPowerLink{port: port, stop: stop, timeouts: dcLinkDefaultTimeouts}
}

// handleLine takes a line the extension sent and reports whether it was a
// version line or a reply to an update command, and so not a reading.
func (l *dcPowerLink) handleLine(line string) bool {
	isVersion := strings.HasPrefix(line, "EXTVER;")
	if !isVersion && !strings.HasPrefix(line, "UPD;") {
		return false
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if isVersion {
		if fields := strings.Split(line, ";"); len(fields) >= 3 {
			l.version = cleanDCFirmwareVersion(fields[2])
		}
	}
	if l.waiter != nil {
		select {
		case l.waiter <- line:
		default:
		}
	}
	return true
}

func cleanDCFirmwareVersion(version string) string {
	version = strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return -1
		}
		return r
	}, version)
	if len(version) > dcFirmwareVersionLimit {
		version = version[:dcFirmwareVersionLimit]
	}
	return version
}

// sawReading notes that the extension is alive. The first reading, and the
// first one after a silence, makes the link ask for the version and for the
// update capability: the extension may have been plugged in, restarted or
// given another firmware since the last answer.
func (l *dcPowerLink) sawReading() {
	now := time.Now()

	l.mu.Lock()
	if !l.lastReading.IsZero() && now.Sub(l.lastReading) >= l.timeouts.silence && !l.updating {
		l.probed = false
	}
	l.lastReading = now
	start := !l.probed && !l.probing && !l.updating
	if start {
		l.probing = true
	}
	l.mu.Unlock()

	if start {
		go l.probe()
	}
}

func (l *dcPowerLink) probe() {
	gotVersion := false
	for try := 0; try < dcFirmwareProbeTries && !gotVersion && !l.isUpdating(); try++ {
		_, err := l.exchange("\nVERSION", l.timeouts.reply, func(line string) bool {
			return strings.HasPrefix(line, "EXTVER;")
		})
		gotVersion = err == nil
	}

	var info *dcUpdateInfo
	for try := 0; try < dcFirmwareProbeTries && info == nil && !l.isUpdating(); try++ {
		if got, err := l.queryInfo(); err == nil {
			info = &got
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	l.probing = false
	if l.updating {
		// The update asked for itself, and asks again when it ends.
		return
	}
	if !gotVersion {
		l.version = ""
	}
	l.info = info
	l.probed = true
	serialLogger.Info().
		Str("version", l.version).
		Bool("updatable", info != nil).
		Msg("DC power extension firmware")
}

func (l *dcPowerLink) queryInfo() (dcUpdateInfo, error) {
	var info dcUpdateInfo
	_, err := l.exchange("\nUPD_INFO", l.timeouts.reply, func(line string) bool {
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

func (l *dcPowerLink) listen() chan string {
	waiter := make(chan string, 8)
	l.mu.Lock()
	l.waiter = waiter
	l.mu.Unlock()
	return waiter
}

func (l *dcPowerLink) unlisten() {
	l.mu.Lock()
	l.waiter = nil
	l.mu.Unlock()
}

func (l *dcPowerLink) writeLine(line string) error {
	_, err := l.port.Write([]byte(line + "\n"))
	return err
}

// await returns the first line that accept takes. Other lines are replies
// that came too late for the command they answered, and are dropped.
func (l *dcPowerLink) await(waiter <-chan string, timeout time.Duration, accept func(line string) bool) (string, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case line := <-waiter:
			if accept(line) {
				return line, nil
			}
		case <-timer.C:
			return "", errDCNoReply
		case <-l.stop:
			return "", errSerialPortClosed
		}
	}
}

// exchange sends one command and waits for its reply. Nothing else is
// written to the extension in between.
func (l *dcPowerLink) exchange(command string, timeout time.Duration, accept func(line string) bool) (string, error) {
	l.txMu.Lock()
	defer l.txMu.Unlock()

	if l.isApplying() {
		return "", errDCFirmwareApplying
	}
	waiter := l.listen()
	defer l.unlisten()
	if err := l.writeLine(command); err != nil {
		return "", err
	}
	return l.await(waiter, timeout, accept)
}

// send writes a command that has no reply, such as PWR_ON.
func (l *dcPowerLink) send(command string) error {
	l.txMu.Lock()
	defer l.txMu.Unlock()

	if l.isApplying() {
		return errDCFirmwareApplying
	}
	// The empty line ends whatever the extension may hold of a broken line.
	return l.writeLine("\n" + command)
}

// step runs one update command whose reply is "UPD;OK;<want>" or
// "UPD;ERR;<code>".
func (l *dcPowerLink) step(name string, command string, timeout time.Duration, want string) error {
	reply, err := l.exchange(command, timeout, func(line string) bool {
		return line == "UPD;OK;"+want || strings.HasPrefix(line, "UPD;ERR;")
	})
	if errors.Is(err, errDCNoReply) {
		return fmt.Errorf("the extension did not answer %s within %s: %w", name, timeout, err)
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

	state := DCFirmwareState{Version: l.version, Support: dcFirmwareSupportUnknown}
	if l.probed || l.updating {
		state.Support = dcFirmwareSupportUnsupported
		if l.info != nil {
			state.Support = dcFirmwareSupportSupported
			state.MaxSize = l.info.maxSize
		}
	}
	if l.update != nil {
		update := *l.update
		state.Update = &update
	}
	return state
}

func (l *dcPowerLink) startUpdate(image []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.updating {
		return errors.New("a firmware update of the DC power extension is already running")
	}
	if !l.probed {
		return errors.New("the DC power extension has not reported yet whether it can be updated; check that it is connected and try again")
	}
	if l.info == nil {
		return errors.New("the firmware on this DC power extension cannot be updated from the KVM; update it once by USB first")
	}
	if len(image) > l.info.maxSize {
		return fmt.Errorf("the firmware file has %d bytes and the extension takes at most %d", len(image), l.info.maxSize)
	}

	l.updating = true
	l.cancelRequested = false
	l.update = &DCFirmwareUpdateState{
		Phase:      dcFirmwarePhaseChecking,
		BytesTotal: len(image),
		OldVersion: l.version,
	}
	go l.runUpdate(image)
	return nil
}

func (l *dcPowerLink) cancelUpdate() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if !l.updating {
		return errors.New("no firmware update is running")
	}
	if l.applying {
		return errors.New("the extension is installing the firmware; the update can no longer be cancelled")
	}
	l.cancelRequested = true
	return nil
}

func (l *dcPowerLink) cancelled() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cancelRequested
}

func (l *dcPowerLink) setPhase(phase string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.update.Phase = phase
}

func (l *dcPowerLink) runUpdate(image []byte) {
	serialLogger.Info().Int("bytes", len(image)).Msg("DC power extension firmware update started")
	err := l.transfer(image)

	l.mu.Lock()
	defer l.mu.Unlock()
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
	l.update.NewVersion = l.version
	serialLogger.Info().
		Str("from", l.update.OldVersion).
		Str("to", l.update.NewVersion).
		Msg("DC power extension firmware updated")
}

func (l *dcPowerLink) transfer(image []byte) (err error) {
	begun, applied := false, false
	defer func() {
		// Up to UPD_APPLY the extension still runs its old firmware, and
		// dropping the transfer leaves it as it was.
		if err != nil && begun && !applied {
			_ = l.step("UPD_ABORT", "UPD_ABORT", l.timeouts.reply, "ABORTED")
		}
	}()

	info, err := l.queryInfo()
	if errors.Is(err, errDCNoReply) {
		return errors.New("the extension did not answer; check that it is connected")
	}
	if err != nil {
		return err
	}
	if len(image) > info.maxSize {
		return fmt.Errorf("the firmware file has %d bytes and the extension takes at most %d", len(image), info.maxSize)
	}
	if l.cancelled() {
		return errDCFirmwareCancelled
	}

	// A transfer may exist on the extension even when the reply is lost.
	begun = true
	command := fmt.Sprintf("UPD_BEGIN;%d;%08x", len(image), crc32.ChecksumIEEE(image))
	if err := l.step("UPD_BEGIN", command, l.timeouts.slowReply, "0"); err != nil {
		return err
	}

	l.setPhase(dcFirmwarePhaseSending)
	chunk := min(info.chunk, dcFirmwareMaxChunk)
	for offset := 0; offset < len(image); {
		if l.cancelled() {
			return errDCFirmwareCancelled
		}
		next := min(offset+chunk, len(image))
		command := fmt.Sprintf("UPD_DATA;%d;%s", offset, base64.StdEncoding.EncodeToString(image[offset:next]))
		for attempt := 0; ; attempt++ {
			err = l.step("UPD_DATA", command, l.timeouts.reply, strconv.Itoa(next))
			if !errors.Is(err, errDCNoReply) || attempt == dcFirmwareChunkRetries {
				break
			}
		}
		if errors.Is(err, errDCNoReply) {
			return fmt.Errorf("the extension stopped answering at byte %d of %d, after %d attempts", offset, len(image), dcFirmwareChunkRetries+1)
		}
		if err != nil {
			return err
		}
		offset = next
		l.mu.Lock()
		l.update.BytesSent = offset
		l.mu.Unlock()
	}

	l.setPhase(dcFirmwarePhaseVerifying)
	if err := l.step("UPD_END", "UPD_END", l.timeouts.slowReply, "VERIFIED"); err != nil {
		return err
	}

	// From here the update cannot be cancelled, and the extension gets no
	// other command until its new firmware reports its version.
	l.txMu.Lock()
	l.mu.Lock()
	if l.cancelRequested {
		l.mu.Unlock()
		l.txMu.Unlock()
		return errDCFirmwareCancelled
	}
	l.applying = true
	l.update.Phase = dcFirmwarePhaseApplying
	l.mu.Unlock()
	applied = true
	waiter := l.listen()
	defer l.unlisten()
	err = l.writeLine("UPD_APPLY")
	l.txMu.Unlock()
	if err != nil {
		return err
	}

	reply, err := l.await(waiter, l.timeouts.apply, func(line string) bool {
		return strings.HasPrefix(line, "EXTVER;") || strings.HasPrefix(line, "UPD;ERR;")
	})
	if errors.Is(err, errDCNoReply) {
		return fmt.Errorf("the extension did not report back within %s of installing the firmware; %s. Check the power output and the extension", l.timeouts.apply, l.versionAfterSilentApply())
	}
	if err != nil {
		return err
	}
	if code, isError := strings.CutPrefix(reply, "UPD;ERR;"); isError {
		return dcExtensionError("UPD_APPLY", code)
	}
	return nil
}

// versionAfterSilentApply asks the extension once for its version when the
// new firmware did not announce itself. An answer does not tell whether the
// firmware was installed, since the file may hold the version that already
// ran, so the update still counts as failed; the answer goes into the reason.
func (l *dcPowerLink) versionAfterSilentApply() string {
	l.mu.Lock()
	l.applying = false
	l.mu.Unlock()

	reply, err := l.exchange("\nVERSION", l.timeouts.reply, func(line string) bool {
		return strings.HasPrefix(line, "EXTVER;")
	})
	if err != nil {
		return "it does not answer now either"
	}
	fields := strings.Split(reply, ";")
	if len(fields) < 3 {
		return "it answers, without a version"
	}
	return fmt.Sprintf("asked for it, it now reports version %s", cleanDCFirmwareVersion(fields[2]))
}

// sendDCCommand writes a power or restore-mode command to the extension.
func sendDCCommand(command string) error {
	if link := extPort.dcPower(); link != nil {
		return link.send(command)
	}
	return extPort.write([]byte("\n" + command + "\n"))
}

// dcFirmwareUpload holds the firmware file while the client sends it in
// pieces, so that a file of some hundred KB fits every RPC transport.
var dcFirmwareUpload struct {
	mu   sync.Mutex
	data []byte
}

func rpcGetDCFirmwareState() (DCFirmwareState, error) {
	link := extPort.dcPower()
	if link == nil {
		return DCFirmwareState{Support: dcFirmwareSupportUnknown}, nil
	}
	return link.firmwareState(), nil
}

// rpcUploadDCFirmwareChunk stores a piece of the firmware file. The piece at
// offset 0 starts a new file; every other one must follow the last.
func rpcUploadDCFirmwareChunk(offset int, data string) (int, error) {
	if extPort.dcPower() == nil {
		return 0, errDCNotActive
	}
	piece, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return 0, fmt.Errorf("the data is not valid base64: %w", err)
	}

	dcFirmwareUpload.mu.Lock()
	defer dcFirmwareUpload.mu.Unlock()
	if offset == 0 {
		dcFirmwareUpload.data = nil
	}
	if offset != len(dcFirmwareUpload.data) {
		return 0, fmt.Errorf("expected the piece at offset %d, got offset %d", len(dcFirmwareUpload.data), offset)
	}
	if len(dcFirmwareUpload.data)+len(piece) > dcFirmwareMaxFileSize {
		dcFirmwareUpload.data = nil
		return 0, fmt.Errorf("the firmware file is larger than %d bytes", dcFirmwareMaxFileSize)
	}
	dcFirmwareUpload.data = append(dcFirmwareUpload.data, piece...)
	return len(dcFirmwareUpload.data), nil
}

// rpcStartDCFirmwareUpdate checks the uploaded file and, when it is a whole
// firmware image, starts sending it to the extension.
func rpcStartDCFirmwareUpdate() error {
	link := extPort.dcPower()
	if link == nil {
		return errDCNotActive
	}

	dcFirmwareUpload.mu.Lock()
	image := dcFirmwareUpload.data
	dcFirmwareUpload.data = nil
	dcFirmwareUpload.mu.Unlock()

	if len(image) == 0 {
		return errors.New("no firmware file was uploaded")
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
