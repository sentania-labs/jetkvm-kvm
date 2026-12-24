package kvm

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"strconv"
	"strings"
	"sync"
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
	// lateDuplicates answers every chunk a second time.
	lateDuplicates bool

	newVersion string
	// applyGate, when set, holds back the version line of the new firmware.
	applyGate chan struct{}
	// noNewVersion keeps the new firmware from reporting its version.
	noNewVersion bool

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
	n, err := p.fakeSerialPort.Write(data)
	if err != nil {
		return n, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" {
			p.ext.handle(line)
		}
	}
	return n, nil
}

var dcTestTimeouts = dcLinkTimeouts{
	reply:     150 * time.Millisecond,
	slowReply: 300 * time.Millisecond,
	apply:     500 * time.Millisecond,
	silence:   time.Hour,
}

// useFakeDCExtension activates the DC power extension on a port that the
// returned fake answers. configure runs before the port opens.
func useFakeDCExtension(t *testing.T, configure func(*fakeDCExtension)) *fakeDCExtension {
	t.Helper()
	ext := &fakeDCExtension{
		port:           newFakeSerialPort(),
		out:            make(chan string, 4096),
		version:        "0.3.0",
		newVersion:     "0.4.0",
		answersVersion: true,
		updatable:      true,
		maxSize:        400 * 1024,
		chunk:          128,
		state:          "idle",
		failAtOffset:   -1,
		fail:           map[string]string{},
		skip:           map[string]int{},
		ignore:         map[string]int{},
	}
	if configure != nil {
		configure(ext)
	}

	originalTimeouts := dcLinkDefaultTimeouts
	dcLinkDefaultTimeouts = dcTestTimeouts
	originalPort := extPort
	extPort = newExtensionPort(func(*serial.Mode) (serial.Port, error) {
		return fakeDCPort{fakeSerialPort: ext.port, ext: ext}, nil
	})
	pumped := make(chan struct{})
	go ext.pump(pumped)
	t.Cleanup(func() {
		_ = extPort.activate("")
		_ = ext.port.Close()
		<-pumped
		extPort = originalPort
		dcLinkDefaultTimeouts = originalTimeouts
		dcFirmwareUpload.mu.Lock()
		dcFirmwareUpload.data = nil
		dcFirmwareUpload.mu.Unlock()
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
	if name == "UPD_DATA" && x.dataDelay > 0 {
		delay := x.dataDelay
		x.mu.Unlock()
		time.Sleep(delay)
		x.mu.Lock()
	}
	defer x.mu.Unlock()

	if name == "VERSION" {
		if x.answersVersion {
			x.out <- "EXTVER;jetkvm-dc;" + x.version
		}
		return
	}
	if !x.updatable || !strings.HasPrefix(name, "UPD_") {
		return
	}
	if x.ignore[name] > 0 {
		x.ignore[name]--
		return
	}

	reply := x.answer(name, args)
	if x.skip[name] > 0 {
		x.skip[name]--
		return
	}
	x.out <- reply
	if name == "UPD_DATA" && x.lateDuplicates {
		x.out <- reply
	}
	if reply != "UPD;OK;APPLYING" {
		return
	}
	x.version = x.newVersion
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
	image := make([]byte, dcFirmwareHeaderSize, dcFirmwareHeaderSize+payloadSize)
	copy(image, dcFirmwareMagic)
	binary.LittleEndian.PutUint32(image[4:], 1)
	binary.LittleEndian.PutUint32(image[8:], uint32(payloadSize))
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
		got, err := rpcUploadDCFirmwareChunk(offset, base64.StdEncoding.EncodeToString(image[offset:end]))
		if err != nil {
			t.Fatal(err)
		}
		if got != end {
			t.Fatalf("upload reports %d bytes stored after the piece that ends at %d", got, end)
		}
	}
}

func startDCFirmwareUpdate(t *testing.T, image []byte) {
	t.Helper()
	uploadDCFirmware(t, image)
	if err := rpcStartDCFirmwareUpdate(); err != nil {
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
	if state.Version != "0.3.0" || state.Support != dcFirmwareSupportSupported || state.MaxSize != 400*1024 {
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
	err := rpcStartDCFirmwareUpdate()
	if err == nil || !strings.Contains(err.Error(), "by USB first") {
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

	if state := probeDCExtension(t, ext); state.Version != "0.3.0" {
		t.Fatalf("first version: %+v", state)
	}

	// Another extension, or the same one after an update by USB.
	ext.set(func() {
		ext.version = "0.2.0"
		ext.updatable = false
	})
	time.Sleep(40 * time.Millisecond)
	ext.reading("1;12000;500;6000;1")
	eventually(t, "the version of the other firmware", func() bool {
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
	if update.OldVersion != "0.3.0" || update.NewVersion != "0.4.0" {
		t.Fatalf("versions of the update: %+v", update)
	}
	if update.BytesSent != len(image) || update.BytesTotal != len(image) {
		t.Fatalf("progress at the end: %+v", update)
	}
	if !bytes.Equal(ext.appliedImage(), image) {
		t.Fatal("the extension installed something other than the file")
	}
	if state := dcFirmwareState(t); state.Version != "0.4.0" {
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
		{"UPD_END", "image", "not a firmware it can run"},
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

	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "stopped answering at byte 0 of 1016, after 4 attempts") {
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

	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "did not answer; check that it is connected") {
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

	if update.Phase != dcFirmwarePhaseFailed || !strings.Contains(update.Error, "did not report back within 500ms") ||
		!strings.Contains(update.Error, "it now reports version 0.4.0") {
		t.Fatalf("update ended as %+v", update)
	}
	if ext.count("UPD_ABORT") != 0 {
		t.Fatal("UPD_ABORT was sent after UPD_APPLY")
	}
	commands := ext.received()
	if last := commands[len(commands)-1]; last != "VERSION" || ext.count("VERSION") != 2 {
		t.Fatalf("commands after the silent install: %q", commands[len(commands)-3:])
	}
	if state := dcFirmwareState(t); state.Version != "0.4.0" {
		t.Fatalf("version after the silent install: %+v", state)
	}

	ext.set(func() { ext.answersVersion = false })
	ext.reading("1;12000;500;6000;1")
	eventually(t, "the capability after the failure", func() bool {
		return dcFirmwareState(t).Support == dcFirmwareSupportSupported
	})
	startDCFirmwareUpdate(t, dcFirmwareImage(500))
	if update := waitDCFirmwareUpdate(t); !strings.Contains(update.Error, "it does not answer now either") {
		t.Fatalf("update of an extension that stays silent ended as %+v", update)
	}
	if err := setDCPowerState(true); err != nil {
		t.Fatalf("power command after the update gave up: %v", err)
	}
}

func TestDCReadingsAndRepliesShareThePort(t *testing.T) {
	ext := useFakeDCExtension(t, func(x *fakeDCExtension) {
		x.fragment = true
		x.lateDuplicates = true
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
	for dcFirmwareState(t).Update.Phase == dcFirmwarePhaseSending || dcFirmwareState(t).Update.Phase == dcFirmwarePhaseChecking {
		seen[getDCState().Current] = true
		time.Sleep(100 * time.Microsecond)
	}
	update := waitDCFirmwareUpdate(t)
	close(stop)
	readings.Wait()

	if update.Phase != dcFirmwarePhaseDone || update.NewVersion != "0.4.0" {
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
	err := rpcStartDCFirmwareUpdate()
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
		{"cut off", good[:len(good)-100], "incomplete or damaged"},
		{"no firmware", good[:dcFirmwareHeaderSize], "incomplete or damaged"},
		{"trailing data", append(change(func(image []byte) []byte { return image }), 0), "incomplete or damaged"},
		{"changed byte", change(func(image []byte) []byte { image[500] ^= 1; return image }), "checksum does not match"},
	}

	ext := useFakeDCExtension(t, nil)
	probeDCExtension(t, ext)
	written := ext.port.writtenString()

	for _, c := range cases {
		uploadDCFirmware(t, c.image)
		err := rpcStartDCFirmwareUpdate()
		if err == nil || !strings.Contains(err.Error(), c.reason) {
			t.Errorf("%s: error %v, want one with %q", c.name, err, c.reason)
		}
	}
	if err := rpcStartDCFirmwareUpdate(); err == nil || !strings.Contains(err.Error(), "no firmware file was uploaded") {
		t.Errorf("start without a file: %v", err)
	}

	ext.set(func() { ext.maxSize = 500 })
	link := extPort.dcPower()
	link.mu.Lock()
	link.info.maxSize = 500
	link.mu.Unlock()
	uploadDCFirmware(t, good)
	if err := rpcStartDCFirmwareUpdate(); err == nil || !strings.Contains(err.Error(), "takes at most 500") {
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

	if _, err := rpcUploadDCFirmwareChunk(0, "not base64!"); err == nil {
		t.Error("a piece that is not base64 was taken")
	}
	if _, err := rpcUploadDCFirmwareChunk(0, encode([]byte("abcd"))); err != nil {
		t.Fatal(err)
	}
	if _, err := rpcUploadDCFirmwareChunk(8, encode([]byte("efgh"))); err == nil || !strings.Contains(err.Error(), "offset 4") {
		t.Errorf("a piece that leaves a gap: %v", err)
	}
	if got, err := rpcUploadDCFirmwareChunk(4, encode([]byte("efgh"))); err != nil || got != 8 {
		t.Errorf("the piece that follows: %d, %v", got, err)
	}
	if got, err := rpcUploadDCFirmwareChunk(0, encode([]byte("xy"))); err != nil || got != 2 {
		t.Errorf("a new file after another: %d, %v", got, err)
	}

	big := encode(make([]byte, 512*1024))
	if _, err := rpcUploadDCFirmwareChunk(0, big); err != nil {
		t.Fatal(err)
	}
	if _, err := rpcUploadDCFirmwareChunk(512*1024, big); err != nil {
		t.Fatal(err)
	}
	if _, err := rpcUploadDCFirmwareChunk(1024*1024, encode([]byte{1})); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("a file over the limit: %v", err)
	}

	if err := extPort.activate("atx-power"); err != nil {
		t.Fatal(err)
	}
	if _, err := rpcUploadDCFirmwareChunk(0, encode([]byte("abcd"))); !errors.Is(err, errDCNotActive) {
		t.Errorf("upload without the DC power extension: %v", err)
	}
	if err := rpcStartDCFirmwareUpdate(); !errors.Is(err, errDCNotActive) {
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
	if err := rpcCancelDCFirmwareUpdate(); err == nil || !strings.Contains(err.Error(), "no longer be cancelled") {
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
	if update := waitDCFirmwareUpdate(t); update.Phase != dcFirmwarePhaseDone || update.NewVersion != "0.4.0" {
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
		_, _ = link.queryInfo()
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
	if !link.handleLine("EXTVER;jetkvm-dc;0.2.0") || link.firmwareState().Version != "0.2.0" {
		t.Fatalf("version line of the stock firmware: %+v", link.firmwareState())
	}
	if !link.handleLine("EXTVER;jetkvm-dc;1.0\x1b[31m" + strings.Repeat("9", 200)) {
		t.Fatal("a version line was taken for a reading")
	}
	if got := link.firmwareState().Version; len(got) != dcFirmwareVersionLimit || strings.ContainsRune(got, 0x1b) {
		t.Fatalf("version %q was not cleaned", got)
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
	for _, line := range []string{
		"UPD;INFO;2;409600;256;idle",
		"UPD;INFO;1;0;256;idle",
		"UPD;INFO;1;409600;64;idle",
		"UPD;INFO;1;409600;256",
		"UPD;OK;0",
		"UPD;INFO;1;x;256;idle",
	} {
		if _, ok := parseDCUpdateInfo(line); ok {
			t.Errorf("%q was taken as update support", line)
		}
	}
}
