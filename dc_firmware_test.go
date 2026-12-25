package kvm

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.bug.st/serial"
)

// fakeDCExtension plays the DC power extension on a fake serial port: the
// readings, VERSION and the firmware update commands.
type fakeDCExtension struct {
	port *fakeSerialPort
	out  chan string

	mu       sync.Mutex
	commands []string

	version        string
	answersVersion bool
	updatable      bool
	maxSize        int
	chunk          int
	// fragment delivers every line in two pieces, as a UART may.
	fragment bool

	// fail answers a command with an error code, skip handles it without a
	// reply, ignore drops it unhandled. skip and ignore count down.
	fail   map[string]string
	skip   map[string]int
	ignore map[string]int
	// failAtOffset limits fail["UPD_DATA"] to the chunk at that offset.
	failAtOffset int
	// dataDelay is how long the extension takes to store a chunk.
	dataDelay time.Duration
	// busyAfterData keeps the port busy that long after the reply to a
	// chunk is on its way.
	busyAfterData time.Duration
	// lateDuplicates answers every chunk a second time.
	lateDuplicates bool

	newVersion string
	// applyGate, when set, holds back the version line of the new firmware.
	applyGate chan struct{}
	// noNewVersion keeps the new firmware from reporting its version.
	noNewVersion bool

	// beforeApplying are lines sent ahead of the reply to UPD_APPLY, and
	// noApplying leaves that reply out.
	beforeApplying []string
	noApplying     bool
	// ignoreOffset drops every chunk at that offset unhandled.
	ignoreOffset int
	// stallOn blocks the write of a line that holds it until the port
	// closes. failOn and shortOn let half of such a line through, once,
	// with and without an error.
	stallOn string
	failOn  string
	shortOn string
	// seen gets the name of every command, when a test listens.
	seen chan string

	// values answers the questions about the values; without it they stay
	// unanswered, as with a firmware that has none. valuesAfterUpdate takes its place
	// after an install.
	values            *fakeDCValues
	valuesAfterUpdate *fakeDCValues
	// powered are the power commands it carried out.
	powered []string
	// timeouts replaces dcTestTimeouts, which has no poll.
	timeouts *dcLinkTimeouts

	closedWrites atomic.Int32
	rxMu         sync.Mutex
	rx           []byte

	state    string
	size     int
	crc      string
	stored   []byte
	lastData string
	applied  []byte
}

type fakeDCPort struct {
	*fakeSerialPort
	ext *fakeDCExtension
}

func (p fakeDCPort) Write(data []byte) (int, error) {
	x := p.ext
	if p.isClosed() {
		x.closedWrites.Add(1)
	}
	holds := func(part *string) bool {
		x.mu.Lock()
		defer x.mu.Unlock()
		if *part == "" || !strings.Contains(string(data), *part) {
			return false
		}
		if part != &x.stallOn {
			*part = ""
		}
		return true
	}
	if holds(&x.stallOn) {
		<-p.closed
		return 0, errors.New("port closed")
	}
	fail, short := holds(&x.failOn), holds(&x.shortOn)
	if fail || short {
		data = data[:len(data)/2]
	}
	n, err := p.fakeSerialPort.Write(data)
	if err != nil {
		return n, err
	}
	x.feed(data)
	if fail {
		return n, errors.New("input/output error")
	}
	return n, nil
}

// feed takes bytes as they arrive on the wire and runs every complete line.
func (x *fakeDCExtension) feed(data []byte) {
	x.rxMu.Lock()
	defer x.rxMu.Unlock()
	x.rx = append(x.rx, data...)
	for {
		end := bytes.IndexByte(x.rx, '\n')
		if end < 0 {
			return
		}
		line := string(x.rx[:end])
		x.rx = x.rx[end+1:]
		if line != "" {
			x.handle(line)
		}
	}
}

var originalDCInstallMarkerPath = dcFirmwareInstallMarkerPath

var dcTestTimeouts = dcLinkTimeouts{
	reply:     150 * time.Millisecond,
	slowReply: 300 * time.Millisecond,
	apply:     500 * time.Millisecond,
	silence:   time.Hour,
	write:     250 * time.Millisecond,
}

// useFakeDCExtension activates the DC power extension on a port that the
// returned fake answers. configure runs before the port opens.
func useFakeDCExtension(t *testing.T, configure func(*fakeDCExtension)) *fakeDCExtension {
	t.Helper()
	ext := &fakeDCExtension{
		port:           newFakeSerialPort(),
		out:            make(chan string, 4096),
		version:        "0.2.0-dev202601010000",
		newVersion:     "0.2.0-dev202601020000",
		answersVersion: true,
		updatable:      true,
		maxSize:        400 * 1024,
		chunk:          128,
		state:          "idle",
		failAtOffset:   -1,
		ignoreOffset:   -1,
		fail:           map[string]string{},
		skip:           map[string]int{},
		ignore:         map[string]int{},
	}
	if configure != nil {
		configure(ext)
	}

	originalTimeouts, originalMarker := dcLinkDefaultTimeouts, dcFirmwareInstallMarkerPath
	dcLinkDefaultTimeouts = dcTestTimeouts
	if ext.timeouts != nil {
		dcLinkDefaultTimeouts = *ext.timeouts
	}
	if dcFirmwareInstallMarkerPath == originalDCInstallMarkerPath {
		dcFirmwareInstallMarkerPath = filepath.Join(t.TempDir(), "install.json")
	}
	originalPort := extPort
	extPort = newExtensionPort(func(*serial.Mode) (serial.Port, error) {
		return fakeDCPort{fakeSerialPort: ext.port, ext: ext}, nil
	})
	pumped := make(chan struct{})
	go ext.pump(pumped)
	t.Cleanup(func() {
		// The port cannot be closed while an install runs.
		deadline := time.Now().Add(5 * time.Second)
		for extPort.activate("") != nil && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		_ = ext.port.Close()
		<-pumped
		extPort = originalPort
		dcLinkDefaultTimeouts, dcFirmwareInstallMarkerPath = originalTimeouts, originalMarker
		dropDCFirmwareUpload(nil)
		dcStateMu.Lock()
		dcState = DCPowerState{}
		dcStateMu.Unlock()
	})

	if err := extPort.activate("dc-power"); err != nil {
		t.Fatal(err)
	}
	return ext
}

func (x *fakeDCExtension) pump(done chan<- struct{}) {
	defer close(done)
	deliver := func(data string) bool {
		select {
		case x.port.rx <- []byte(data):
			return true
		case <-x.port.closed:
			return false
		}
	}
	for {
		select {
		case line := <-x.out:
			line += "\n"
			x.mu.Lock()
			fragment := x.fragment
			x.mu.Unlock()
			if fragment && len(line) > 3 {
				if !deliver(line[:len(line)/2]) {
					return
				}
				line = line[len(line)/2:]
			}
			if !deliver(line) {
				return
			}
		case <-x.port.closed:
			return
		}
	}
}

func (x *fakeDCExtension) reading(line string) { x.out <- line }

func (x *fakeDCExtension) set(change func()) {
	x.mu.Lock()
	defer x.mu.Unlock()
	change()
}

func (x *fakeDCExtension) executed() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]string(nil), x.powered...)
}

func (x *fakeDCExtension) received() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return append([]string(nil), x.commands...)
}

func (x *fakeDCExtension) count(prefix string) int {
	n := 0
	for _, command := range x.received() {
		if strings.HasPrefix(command, prefix) {
			n++
		}
	}
	return n
}

func (x *fakeDCExtension) appliedImage() []byte {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.applied
}

func (x *fakeDCExtension) handle(line string) {
	x.mu.Lock()
	x.commands = append(x.commands, line)
	name, args, _ := strings.Cut(line, ";")
	if x.seen != nil {
		select {
		case x.seen <- name:
		default:
		}
	}
	if name == "UPD_DATA" && x.dataDelay > 0 {
		delay := x.dataDelay
		x.mu.Unlock()
		time.Sleep(delay)
		x.mu.Lock()
	}
	defer x.mu.Unlock()

	if x.values != nil && x.values.pending {
		x.values.dropped = append(x.values.dropped, line)
		return
	}
	if name == "VERSION" {
		if x.answersVersion {
			x.out <- "EXTVER;jetkvm-dc;" + x.version
		}
		return
	}
	if strings.HasPrefix(name, "STAT_") || name == "UPD_LAST" {
		if x.values != nil {
			x.values.handle(x, line)
		}
		return
	}
	if strings.HasPrefix(name, "PWR_") {
		x.powered = append(x.powered, line)
	}
	if !x.updatable || !strings.HasPrefix(name, "UPD_") {
		return
	}
	if x.ignore[name] > 0 {
		x.ignore[name]--
		return
	}
	if offset, _, _ := strings.Cut(args, ";"); name == "UPD_DATA" && x.ignoreOffset >= 0 && offset == strconv.Itoa(x.ignoreOffset) {
		return
	}

	reply := x.answer(name, args)
	if x.skip[name] > 0 {
		x.skip[name]--
		return
	}
	if reply == "UPD;OK;APPLYING" {
		for _, line := range x.beforeApplying {
			x.out <- line
		}
	}
	if reply != "UPD;OK;APPLYING" || !x.noApplying {
		x.out <- reply
	}
	if name == "UPD_DATA" && x.busyAfterData > 0 {
		busy := x.busyAfterData
		x.mu.Unlock()
		time.Sleep(busy)
		x.mu.Lock()
	}
	if name == "UPD_DATA" && x.lateDuplicates {
		x.out <- reply
	}
	if reply != "UPD;OK;APPLYING" {
		return
	}
	x.version = x.newVersion
	if x.valuesAfterUpdate != nil {
		x.values = x.valuesAfterUpdate
	}
	if x.noNewVersion {
		return
	}
	announce := "EXTVER;jetkvm-dc;" + x.version
	if gate := x.applyGate; gate != nil {
		go func() {
			select {
			case <-gate:
				x.out <- announce
			case <-x.port.closed:
			}
		}()
		return
	}
	x.out <- announce
}

func (x *fakeDCExtension) answer(name string, args string) string {
	if code := x.fail[name]; code != "" {
		offset, _, _ := strings.Cut(args, ";")
		if name != "UPD_DATA" || x.failAtOffset < 0 || offset == strconv.Itoa(x.failAtOffset) {
			return "UPD;ERR;" + code
		}
	}

	switch name {
	case "UPD_INFO":
		return fmt.Sprintf("UPD;INFO;1;%d;%d;%s", x.maxSize, x.chunk, x.state)
	case "UPD_BEGIN":
		size, crc, _ := strings.Cut(args, ";")
		n, err := strconv.Atoi(size)
		if err != nil || n <= 0 || n > x.maxSize || len(crc) != 8 {
			return "UPD;ERR;size"
		}
		x.state, x.size, x.crc, x.stored, x.lastData = "receiving", n, crc, nil, ""
		return "UPD;OK;0"
	case "UPD_DATA":
		if x.state != "receiving" {
			return "UPD;ERR;state"
		}
		if args == x.lastData {
			return fmt.Sprintf("UPD;OK;%d", len(x.stored))
		}
		offset, encoded, _ := strings.Cut(args, ";")
		if offset != strconv.Itoa(len(x.stored)) {
			return "UPD;ERR;offset"
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return "UPD;ERR;encoding"
		}
		if len(data) > x.chunk || len(x.stored)+len(data) > x.size {
			return "UPD;ERR;size"
		}
		x.stored = append(x.stored, data...)
		x.lastData = args
		return fmt.Sprintf("UPD;OK;%d", len(x.stored))
	case "UPD_END":
		if x.state != "receiving" {
			return "UPD;ERR;state"
		}
		if len(x.stored) != x.size || fmt.Sprintf("%08x", crc32.ChecksumIEEE(x.stored)) != x.crc {
			return "UPD;ERR;crc"
		}
		if checkDCFirmwareImage(x.stored) != nil {
			return "UPD;ERR;image"
		}
		x.state = "verified"
		return "UPD;OK;VERIFIED"
	case "UPD_APPLY":
		if x.state != "verified" {
			return "UPD;ERR;state"
		}
		x.state, x.applied = "idle", x.stored
		return "UPD;OK;APPLYING"
	case "UPD_ABORT":
		x.state, x.stored, x.lastData = "idle", nil, ""
		return "UPD;OK;ABORTED"
	}
	return "UPD;ERR;state"
}

func dcFirmwareImage(payloadSize int) []byte {
	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte(i*7 + i/251)
	}
	return dcFirmwareFile(payload)
}

// dcFirmwareFile puts the header of a .upd file in front of payload.
func dcFirmwareFile(payload []byte) []byte {
	image := make([]byte, dcFirmwareHeaderSize, dcFirmwareHeaderSize+len(payload))
	copy(image, dcFirmwareMagic)
	binary.LittleEndian.PutUint32(image[4:], 1)
	binary.LittleEndian.PutUint32(image[8:], uint32(len(payload)))
	binary.LittleEndian.PutUint32(image[12:], crc32.ChecksumIEEE(payload))
	return append(image, payload...)
}

func dcFirmwareState(t *testing.T) DCFirmwareState {
	t.Helper()
	state, err := rpcGetDCFirmwareState()
	if err != nil {
		t.Fatal(err)
	}
	return state
}

// probeDCExtension sends a reading and waits until the KVM has asked the
// extension for its version and its update capability.
func probeDCExtension(t *testing.T, ext *fakeDCExtension) DCFirmwareState {
	t.Helper()
	ext.reading("1;19420.00;1094.73;21279.30;1")
	eventually(t, "the answer on the update capability", func() bool {
		return dcFirmwareState(t).Support != dcFirmwareSupportUnknown
	})
	return dcFirmwareState(t)
}

func uploadDCFirmware(t *testing.T, image []byte) {
	t.Helper()
	const piece = 1000
	for offset := 0; offset < len(image); offset += piece {
		end := min(offset+piece, len(image))
		got, err := rpcUploadDCFirmwareChunk(nil, nil, offset, base64.StdEncoding.EncodeToString(image[offset:end]))
		if err != nil {
			t.Fatal(err)
		}
		if got != end {
			t.Fatalf("upload reports %d bytes stored after the piece that ends at %d", got, end)
		}
	}
}

// startUploadedDCFirmware starts the update with the size and checksum of
// image, as the web UI does for the file the user chose.
func startUploadedDCFirmware(image []byte) error {
	return rpcStartDCFirmwareUpdate(nil, nil, len(image), fmt.Sprintf("%08x", crc32.ChecksumIEEE(image)))
}

func startDCFirmwareUpdate(t *testing.T, image []byte) {
	t.Helper()
	uploadDCFirmware(t, image)
	if err := startUploadedDCFirmware(image); err != nil {
		t.Fatal(err)
	}
}

func waitDCFirmwareUpdate(t *testing.T) DCFirmwareUpdateState {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		update := dcFirmwareState(t).Update
		if update != nil && (update.Phase == dcFirmwarePhaseDone || update.Phase == dcFirmwarePhaseFailed) {
			return *update
		}
		if time.Now().After(deadline) {
			t.Fatalf("the update did not end; state %+v", update)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestDCFirmwareVersionAndCapabilityAreReadAfterTheFirstReading(t *testing.T) {
	ext := useFakeDCExtension(t, nil)

	if state := dcFirmwareState(t); state.Version != "" || state.Support != dcFirmwareSupportUnknown || state.Update != nil {
		t.Fatalf("state before the extension sent anything: %+v", state)
	}
	if commands := ext.received(); len(commands) != 0 {
		t.Fatalf("commands sent before the extension showed that it is there: %q", commands)
	}

	state := probeDCExtension(t, ext)
	if state.Version != "0.2.0-dev202601010000" || state.Support != dcFirmwareSupportSupported || state.MaxSize != 400*1024 {
		t.Fatalf("state after the probe: %+v", state)
	}
	if got := ext.port.writtenString(); got != "\nVERSION\n\nUPD_INFO\n" {
		t.Fatalf("probe wrote %q", got)
	}
	if !getDCState().IsOn || getDCState().Voltage != 19.42 {
		t.Fatalf("reading with decimals was not taken: %+v", getDCState())
	}

	for range 3 {
		ext.reading("1;19420.00;1094.73;21279.30;1")
	}
	ext.reading("0;19420.00;0.00;0.00;1")
	eventually(t, "the later readings", func() bool { return !getDCState().IsOn })
	if got := ext.count("VERSION"); got != 1 {
		t.Fatalf("VERSION was asked %d times for one connection", got)
	}
}

func TestDCFirmwareOfStockFirmwareHasAVersionAndNoUpdate(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) {
		x.version = "0.2.0"
		x.updatable = false
	})

	state := probeDCExtension(t, ext)
	if state.Version != "0.2.0" || state.Support != dcFirmwareSupportUnsupported {
		t.Fatalf("state with the stock firmware: %+v", state)
	}

	uploadDCFirmware(t, dcFirmwareImage(1000))
	err := startUploadedDCFirmware(dcFirmwareImage(1000))
	if err == nil || !strings.Contains(err.Error(), "needs one update by USB first") {
		t.Fatalf("update of a firmware without the update commands: %v", err)
	}
	if got := ext.count("UPD_BEGIN") + ext.count("UPD_DATA"); got != 0 {
		t.Fatalf("%d transfer commands were sent to a firmware without update support", got)
	}
	if dcFirmwareState(t).Update != nil {
		t.Fatal("a refused update left an update state")
	}
}

func TestDCFirmwareVersionIsUnknownWhenTheExtensionDoesNotAnswer(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) {
		x.answersVersion = false
		x.updatable = false
	})

	state := probeDCExtension(t, ext)
	if state.Version != "" || state.Support != dcFirmwareSupportUnsupported {
		t.Fatalf("state with a firmware that answers nothing: %+v", state)
	}
	if err := setDCPowerState(true); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(ext.port.writtenString(), "\nPWR_ON\n") {
		t.Fatalf("power command after the probe: %q", ext.port.writtenString())
	}
}

func TestDCFirmwareIsAskedAgainAfterTheReadingsStopped(t *testing.T) {
	timeouts := dcTestTimeouts
	ext := useFakeDCExtension(t, nil)
	timeouts.silence = 20 * time.Millisecond
	link := extPort.dcPower()
	link.mu.Lock()
	link.timeouts = timeouts
	link.mu.Unlock()

	if state := probeDCExtension(t, ext); state.Version != "0.2.0-dev202601010000" {
		t.Fatalf("first version: %+v", state)
	}

	// Another extension, or the same one after an update by USB.
	ext.set(func() {
		ext.version = "0.2.0"
		ext.updatable = false
	})
	time.Sleep(40 * time.Millisecond)
	eventually(t, "the version of the other firmware", func() bool {
		ext.reading("1;12000;500;6000;1")
		state := dcFirmwareState(t)
		return state.Version == "0.2.0" && state.Support == dcFirmwareSupportUnsupported
	})
}

func TestDCFirmwareUpdateSendsTheFileAndReportsTheNewVersion(t *testing.T) {
	ext := useFakeDCExtension(t, nil)
	probeDCExtension(t, ext)
	image := dcFirmwareImage(5000)

	startDCFirmwareUpdate(t, image)
	update := waitDCFirmwareUpdate(t)

	if update.Phase != dcFirmwarePhaseDone || update.Error != "" {
		t.Fatalf("update ended as %+v", update)
	}
	if update.OldVersion != "0.2.0-dev202601010000" || update.NewVersion != "0.2.0-dev202601020000" {
		t.Fatalf("versions of the update: %+v", update)
	}
	if update.BytesSent != len(image) || update.BytesTotal != len(image) {
		t.Fatalf("progress at the end: %+v", update)
	}
	if !bytes.Equal(ext.appliedImage(), image) {
		t.Fatal("the extension installed something other than the file")
	}
	if state := dcFirmwareState(t); state.Version != "0.2.0-dev202601020000" {
		t.Fatalf("version after the update: %+v", state)
	}

	commands := ext.received()
	begin := fmt.Sprintf("UPD_BEGIN;%d;%08x", len(image), crc32.ChecksumIEEE(image))
	var transfer []string
	for _, command := range commands {
		if strings.HasPrefix(command, "UPD_") && !strings.HasPrefix(command, "UPD_DATA") {
			transfer = append(transfer, command)
		}
	}
	// The first UPD_INFO is the probe, the second the check before the transfer.
	want := []string{"UPD_INFO", "UPD_INFO", begin, "UPD_END", "UPD_APPLY"}
	if strings.Join(transfer, " ") != strings.Join(want, " ") {
		t.Fatalf("update commands %q, want %q", transfer, want)
	}
	if got, want := ext.count("UPD_DATA"), (len(image)+127)/128; got != want {
		t.Fatalf("%d data lines for %d bytes in chunks of 128, want %d", got, len(image), want)
	}

	// The new firmware is asked for its capability on its next reading.
	ext.reading("1;12000;500;6000;1")
	eventually(t, "the capability of the new firmware", func() bool {
		return dcFirmwareState(t).Support == dcFirmwareSupportSupported
	})
	if update := dcFirmwareState(t).Update; update == nil || update.Phase != dcFirmwarePhaseDone {
		t.Fatalf("the result was lost after the new firmware was asked: %+v", update)
	}
}

func TestDCFirmwareUpdateKeepsChunksWithinTheLimits(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.chunk = 4096 })
	probeDCExtension(t, ext)
	image := dcFirmwareImage(3000)

	startDCFirmwareUpdate(t, image)
	if update := waitDCFirmwareUpdate(t); update.Phase != dcFirmwarePhaseDone {
		t.Fatalf("update ended as %+v", update)
	}
	for _, command := range ext.received() {
		if _, args, isData := strings.Cut(command, "UPD_DATA;"); isData {
			_, encoded, _ := strings.Cut(args, ";")
			if raw := base64.StdEncoding.DecodedLen(len(encoded)); raw > dcFirmwareMaxChunk+2 {
				t.Fatalf("a data line carries about %d bytes, over the limit of %d", raw, dcFirmwareMaxChunk)
			}
		}
	}
}

func TestDCFirmwareUpdateReportsEveryErrorOfTheExtension(t *testing.T) {
	cases := []struct {
		command string
		code    string
		reason  string
	}{
		{"UPD_BEGIN", "busy", "busy with another update"},
		{"UPD_BEGIN", "size", "does not accept a firmware of this size"},
		{"UPD_BEGIN", "flash", "could not write its flash memory"},
		{"UPD_DATA", "offset", "out of order"},
		{"UPD_DATA", "encoding", "could not decode"},
		{"UPD_DATA", "flash", "could not write its flash memory"},
		{"UPD_DATA", "state", "not ready for this step"},
		{"UPD_END", "crc", "did not arrive intact"},
		{"UPD_END", "image", "cannot run this firmware"},
		{"UPD_APPLY", "state", "not ready for this step"},
		{"UPD_END", "future", "reported an error"},
	}
	for _, c := range cases {
		t.Run(c.command+"_"+c.code, func(t *testing.T) {
			ext := useFakeDCExtension(t, func(x *fakeDCExtension) {
				x.fail[c.command] = c.code
				x.failAtOffset = 256
			})
			probeDCExtension(t, ext)

			startDCFirmwareUpdate(t, dcFirmwareImage(1000))
			update := waitDCFirmwareUpdate(t)

			if update.Phase != dcFirmwarePhaseFailed {
				t.Fatalf("update ended as %+v", update)
			}
			if !strings.Contains(update.Error, c.reason) || !strings.Contains(update.Error, `"`+c.code+`"`) ||
				!strings.Contains(update.Error, c.command) {
				t.Fatalf("reason %q does not name %q, the code %q and %s", update.Error, c.reason, c.code, c.command)
			}
			if c.command == "UPD_DATA" && update.BytesSent != 256 {
				t.Fatalf("progress stopped at %d, the failing chunk starts at 256", update.BytesSent)
			}
			wantAbort := 1
			if c.command == "UPD_APPLY" {
				wantAbort = 0
			}
			if got := ext.count("UPD_ABORT"); got != wantAbort {
				t.Fatalf("UPD_ABORT sent %d times, want %d", got, wantAbort)
			}
			if c.command != "UPD_APPLY" && ext.count("UPD_APPLY") != 0 {
				t.Fatal("UPD_APPLY was sent after an error")
			}
			if err := setDCPowerState(false); err != nil {
				t.Fatalf("power command after the failed update: %v", err)
			}
		})
	}
}

func TestDCFirmwareUpdateRepeatsAChunkWhoseReplyWasLost(t *testing.T) {
	for _, lost := range []string{"reply", "command"} {
		t.Run(lost, func(t *testing.T) {
			ext := useFakeDCExtension(t, nil)
			probeDCExtension(t, ext)
			image := dcFirmwareImage(1000)
			ext.set(func() {
				if lost == "reply" {
					ext.skip["UPD_DATA"] = 3
				} else {
					ext.ignore["UPD_DATA"] = 3
				}
			})

			startDCFirmwareUpdate(t, image)
			update := waitDCFirmwareUpdate(t)

			if update.Phase != dcFirmwarePhaseDone {
				t.Fatalf("update ended as %+v", update)
			}
			if !bytes.Equal(ext.appliedImage(), image) {
				t.Fatal("the extension installed something other than the file")
			}
			chunks := (len(image) + 127) / 128
			if got := ext.count("UPD_DATA"); got != chunks+3 {
				t.Fatalf("%d data lines, want %d chunks and 3 repeats", got, chunks)
			}
			if got := ext.count("UPD_DATA;0;"); got != 4 {
				t.Fatalf("the first chunk was sent %d times, want 4", got)
			}
		})
	}
}

func TestDCFirmwareUpdateAbortsWhenTheExtensionStopsAnswering(t *testing.T) {
	ext := useFakeDCExtension(t, nil)
	probeDCExtension(t, ext)
	ext.set(func() { ext.ignore["UPD_DATA"] = 1000 })

	startDCFirmwareUpdate(t, dcFirmwareImage(1000))
	update := waitDCFirmwareUpdate(t)

	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "stopped answering at byte 0 of 1016") {
		t.Fatalf("update ended as %+v", update)
	}
	if got := ext.count("UPD_DATA"); got != 4 {
		t.Fatalf("the chunk was sent %d times, want 1 and 3 repeats", got)
	}
	commands := ext.received()
	if last := commands[len(commands)-1]; last != "UPD_ABORT" {
		t.Fatalf("last command %q, want UPD_ABORT", last)
	}
}

func TestDCFirmwareUpdateFailsWhenACommandGetsNoReply(t *testing.T) {
	for _, command := range []string{"UPD_BEGIN", "UPD_END"} {
		t.Run(command, func(t *testing.T) {
			ext := useFakeDCExtension(t, nil)
			probeDCExtension(t, ext)
			ext.set(func() { ext.skip[command] = 1 })

			startDCFirmwareUpdate(t, dcFirmwareImage(500))
			update := waitDCFirmwareUpdate(t)

			if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "did not answer "+command) {
				t.Fatalf("update ended as %+v", update)
			}
			if ext.count("UPD_ABORT") != 1 || ext.count("UPD_APPLY") != 0 {
				t.Fatalf("commands after the missing reply: %q", ext.received())
			}
		})
	}
}

func TestDCFirmwareUpdateFailsWhenTheExtensionIsGone(t *testing.T) {
	ext := useFakeDCExtension(t, nil)
	probeDCExtension(t, ext)
	ext.set(func() { ext.ignore["UPD_INFO"] = 1 })

	startDCFirmwareUpdate(t, dcFirmwareImage(500))
	update := waitDCFirmwareUpdate(t)

	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "the extension did not answer") {
		t.Fatalf("update ended as %+v", update)
	}
	if got := ext.count("UPD_BEGIN") + ext.count("UPD_ABORT"); got != 0 {
		t.Fatalf("%d transfer commands were sent to an extension that does not answer", got)
	}
}

func TestDCFirmwareUpdateFailsWhenTheNewFirmwareDoesNotReport(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.noNewVersion = true })
	probeDCExtension(t, ext)

	startDCFirmwareUpdate(t, dcFirmwareImage(500))
	update := waitDCFirmwareUpdate(t)

	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "the new firmware did not report within 500ms") {
		t.Fatalf("update ended as %+v", update)
	}
	if ext.count("UPD_ABORT") != 0 {
		t.Fatal("UPD_ABORT was sent after UPD_APPLY")
	}
	// The new firmware announces itself once, unasked. Nothing is sent in
	// that time, and no VERSION that could be taken for the announcement.
	commands := ext.received()
	if last := commands[len(commands)-1]; last != "UPD_APPLY" || ext.count("VERSION") != 1 {
		t.Fatalf("commands after UPD_APPLY: %q", commands[len(commands)-3:])
	}
	if err := setDCPowerState(true); err != nil {
		t.Fatalf("power command after the update gave up: %v", err)
	}
}

func TestDCReadingsAndRepliesShareThePort(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) {
		x.fragment = true
		x.lateDuplicates = true
		// Long enough for readings to arrive in between on a busy machine.
		x.dataDelay = 500 * time.Microsecond
	})
	probeDCExtension(t, ext)
	image := dcFirmwareImage(20000)

	stop := make(chan struct{})
	var readings sync.WaitGroup
	readings.Add(1)
	sent := 0
	go func() {
		defer readings.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			sent++
			ext.reading(fmt.Sprintf("%d;12000;%d;6000;1", sent%2, sent))
			time.Sleep(200 * time.Microsecond)
		}
	}()

	startDCFirmwareUpdate(t, image)
	seen := map[float64]bool{}
	for {
		// One read for each decision: the phase changes between two reads.
		phase := dcFirmwareState(t).Update.Phase
		if phase != dcFirmwarePhaseSending && phase != dcFirmwarePhaseChecking {
			break
		}
		seen[getDCState().Current] = true
		time.Sleep(100 * time.Microsecond)
	}
	update := waitDCFirmwareUpdate(t)
	close(stop)
	readings.Wait()

	if update.Phase != dcFirmwarePhaseDone || update.NewVersion != "0.2.0-dev202601020000" {
		t.Fatalf("update between readings ended as %+v", update)
	}
	if !bytes.Equal(ext.appliedImage(), image) {
		t.Fatal("the extension installed something other than the file")
	}
	if got, want := ext.count("UPD_DATA"), (len(image)+127)/128; got != want {
		t.Fatalf("%d data lines, want %d: a reading or a late reply was taken for an answer", got, want)
	}
	if len(seen) < 5 {
		t.Fatalf("only %d different readings were seen during the transfer", len(seen))
	}
	eventually(t, "the last reading", func() bool {
		return getDCState().Current == float64(sent)/1000
	})
}

func TestDCFirmwareUpdateCanBeCancelledBeforeApply(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.dataDelay = 2 * time.Millisecond })
	probeDCExtension(t, ext)

	if err := rpcCancelDCFirmwareUpdate(); err == nil {
		t.Fatal("cancel without an update reported success")
	}

	startDCFirmwareUpdate(t, dcFirmwareImage(20000))
	eventually(t, "the first chunks", func() bool { return dcFirmwareState(t).Update.BytesSent > 0 })
	if err := rpcCancelDCFirmwareUpdate(); err != nil {
		t.Fatal(err)
	}
	update := waitDCFirmwareUpdate(t)

	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "cancelled") {
		t.Fatalf("cancelled update ended as %+v", update)
	}
	if update.BytesSent == 0 || update.BytesSent >= update.BytesTotal {
		t.Fatalf("cancelled update sent %d of %d bytes", update.BytesSent, update.BytesTotal)
	}
	commands := ext.received()
	if last := commands[len(commands)-1]; last != "UPD_ABORT" {
		t.Fatalf("last command %q, want UPD_ABORT", last)
	}
	if ext.count("UPD_END") != 0 || ext.count("UPD_APPLY") != 0 {
		t.Fatalf("the transfer went on after the cancel: %q", commands[len(commands)-3:])
	}
	if ext.appliedImage() != nil {
		t.Fatal("the extension installed a cancelled update")
	}

	// The extension is free for the next update.
	ext.set(func() { ext.dataDelay = 0 })
	ext.reading("1;12000;500;6000;1")
	eventually(t, "the capability after the cancel", func() bool {
		return dcFirmwareState(t).Support == dcFirmwareSupportSupported
	})
	image := dcFirmwareImage(700)
	startDCFirmwareUpdate(t, image)
	if update := waitDCFirmwareUpdate(t); update.Phase != dcFirmwarePhaseDone || !bytes.Equal(ext.appliedImage(), image) {
		t.Fatalf("update after a cancelled one ended as %+v", update)
	}
}

func TestDCFirmwareUpdateRunsOneAtATime(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.dataDelay = 2 * time.Millisecond })
	probeDCExtension(t, ext)
	first := dcFirmwareImage(4000)

	startDCFirmwareUpdate(t, first)
	uploadDCFirmware(t, dcFirmwareImage(900))
	err := startUploadedDCFirmware(dcFirmwareImage(900))
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("second update while one runs: %v", err)
	}

	if update := waitDCFirmwareUpdate(t); update.Phase != dcFirmwarePhaseDone || !bytes.Equal(ext.appliedImage(), first) {
		t.Fatalf("first update ended as %+v", update)
	}
	if got := ext.count("UPD_BEGIN"); got != 1 {
		t.Fatalf("%d transfers were started", got)
	}
}

func TestDCFirmwareFileIsCheckedBeforeAnythingIsSent(t *testing.T) {
	good := dcFirmwareImage(1000)
	change := func(edit func(image []byte) []byte) []byte {
		return edit(append([]byte(nil), good...))
	}
	cases := []struct {
		name   string
		image  []byte
		reason string
	}{
		{"another file", bytes.Repeat([]byte("MZ"), 600), "not a firmware file for the DC power extension"},
		{"too short", []byte("JKDC"), "not a firmware file for the DC power extension"},
		{"header version", change(func(image []byte) []byte { image[4] = 2; return image }), "format version 2"},
		{"cut off", good[:len(good)-100], "incomplete: its header says"},
		{"no firmware", good[:dcFirmwareHeaderSize], "incomplete: its header says"},
		{"trailing data", append(change(func(image []byte) []byte { return image }), 0), "incomplete: its header says"},
		{"changed byte", change(func(image []byte) []byte { image[500] ^= 1; return image }), "checksum mismatch"},
	}

	ext := useFakeDCExtension(t, nil)
	probeDCExtension(t, ext)
	written := ext.port.writtenString()

	for _, c := range cases {
		uploadDCFirmware(t, c.image)
		err := startUploadedDCFirmware(c.image)
		if err == nil || !strings.Contains(err.Error(), c.reason) {
			t.Errorf("%s: error %v, want one with %q", c.name, err, c.reason)
		}
	}
	if err := startUploadedDCFirmware(good); err == nil || !strings.Contains(err.Error(), "no firmware file of yours is uploaded") {
		t.Errorf("start without a file: %v", err)
	}

	ext.set(func() { ext.maxSize = 500 })
	link := extPort.dcPower()
	link.mu.Lock()
	link.info.maxSize = 500
	link.mu.Unlock()
	uploadDCFirmware(t, good)
	if err := startUploadedDCFirmware(good); err == nil || !strings.Contains(err.Error(), "takes at most 500") {
		t.Errorf("file larger than the extension takes: %v", err)
	}

	if got := ext.port.writtenString(); got != written {
		t.Fatalf("refused files reached the serial port: %q", strings.TrimPrefix(got, written))
	}
	if dcFirmwareState(t).Update != nil {
		t.Fatal("a refused file left an update state")
	}
}

func TestDCFirmwareUploadTakesTheFileInOrderAndWithinTheLimit(t *testing.T) {
	useFakeDCExtension(t, nil)
	encode := base64.StdEncoding.EncodeToString

	if _, err := rpcUploadDCFirmwareChunk(nil, nil, 0, "not base64!"); err == nil {
		t.Error("a piece that is not base64 was taken")
	}
	if _, err := rpcUploadDCFirmwareChunk(nil, nil, 0, encode([]byte("abcd"))); err != nil {
		t.Fatal(err)
	}
	if _, err := rpcUploadDCFirmwareChunk(nil, nil, 8, encode([]byte("efgh"))); err == nil || !strings.Contains(err.Error(), "offset 4") {
		t.Errorf("a piece that leaves a gap: %v", err)
	}
	if got, err := rpcUploadDCFirmwareChunk(nil, nil, 4, encode([]byte("efgh"))); err != nil || got != 8 {
		t.Errorf("the piece that follows: %d, %v", got, err)
	}
	if got, err := rpcUploadDCFirmwareChunk(nil, nil, 0, encode([]byte("xy"))); err != nil || got != 2 {
		t.Errorf("a new file after another: %d, %v", got, err)
	}

	big := encode(make([]byte, 512*1024))
	if _, err := rpcUploadDCFirmwareChunk(nil, nil, 0, big); err != nil {
		t.Fatal(err)
	}
	if _, err := rpcUploadDCFirmwareChunk(nil, nil, 512*1024, big); err != nil {
		t.Fatal(err)
	}
	if _, err := rpcUploadDCFirmwareChunk(nil, nil, 1024*1024, encode([]byte{1})); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("a file over the limit: %v", err)
	}

	if err := extPort.activate("atx-power"); err != nil {
		t.Fatal(err)
	}
	if _, err := rpcUploadDCFirmwareChunk(nil, nil, 0, encode([]byte("abcd"))); !errors.Is(err, errDCNotActive) {
		t.Errorf("upload without the DC power extension: %v", err)
	}
	if err := rpcStartDCFirmwareUpdate(nil, nil, 4, "00000000"); !errors.Is(err, errDCNotActive) {
		t.Errorf("update without the DC power extension: %v", err)
	}
	if err := rpcCancelDCFirmwareUpdate(); !errors.Is(err, errDCNotActive) {
		t.Errorf("cancel without the DC power extension: %v", err)
	}
	if state, err := rpcGetDCFirmwareState(); err != nil || state.Support != dcFirmwareSupportUnknown || state.Version != "" {
		t.Errorf("state without the DC power extension: %+v, %v", state, err)
	}
}

func TestDCPowerCommandsAreRefusedWhileTheFirmwareIsInstalled(t *testing.T) {
	gate := make(chan struct{})
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) {
		x.applyGate = gate
		x.dataDelay = 5 * time.Millisecond
	})
	probeDCExtension(t, ext)
	originalConfig := config
	config = &Config{ActiveExtension: "dc-power"}
	t.Cleanup(func() { config = originalConfig })

	startDCFirmwareUpdate(t, dcFirmwareImage(3000))
	eventually(t, "the transfer", func() bool { return dcFirmwareState(t).Update.Phase != dcFirmwarePhaseChecking })

	// Before UPD_APPLY the extension still takes power commands. Sent from
	// here they may land anywhere in the transfer, but only between a reply
	// and the next command.
	if err := rpcSetDCPowerState(true); err != nil {
		t.Fatalf("power command during the transfer: %v", err)
	}

	eventually(t, "the install", func() bool { return dcFirmwareState(t).Update.Phase == dcFirmwarePhaseApplying })
	writtenBefore := ext.port.writtenString()

	for name, command := range map[string]func() error{
		"power on":     func() error { return rpcSetDCPowerState(true) },
		"power off":    func() error { return rpcSetDCPowerState(false) },
		"restore mode": func() error { return rpcSetDCRestoreState(1) },
		"MQTT power":   func() error { return setDCPowerState(false) },
	} {
		err := command()
		if !errors.Is(err, errDCFirmwareApplying) {
			t.Errorf("%s while the firmware is installed: %v", name, err)
		}
	}
	if err := rpcSetDCPowerState(false); err == nil || !strings.Contains(err.Error(), "installing a firmware update") {
		t.Errorf("the refusal does not say why: %v", err)
	}
	if err := rpcCancelDCFirmwareUpdate(); err == nil || !strings.Contains(err.Error(), "the extension is installing the firmware") {
		t.Errorf("cancel while the firmware is installed: %v", err)
	}
	if err := rpcSetActiveExtension("atx-power"); !errors.Is(err, errDCFirmwareApplying) {
		t.Errorf("extension switch while the firmware is installed: %v", err)
	}
	// Readings of the old or the new firmware change nothing about it.
	ext.reading("1;12000;500;6000;1")
	eventually(t, "the reading during the install", func() bool { return getDCState().Voltage == 12 })
	time.Sleep(20 * time.Millisecond)
	if got := ext.port.writtenString(); got != writtenBefore {
		t.Fatalf("the extension was written to while it installs: %q", strings.TrimPrefix(got, writtenBefore))
	}
	if !strings.HasSuffix(writtenBefore, "UPD_END\nUPD_APPLY\n") {
		t.Fatalf("end of the transfer: %q", writtenBefore[len(writtenBefore)-40:])
	}

	close(gate)
	if update := waitDCFirmwareUpdate(t); update.Phase != dcFirmwarePhaseDone || update.NewVersion != "0.2.0-dev202601020000" {
		t.Fatalf("update ended as %+v", update)
	}
	if err := rpcSetDCPowerState(false); err != nil {
		t.Fatalf("power command after the update: %v", err)
	}
	if !strings.HasSuffix(ext.port.writtenString(), "\nPWR_OFF\n") {
		t.Fatalf("power command after the update was not written: %q", ext.port.writtenString()[len(writtenBefore):])
	}

	// No power command split a line of the transfer or came before a reply.
	commands := ext.received()
	for i, command := range commands {
		if command != "PWR_ON" || i == 0 || i == len(commands)-1 {
			continue
		}
		if !strings.HasPrefix(commands[i-1], "UPD_") || !strings.HasPrefix(commands[i+1], "UPD_") {
			t.Fatalf("power command between %q and %q", commands[i-1], commands[i+1])
		}
	}
	if ext.count("PWR_ON") != 1 || ext.count("PWR_OFF") != 1 {
		t.Fatalf("power commands that reached the extension: %d on, %d off", ext.count("PWR_ON"), ext.count("PWR_OFF"))
	}
}

func TestDCPowerCommandWaitsForTheReplyOfAnUpdateCommand(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.dataDelay = time.Millisecond })
	probeDCExtension(t, ext)
	link := extPort.dcPower()

	// The reply to this command never comes; the power command is written
	// when the wait for it is over, not while the extension may be busy.
	ext.set(func() { ext.ignore["UPD_INFO"] = 1 })
	asked := make(chan struct{})
	go func() {
		defer close(asked)
		_, _ = link.queryInfo(nil)
	}()
	eventually(t, "the command without a reply", func() bool { return ext.count("UPD_INFO") == 2 })

	start := time.Now()
	if err := setDCPowerState(true); err != nil {
		t.Fatal(err)
	}
	if waited := time.Since(start); waited < dcTestTimeouts.reply/2 {
		t.Fatalf("the power command was written %s after a command that still waits for its reply", waited)
	}
	<-asked
	if !strings.HasSuffix(ext.port.writtenString(), "UPD_INFO\n\nPWR_ON\n") {
		t.Fatalf("written: %q", ext.port.writtenString())
	}
}

func TestDCFirmwareUpdateEndsWhenTheExtensionIsSwitchedOff(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.dataDelay = 2 * time.Millisecond })
	probeDCExtension(t, ext)
	link := extPort.dcPower()

	startDCFirmwareUpdate(t, dcFirmwareImage(20000))
	eventually(t, "the first chunks", func() bool { return dcFirmwareState(t).Update.BytesSent > 0 })
	if err := extPort.activate(""); err != nil {
		t.Fatal(err)
	}

	eventually(t, "the end of the update", func() bool {
		return link.firmwareState().Update.Phase == dcFirmwarePhaseFailed
	})
	if ext.appliedImage() != nil {
		t.Fatal("the extension installed an update that was cut off")
	}
}

func TestDCFirmwareMethodsNeedTheRoleOfThePowerControl(t *testing.T) {
	power := rpcHandlers["setDCPowerState"].role()
	for _, method := range []string{"uploadDCFirmwareChunk", "startDCFirmwareUpdate", "cancelDCFirmwareUpdate"} {
		if got := rpcHandlers[method].role(); got != power {
			t.Errorf("%s needs role %v, the power control needs %v", method, got, power)
		}
	}
	if got, want := rpcHandlers["getDCFirmwareState"].role(), rpcHandlers["getDCPowerState"].role(); got != want {
		t.Errorf("getDCFirmwareState needs role %v, the power state needs %v", got, want)
	}
}

func TestDCFirmwareVersionLineIsCleaned(t *testing.T) {
	link := newDCPowerLink(&bytes.Buffer{}, make(chan struct{}))
	version := func() string {
		link.mu.Lock()
		defer link.mu.Unlock()
		return link.version
	}
	if !link.handleLine("EXTVER;jetkvm-dc;0.2.0") || version() != "0.2.0" {
		t.Fatalf("version line of the stock firmware gave %q", version())
	}
	if !link.handleLine("EXTVER;jetkvm-dc;1.0\x1b[31m" + strings.Repeat("9", 200)) {
		t.Fatal("a version line was taken for a reading")
	}
	if got := version(); len(got) != dcFirmwareVersionLimit || strings.ContainsRune(got, 0x1b) {
		t.Fatalf("version %q was not cleaned", got)
	}
	// Lines that are not a whole version line change nothing.
	for _, line := range []string{"EXTVER;", "EXTVER;jetkvm-dc", "EXTVER;jetkvm-dc;", "EXTVER;;0.9.0", "EXTVER;jetkvm-dc;0.9.0;extra", "EXTVER;jetkvm-dc;\x01"} {
		before := version()
		if !link.handleLine(line) {
			t.Fatalf("%q was taken for a reading", line)
		}
		if version() != before {
			t.Fatalf("%q changed the version to %q", line, version())
		}
	}
	if !link.handleLine("UPD;OK;0") {
		t.Fatal("a late reply was taken for a reading")
	}
	for _, reading := range []string{"1;19420.00;1094.73;21279.30;1", "0;12000;500;6000", "", "garbage"} {
		if link.handleLine(reading) {
			t.Fatalf("%q was taken from the readings", reading)
		}
	}
}

func TestDCUpdateInfoIsParsed(t *testing.T) {
	if info, ok := parseDCUpdateInfo("UPD;INFO;1;409600;256;idle"); !ok || info.maxSize != 409600 || info.chunk != 256 || info.state != "idle" {
		t.Fatalf("a valid answer: %+v, %v", info, ok)
	}
	for _, state := range []string{"idle", "receiving", "verified"} {
		if info, ok := parseDCUpdateInfo("UPD;INFO;1;409600;192;" + state); !ok || info.state != state {
			t.Errorf("state %q: %+v, %v", state, info, ok)
		}
	}
	for _, line := range []string{
		"UPD;INFO;2;409600;256;idle",
		"UPD;INFO;1;0;256;idle",
		"UPD;INFO;1;409600;64;idle",
		"UPD;INFO;1;409600;256",
		"UPD;INFO;1;409600;256;",
		"UPD;INFO;1;409600;256;busy",
		"UPD;INFO;1;409600;256;IDLE",
		"UPD;OK;0",
		"UPD;INFO;1;x;256;idle",
	} {
		if _, ok := parseDCUpdateInfo(line); ok {
			t.Errorf("%q was taken as update support", line)
		}
	}
}

// Findings of the review: one test per way the first version went wrong.

func chunkOf(text string) string { return base64.StdEncoding.EncodeToString([]byte(text)) }

func TestDCFirmwareUploadBelongsToTheSessionThatSentIt(t *testing.T) {
	ext := useFakeDCExtension(t, nil)
	probeDCExtension(t, ext)
	written := ext.port.writtenString()
	originalIdle := dcFirmwareUploadIdle
	t.Cleanup(func() { dcFirmwareUploadIdle = originalIdle })
	alice, bob := &Session{done: make(chan struct{})}, &Session{done: make(chan struct{})}
	token := &APIToken{ID: "t1"}
	image, other := dcFirmwareImage(1500), dcFirmwareImage(900)
	sum := func(data []byte) string { return fmt.Sprintf("%08x", crc32.ChecksumIEEE(data)) }
	upload := func(session *Session, token *APIToken, data []byte) error {
		for offset := 0; offset < len(data); offset += 700 {
			end := min(offset+700, len(data))
			if _, err := rpcUploadDCFirmwareChunk(session, token, offset, base64.StdEncoding.EncodeToString(data[offset:end])); err != nil {
				return err
			}
		}
		return nil
	}

	// One upload at a time: nobody else can replace or mix the file.
	if err := upload(alice, nil, image); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"another session":       upload(bob, nil, other),
		"an API token":          upload(nil, token, other),
		"a piece from somebody": func() error { _, err := rpcUploadDCFirmwareChunk(bob, nil, 1500, chunkOf("x")); return err }(),
	} {
		if err == nil || !strings.Contains(err.Error(), "someone else is uploading") {
			t.Errorf("upload by %s during another upload: %v", name, err)
		}
	}
	// Nobody else can start what one session uploaded.
	if err := rpcStartDCFirmwareUpdate(bob, nil, len(image), sum(image)); err == nil || !strings.Contains(err.Error(), "no firmware file of yours") {
		t.Errorf("start of another session's file: %v", err)
	}
	// The file must be the one the user confirmed.
	if err := rpcStartDCFirmwareUpdate(alice, nil, len(other), sum(other)); err == nil || !strings.Contains(err.Error(), "not the one that was chosen") {
		t.Errorf("start with the size and checksum of another file: %v", err)
	}
	if err := rpcStartDCFirmwareUpdate(alice, nil, len(image), sum(image)); err == nil || !strings.Contains(err.Error(), "no firmware file of yours") {
		t.Errorf("the file was kept after a refused start: %v", err)
	}

	// A file that is not complete is refused by its size.
	if _, err := rpcUploadDCFirmwareChunk(alice, nil, 0, base64.StdEncoding.EncodeToString(image[:700])); err != nil {
		t.Fatal(err)
	}
	if err := rpcStartDCFirmwareUpdate(alice, nil, len(image), sum(image)); err == nil || !strings.Contains(err.Error(), "not the one that was chosen") {
		t.Errorf("start of half a file: %v", err)
	}

	// The upload goes away with its session, and with the extension.
	if err := upload(alice, nil, image); err != nil {
		t.Fatal(err)
	}
	alice.close()
	if err := upload(bob, nil, other); err != nil {
		t.Errorf("upload after the other session ended: %v", err)
	}
	if err := extPort.activate("dc-power"); err != nil {
		t.Fatal(err)
	}
	if err := rpcStartDCFirmwareUpdate(bob, nil, len(other), sum(other)); err == nil || !strings.Contains(err.Error(), "no firmware file of yours") {
		t.Errorf("the file was kept across a reload of the extension: %v", err)
	}

	// An upload that nobody continues gives way after a while.
	if err := upload(nil, token, image); err != nil {
		t.Fatal(err)
	}
	dcFirmwareUploadIdle = 0
	if err := upload(bob, nil, other); err != nil {
		t.Errorf("upload after another one went idle: %v", err)
	}
	if err := rpcStartDCFirmwareUpdate(nil, token, len(image), sum(image)); err == nil || !strings.Contains(err.Error(), "no firmware file of yours") {
		t.Errorf("start of an upload that was replaced: %v", err)
	}

	if got := strings.TrimPrefix(ext.port.writtenString(), written); strings.Contains(got, "UPD_BEGIN") {
		t.Fatalf("a refused start reached the extension: %q", got)
	}
}

func TestDCFirmwareInstallEndsOnlyWithTheAnnouncementOfTheNewFirmware(t *testing.T) {
	gate := make(chan struct{})
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) {
		x.applyGate = gate
		// A late copy of the old answer to VERSION and broken version
		// lines, ahead of the reply to UPD_APPLY.
		x.beforeApplying = []string{"EXTVER;jetkvm-dc;0.2.0-dev202601010000", "EXTVER;", "EXTVER;jetkvm-dc"}
	})
	probeDCExtension(t, ext)

	startDCFirmwareUpdate(t, dcFirmwareImage(500))
	eventually(t, "the install", func() bool { return ext.count("UPD_APPLY") == 1 })
	// Broken version lines after the reply do not end it either.
	for _, line := range []string{"EXTVER;", "EXTVER;jetkvm-dc;", "EXTVER;;0.2.0-dev202601020000", "EXTVER;jetkvm-dc;0.2.0-dev202601020000;x"} {
		ext.reading(line)
	}
	ext.reading("1;12000;777;6000;1")
	eventually(t, "the lines before the announcement", func() bool { return getDCState().Current == 0.777 })

	if update := dcFirmwareState(t).Update; update.Phase != dcFirmwarePhaseApplying {
		t.Fatalf("the install ended before the new firmware announced itself: %+v", update)
	}
	if err := setDCPowerState(false); !errors.Is(err, errDCFirmwareApplying) {
		t.Fatalf("power command before the announcement: %v", err)
	}

	close(gate)
	update := waitDCFirmwareUpdate(t)
	if update.Phase != dcFirmwarePhaseDone || update.OldVersion != "0.2.0-dev202601010000" || update.NewVersion != "0.2.0-dev202601020000" {
		t.Fatalf("update ended as %+v", update)
	}
}

func TestDCFirmwareInstallNeedsTheReplyToApply(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.noApplying = true })
	probeDCExtension(t, ext)

	startDCFirmwareUpdate(t, dcFirmwareImage(500))
	update := waitDCFirmwareUpdate(t)

	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "did not confirm the install within 500ms") {
		t.Fatalf("a version line without the reply to UPD_APPLY ended the update as %+v", update)
	}
}

func TestDCFirmwareInstallOfTheSameVersionIsReportedAsSuch(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.newVersion = x.version })
	probeDCExtension(t, ext)

	startDCFirmwareUpdate(t, dcFirmwareImage(500))
	update := waitDCFirmwareUpdate(t)

	if update.Phase != dcFirmwarePhaseDone || update.OldVersion != "0.2.0-dev202601010000" || update.NewVersion != "0.2.0-dev202601010000" {
		t.Fatalf("install of the version that ran before ended as %+v", update)
	}
}

func TestDCFirmwareResultNamesTheVersionOfTheAnnouncement(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.noNewVersion = true })
	probeDCExtension(t, ext)

	startDCFirmwareUpdate(t, dcFirmwareImage(500))
	eventually(t, "the install", func() bool { return ext.count("UPD_APPLY") == 1 })
	// Two version lines in one go: the first one is the result.
	ext.reading("EXTVER;jetkvm-dc;0.2.0-dev202601020000")
	ext.reading("EXTVER;jetkvm-dc;9.9.9")
	if update := waitDCFirmwareUpdate(t); update.Phase != dcFirmwarePhaseDone || update.NewVersion != "0.2.0-dev202601020000" {
		t.Fatalf("update ended as %+v", update)
	}
}

func TestExtensionSwitchThatComesFirstKeepsApplyOffThePort(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.seen = make(chan string, 4096) })
	probeDCExtension(t, ext)
	link := extPort.dcPower()

	startDCFirmwareUpdate(t, dcFirmwareImage(300))
	// The switch has the port's lock before the extension has verified the
	// file, and still holds it when the install would start.
	for name := range ext.seen {
		if name == "UPD_BEGIN" {
			break
		}
	}
	extPort.mu.Lock()
	eventually(t, "the verification", func() bool { return ext.count("UPD_END") == 1 })
	time.Sleep(50 * time.Millisecond)
	if ext.count("UPD_APPLY") != 0 {
		extPort.mu.Unlock()
		t.Fatal("UPD_APPLY was written while the extension was being switched")
	}
	extPort.deactivate()
	extPort.mu.Unlock()

	eventually(t, "the end of the update", func() bool {
		return link.firmwareState().Update.Phase == dcFirmwarePhaseFailed
	})
	if ext.count("UPD_APPLY") != 0 || link.isApplying() {
		t.Fatalf("the install started on a port that was closed: %q", ext.received())
	}
	if writes := ext.closedWrites.Load(); writes != 0 {
		t.Fatalf("%d writes to the port after it was closed", writes)
	}
}

func TestExtensionSwitchAndApplyNeverBothHappen(t *testing.T) {
	refused := 0
	defer func() { t.Logf("the switch came first %d times, the install %d times", 60-refused, refused) }()
	for i := range 60 {
		func() {
			gate := make(chan struct{})
			ext := useFakeDCExtension(t, func(x *fakeDCExtension) {
				x.applyGate = gate
				x.seen = make(chan string, 4096)
			})
			probeDCExtension(t, ext)
			startDCFirmwareUpdate(t, dcFirmwareImage(200))
			for name := range ext.seen {
				if name == "UPD_END" {
					break
				}
			}
			// The switch arrives anywhere between the end of the transfer
			// and the start of the install.
			time.Sleep(time.Duration(i) * 20 * time.Microsecond)
			switched := extPort.activate("atx-power")
			time.Sleep(2 * time.Millisecond)
			if switched != nil {
				refused++
			}

			applied := ext.count("UPD_APPLY") == 1
			if switched == nil && (applied || !ext.port.isClosed()) {
				t.Fatalf("the extension was switched and UPD_APPLY written: %v, port closed: %v", applied, ext.port.isClosed())
			}
			if switched != nil && (!errors.Is(switched, errDCFirmwareApplying) || !applied || ext.port.isClosed()) {
				t.Fatalf("switch refused with %v, UPD_APPLY written: %v, port closed: %v", switched, applied, ext.port.isClosed())
			}
			close(gate)
			if switched != nil {
				waitDCFirmwareUpdate(t)
			}
			if writes := ext.closedWrites.Load(); writes != 0 {
				t.Fatalf("%d writes to the port after it was closed", writes)
			}
			eventually(t, "the port to be free", func() bool { return extPort.activate("") == nil })
		}()
	}
}

func TestATXCommandsNeverReachTheDCPowerExtension(t *testing.T) {
	gate := make(chan struct{})
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.applyGate = gate })
	probeDCExtension(t, ext)

	startDCFirmwareUpdate(t, dcFirmwareImage(300))
	eventually(t, "the install", func() bool { return dcFirmwareState(t).Update.Phase == dcFirmwarePhaseApplying })
	written := ext.port.writtenString()

	for _, action := range []string{"reset", "power-short"} {
		if err := rpcSetATXPowerAction(action); !errors.Is(err, errATXNotActive) {
			t.Errorf("ATX %s with the DC power extension active: %v", action, err)
		}
	}
	if err := pressATXResetButton(time.Millisecond); !errors.Is(err, errATXNotActive) {
		t.Errorf("ATX reset as MQTT sends it: %v", err)
	}
	if got := ext.port.writtenString(); got != written {
		t.Fatalf("ATX commands were written to the DC power extension: %q", strings.TrimPrefix(got, written))
	}
	close(gate)
	waitDCFirmwareUpdate(t)
}

func TestATXPressDoesNotEndOnAnotherExtension(t *testing.T) {
	ports := useFakeExtensionPort(t)
	if err := extPort.activate("atx-power"); err != nil {
		t.Fatal(err)
	}
	atx := ports.current()

	pressed := make(chan error, 1)
	go func() { pressed <- pressATXPowerButton(100 * time.Millisecond) }()
	eventually(t, "the press", func() bool { return strings.HasSuffix(atx.writtenString(), "BTN_PWR_ON\n") })
	if err := extPort.activate("dc-power"); err != nil {
		t.Fatal(err)
	}

	if err := <-pressed; !errors.Is(err, errATXNotActive) {
		t.Fatalf("release after the switch: %v", err)
	}
	if got := ports.current().writtenString(); got != "" {
		t.Fatalf("the release of an ATX press was written to the DC power extension: %q", got)
	}
	if err := setDCPowerState(true); err != nil {
		t.Fatal(err)
	}
	if err := extPort.activate("atx-power"); err != nil {
		t.Fatal(err)
	}
	if err := setDCPowerState(true); !errors.Is(err, errDCNotActive) {
		t.Fatalf("DC power command with the ATX extension active: %v", err)
	}
	if got := ports.current().writtenString(); got != "" {
		t.Fatalf("a DC power command was written to the ATX extension: %q", got)
	}
}

func TestDCStalledWriteOfApplyFailsTheUpdateAndFreesThePowerControl(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.stallOn = "UPD_APPLY" })
	probeDCExtension(t, ext)
	originalConfig := config
	config = &Config{ActiveExtension: "dc-power"}
	t.Cleanup(func() { config = originalConfig })

	startDCFirmwareUpdate(t, dcFirmwareImage(300))
	started := time.Now()
	update := waitDCFirmwareUpdate(t)

	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "takes no data") {
		t.Fatalf("update with a stalled write ended as %+v", update)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("the stalled write held the update for %s", took)
	}
	// Power control is not held as "installing"; it says what is wrong and
	// does not wait for the stuck write.
	done := make(chan error, 1)
	go func() { done <- setDCPowerState(false) }()
	select {
	case err := <-done:
		if !errors.Is(err, errDCPortStalled) {
			t.Fatalf("power command after the stalled write: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the power command waits behind the stalled write")
	}
	if strings.Contains(ext.port.writtenString(), "PWR_OFF") {
		t.Fatal("a command was written to the port behind a write that never returned")
	}
	if state := dcFirmwareState(t); state.Support != dcFirmwareSupportUnknown || state.Version != "" {
		t.Fatalf("state of a port that takes no data: %+v", state)
	}
	if err := rpcCancelDCFirmwareUpdate(); err == nil || !strings.Contains(err.Error(), "no firmware update is running") {
		t.Fatalf("cancel after the update failed: %v", err)
	}
	// Reloading the extension reopens the port.
	if err := extPort.activate(""); err != nil {
		t.Fatalf("unload after the stalled write: %v", err)
	}
}

func TestDCStalledWriteDuringTheTransferFailsTheUpdate(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.stallOn = "UPD_DATA;256;" })
	probeDCExtension(t, ext)

	startDCFirmwareUpdate(t, dcFirmwareImage(1000))
	update := waitDCFirmwareUpdate(t)
	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "takes no data") || update.BytesSent != 256 {
		t.Fatalf("update with a stalled write ended as %+v", update)
	}
	if err := setDCPowerState(true); !errors.Is(err, errDCPortStalled) {
		t.Fatalf("power command after the stalled write: %v", err)
	}
}

func TestDCShortWriteIsCompleted(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.shortOn = "UPD_DATA;256;" })
	probeDCExtension(t, ext)
	image := dcFirmwareImage(1000)

	startDCFirmwareUpdate(t, image)
	update := waitDCFirmwareUpdate(t)
	if update.Phase != dcFirmwarePhaseDone || !bytes.Equal(ext.appliedImage(), image) {
		t.Fatalf("update with a short write ended as %+v", update)
	}
	if got := ext.count("UPD_DATA;256;"); got != 1 {
		t.Fatalf("the chunk of the short write reached the extension %d times as a whole line", got)
	}
}

func TestDCFailedWriteFailsTheUpdateAndEndsTheBrokenLine(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.failOn = "UPD_DATA;256;" })
	probeDCExtension(t, ext)

	startDCFirmwareUpdate(t, dcFirmwareImage(1000))
	update := waitDCFirmwareUpdate(t)
	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "writing to the DC power extension failed") {
		t.Fatalf("update with a failed write ended as %+v", update)
	}
	// The half line is ended before the next command, which so arrives whole.
	commands := ext.received()
	if last := commands[len(commands)-1]; last != "UPD_ABORT" {
		t.Fatalf("the command after the half line arrived as %q", last)
	}
	if err := setDCPowerState(true); err != nil {
		t.Fatal(err)
	}
	if commands := ext.received(); commands[len(commands)-1] != "PWR_ON" {
		t.Fatalf("power command after the failed write arrived as %q", commands[len(commands)-1])
	}
}

func TestDCRepliesDoNotWaitForThePublishingOfReadings(t *testing.T) {
	blocked := make(chan struct{})
	var published atomic.Int32
	original := publishDCReading
	publishDCReading = func(DCPowerState) {
		published.Add(1)
		<-blocked
	}
	t.Cleanup(func() { publishDCReading = original })
	ext := useFakeDCExtension(t, nil)
	t.Cleanup(func() { close(blocked) })
	probeDCExtension(t, ext)
	eventually(t, "a reading that is being published", func() bool { return published.Load() == 1 })
	image := dcFirmwareImage(3000)

	stop := make(chan struct{})
	var readings sync.WaitGroup
	readings.Add(1)
	go func() {
		defer readings.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				ext.reading(fmt.Sprintf("1;12000;%d;6000;1", i))
				time.Sleep(200 * time.Microsecond)
			}
		}
	}()
	startDCFirmwareUpdate(t, image)
	update := waitDCFirmwareUpdate(t)
	close(stop)
	readings.Wait()

	if update.Phase != dcFirmwarePhaseDone || !bytes.Equal(ext.appliedImage(), image) {
		t.Fatalf("update while the publishing of readings hangs ended as %+v", update)
	}
	if got, want := ext.count("UPD_DATA"), (len(image)+127)/128; got != want {
		t.Fatalf("%d data lines, want %d: replies waited behind a reading", got, want)
	}
	if published.Load() != 1 {
		t.Fatalf("%d readings were handed to a publisher that had not finished the first", published.Load())
	}
}

func TestDCReadingsArePublishedNewestFirstAfterADelay(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	var seen []float64
	original := publishDCReading
	publishDCReading = func(state DCPowerState) {
		mu.Lock()
		seen = append(seen, state.Current)
		mu.Unlock()
		<-release
	}
	t.Cleanup(func() { publishDCReading = original })
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.updatable, x.answersVersion = false, false })

	for i := 1; i <= 20; i++ {
		ext.reading(fmt.Sprintf("1;12000;%d;6000;1", i))
	}
	eventually(t, "the last reading", func() bool { return getDCState().Current == 0.020 })
	close(release)
	eventually(t, "the newest reading to be published", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seen) >= 1 && seen[len(seen)-1] == 0.020
	})
	mu.Lock()
	defer mu.Unlock()
	// Readings that arrived while the publisher was busy were skipped.
	if len(seen) > 3 {
		t.Fatalf("published readings: %v", seen)
	}
}

func TestDCInstallInterlockSurvivesARestartOfTheKVM(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "install.json")
	original := dcFirmwareInstallMarkerPath
	dcFirmwareInstallMarkerPath = marker
	t.Cleanup(func() { dcFirmwareInstallMarkerPath = original })
	writeMarker := func(deadline time.Time) {
		t.Helper()
		data := fmt.Sprintf(`{"deadline":%d,"oldVersion":"0.2.0-dev202601010000","bytesTotal":4321}`, deadline.Unix())
		if err := os.WriteFile(marker, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	exists := func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}

	t.Run("the marker spans the install", func(t *testing.T) {
		gate := make(chan struct{})
		ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.applyGate = gate })
		probeDCExtension(t, ext)
		startDCFirmwareUpdate(t, dcFirmwareImage(300))
		eventually(t, "the transfer", func() bool { return ext.count("UPD_DATA") > 0 })
		if ext.count("UPD_APPLY") == 0 && exists() {
			t.Fatal("the marker exists before UPD_APPLY")
		}
		eventually(t, "the install", func() bool { return dcFirmwareState(t).Update.Phase == dcFirmwarePhaseApplying })
		if !exists() {
			t.Fatal("no marker while the firmware is installed")
		}
		close(gate)
		waitDCFirmwareUpdate(t)
		if exists() {
			t.Fatal("the marker is left after the install")
		}
	})

	t.Run("a restart during the install", func(t *testing.T) {
		writeMarker(time.Now().Add(20 * time.Second))
		ext := useFakeDCExtension(t, nil)

		state := dcFirmwareState(t)
		if state.Update == nil || state.Update.Phase != dcFirmwarePhaseApplying || state.Update.OldVersion != "0.2.0-dev202601010000" || state.Update.BytesTotal != 4321 {
			t.Fatalf("state after the restart: %+v, update %+v", state, state.Update)
		}
		if err := setDCPowerState(true); !errors.Is(err, errDCFirmwareApplying) {
			t.Fatalf("power command after the restart: %v", err)
		}
		if err := setDCRestoreState(1); !errors.Is(err, errDCFirmwareApplying) {
			t.Fatalf("restore command after the restart: %v", err)
		}
		if err := extPort.activate("atx-power"); !errors.Is(err, errDCFirmwareApplying) {
			t.Fatalf("extension switch after the restart: %v", err)
		}
		ext.reading("1;12000;500;6000;1")
		eventually(t, "the reading", func() bool { return getDCState().IsOn })
		time.Sleep(20 * time.Millisecond)
		if got := ext.port.writtenString(); got != "" {
			t.Fatalf("the extension was written to during the install: %q", got)
		}

		ext.reading("EXTVER;jetkvm-dc;0.2.0-dev202601020000")
		update := waitDCFirmwareUpdate(t)
		if update.Phase != dcFirmwarePhaseDone || update.NewVersion != "0.2.0-dev202601020000" || update.OldVersion != "0.2.0-dev202601010000" {
			t.Fatalf("install across the restart ended as %+v", update)
		}
		if exists() {
			t.Fatal("the marker is left after the install")
		}
		if err := setDCPowerState(true); err != nil {
			t.Fatalf("power command after the install: %v", err)
		}
	})

	t.Run("no announcement after the restart", func(t *testing.T) {
		// A clock that was set back makes the time left look long; the wait
		// is still at most the time an install gets.
		writeMarker(time.Now().Add(24 * time.Hour))
		ext := useFakeDCExtension(t, nil)
		update := waitDCFirmwareUpdate(t)
		if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "KVM restarted during the install") {
			t.Fatalf("install across the restart ended as %+v", update)
		}
		if exists() {
			t.Fatal("the marker is left after the wait")
		}
		if err := setDCPowerState(true); err != nil || !strings.HasSuffix(ext.port.writtenString(), "PWR_ON\n") {
			t.Fatalf("power command after the wait: %v, %q", err, ext.port.writtenString())
		}
	})

	t.Run("an install that ended long ago", func(t *testing.T) {
		writeMarker(time.Now().Add(-time.Second))
		ext := useFakeDCExtension(t, nil)
		if state := dcFirmwareState(t); state.Update != nil {
			t.Fatalf("an old marker made up an update: %+v", state.Update)
		}
		if exists() {
			t.Fatal("the old marker was kept")
		}
		if err := setDCPowerState(true); err != nil || !strings.HasSuffix(ext.port.writtenString(), "PWR_ON\n") {
			t.Fatalf("power command: %v", err)
		}
	})

	t.Run("a marker that cannot be read", func(t *testing.T) {
		if err := os.WriteFile(marker, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		useFakeDCExtension(t, nil)
		if state := dcFirmwareState(t); state.Update != nil || exists() {
			t.Fatalf("a broken marker: update %+v, kept %v", state.Update, exists())
		}
	})
}

func TestDCFirmwareCancelStopsTheTransferAtOnce(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) {
		// The reply to the last chunk is lost for good.
		x.ignoreOffset = 256
	})
	probeDCExtension(t, ext)
	link := extPort.dcPower()
	link.mu.Lock()
	link.timeouts.reply = 400 * time.Millisecond
	link.mu.Unlock()

	startDCFirmwareUpdate(t, dcFirmwareImage(300))
	eventually(t, "the last chunk", func() bool { return ext.count("UPD_DATA;256;") == 1 })
	cancelled := time.Now()
	if err := rpcCancelDCFirmwareUpdate(); err != nil {
		t.Fatal(err)
	}
	// The update may have ended by now, and then there is nothing to cancel.
	if err := rpcCancelDCFirmwareUpdate(); err != nil && !strings.Contains(err.Error(), "no firmware update is running") {
		t.Fatalf("a second cancel: %v", err)
	}
	update := waitDCFirmwareUpdate(t)

	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "cancelled") {
		t.Fatalf("cancelled update ended as %+v", update)
	}
	if took := time.Since(cancelled); took > 300*time.Millisecond {
		t.Fatalf("the cancel took %s: it waited for the reply to the chunk", took)
	}
	if got := ext.count("UPD_DATA;256;"); got != 1 {
		t.Fatalf("the chunk was sent %d times, also after the cancel", got)
	}
	commands := ext.received()
	if ext.count("UPD_END") != 0 || commands[len(commands)-1] != "UPD_ABORT" {
		t.Fatalf("commands after the cancel: %q", commands[len(commands)-2:])
	}
}

func TestDCFirmwareCancelBeforeVerificationSendsNoEnd(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) {
		x.seen = make(chan string, 4096)
		// The reply to the only chunk arrives while its line is still on
		// its way out, and so does the cancel.
		x.busyAfterData = 50 * time.Millisecond
	})
	probeDCExtension(t, ext)

	startDCFirmwareUpdate(t, dcFirmwareImage(100))
	for name := range ext.seen {
		if name == "UPD_DATA" {
			break
		}
	}
	time.Sleep(10 * time.Millisecond)
	if err := rpcCancelDCFirmwareUpdate(); err != nil {
		t.Fatal(err)
	}

	update := waitDCFirmwareUpdate(t)
	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "cancelled") || update.BytesSent != 116 {
		t.Fatalf("update ended as %+v", update)
	}
	commands := ext.received()
	if ext.count("UPD_END") != 0 || ext.count("UPD_APPLY") != 0 || commands[len(commands)-1] != "UPD_ABORT" {
		t.Fatalf("commands after the cancel: %q", commands[len(commands)-2:])
	}
}

func TestDCFirmwareAbortIsRepeatedWhenTheExtensionDropsIt(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.dataDelay = 2 * time.Millisecond })
	probeDCExtension(t, ext)
	ext.set(func() { ext.ignore["UPD_ABORT"] = 2 })

	startDCFirmwareUpdate(t, dcFirmwareImage(20000))
	eventually(t, "the first chunks", func() bool { return dcFirmwareState(t).Update.BytesSent > 0 })
	if err := rpcCancelDCFirmwareUpdate(); err != nil {
		t.Fatal(err)
	}
	update := waitDCFirmwareUpdate(t)

	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "cancelled") {
		t.Fatalf("cancelled update ended as %+v", update)
	}
	if got := ext.count("UPD_ABORT"); got != 3 {
		t.Fatalf("UPD_ABORT was sent %d times, want 3", got)
	}
	ext.mu.Lock()
	state := ext.state
	ext.mu.Unlock()
	if state != "idle" {
		t.Fatalf("the extension was left in state %q", state)
	}
}

func TestDCFirmwareStateIsUnknownWhenTheReadingsStop(t *testing.T) {
	ext := useFakeDCExtension(t, nil)
	if state := probeDCExtension(t, ext); state.Support != dcFirmwareSupportSupported || state.Version != "0.2.0-dev202601010000" {
		t.Fatalf("state with readings: %+v", state)
	}
	link := extPort.dcPower()
	link.mu.Lock()
	link.timeouts.silence = 30 * time.Millisecond
	link.mu.Unlock()

	// The board is unplugged.
	time.Sleep(60 * time.Millisecond)
	if state := dcFirmwareState(t); state.Support != dcFirmwareSupportUnknown || state.Version != "" || state.MaxSize != 0 {
		t.Fatalf("state without readings: %+v", state)
	}
	uploadDCFirmware(t, dcFirmwareImage(500))
	written := ext.port.writtenString()
	if err := startUploadedDCFirmware(dcFirmwareImage(500)); err == nil || !strings.Contains(err.Error(), "sends no readings") {
		t.Fatalf("update without readings: %v", err)
	}
	if ext.port.writtenString() != written {
		t.Fatal("a refused update reached the port")
	}

	// Another board is plugged in.
	ext.set(func() { ext.version, ext.updatable = "0.2.0", false })
	eventually(t, "the state of the other board", func() bool {
		ext.reading("1;12000;500;6000;1")
		state := dcFirmwareState(t)
		return state.Version == "0.2.0" && state.Support == dcFirmwareSupportUnsupported
	})
}

func TestDCLinkSaysSoWhenThePortCannotBeRead(t *testing.T) {
	ext := useFakeDCExtension(t, nil)
	probeDCExtension(t, ext)
	link := extPort.dcPower()

	_ = ext.port.Close()
	eventually(t, "the end of the reader", func() bool { return link.firmwareState().Support == dcFirmwareSupportUnknown })
	if state := dcFirmwareState(t); state.Version != "" {
		t.Fatalf("state of a port that cannot be read: %+v", state)
	}
	if err := setDCPowerState(true); !errors.Is(err, errDCPortReadFailed) {
		t.Fatalf("power command on a port that cannot be read: %v", err)
	}
	uploadDCFirmware(t, dcFirmwareImage(500))
	if err := startUploadedDCFirmware(dcFirmwareImage(500)); !errors.Is(err, errDCPortReadFailed) {
		t.Fatalf("update on a port that cannot be read: %v", err)
	}
}

func TestDCLinesHaveALimit(t *testing.T) {
	input := strings.Repeat("x", 1<<20) + "\n" + "1;12000;500;6000;1\r\n" + strings.Repeat("y", dcLineLimit+1) + "\nlast\n" + strings.Repeat("z", 4*dcLineLimit)
	reader := bufio.NewReaderSize(strings.NewReader(input), dcLineLimit)
	var lines []string
	for {
		line, err := readDCLine(reader)
		if err != nil {
			break
		}
		lines = append(lines, line)
	}
	if strings.Join(lines, "|") != "1;12000;500;6000;1|last" {
		t.Fatalf("lines read: %q", lines)
	}

	// On the port: input without a line end, then a long error reply, then
	// a reading that still arrives.
	ext := useFakeDCExtension(t, nil)
	probeDCExtension(t, ext)
	for range 50 {
		ext.port.deliver(t, strings.Repeat("U", 4000))
	}
	ext.port.deliver(t, "\n")
	ext.reading("1;12000;321;6000;1")
	eventually(t, "the reading after the long line", func() bool { return getDCState().Current == 0.321 })
}

func TestDCErrorCodeOfTheExtensionIsCleanedAndCut(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) {
		x.fail["UPD_BEGIN"] = "bad\x1b[31m" + strings.Repeat("A", 300)
	})
	probeDCExtension(t, ext)

	startDCFirmwareUpdate(t, dcFirmwareImage(500))
	update := waitDCFirmwareUpdate(t)
	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, `"bad[31mAAAAAAAAA"`) {
		t.Fatalf("update ended as %+v", update)
	}
	if len(update.Error) > 120 || strings.ContainsRune(update.Error, 0x1b) {
		t.Fatalf("the error keeps what the extension sent: %d bytes", len(update.Error))
	}
}

func TestDCReadingIsNotPublishedAfterTheExtensionIsUnloaded(t *testing.T) {
	var running, finished atomic.Int32
	original := publishDCReading
	publishDCReading = func(DCPowerState) {
		running.Add(1)
		time.Sleep(100 * time.Millisecond)
		running.Add(-1)
		finished.Add(1)
	}
	t.Cleanup(func() { publishDCReading = original })
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.updatable, x.answersVersion = false, false })

	ext.reading("1;12000;500;6000;1")
	eventually(t, "a reading that is being published", func() bool { return running.Load() == 1 })
	ext.reading("1;12000;600;6000;1")
	eventually(t, "the next reading", func() bool { return getDCState().Current == 0.6 })
	if err := extPort.activate(""); err != nil {
		t.Fatal(err)
	}

	if running.Load() != 0 {
		t.Fatal("a reading is still being published after the extension was unloaded")
	}
	done := finished.Load()
	time.Sleep(150 * time.Millisecond)
	if finished.Load() != done {
		t.Fatal("a reading was published after the extension was unloaded")
	}
}
