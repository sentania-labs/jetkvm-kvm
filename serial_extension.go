package kvm

import (
	"errors"
	"os"
	"strconv"
	"syscall"

	"github.com/jetkvm/kvm/internal/sync"
	"go.bug.st/serial"
	"golang.org/x/sys/unix"
)

var (
	errSerialPortClosed = errors.New("serial port is not open")
	errATXNotActive     = errors.New("the ATX power extension is not active")
)

type consoleSettings struct {
	mode *serial.Mode
	echo bool
	norm NormalizationOptions
}

type extensionPort struct {
	open func(mode *serial.Mode) (serial.Port, error)

	mu         sync.Mutex
	port       serial.Port
	extension  string
	stop       chan struct{}
	readerDone <-chan struct{}
	atx        *atxLink
	dc         *dcPowerLink
	mux        *SerialMux
	broker     *ConsoleBroker
	sink       Sink
	settings   consoleSettings
}

func newExtensionPort(open func(mode *serial.Mode) (serial.Port, error)) *extensionPort {
	return &extensionPort{
		open: open,
		settings: consoleSettings{
			mode: defaultMode,
			norm: NormalizationOptions{Mode: ModeNames, LineEnding: LineEnding_LF, PreserveANSI: true},
		},
	}
}

var extPort = newExtensionPort(func(mode *serial.Mode) (serial.Port, error) {
	return openSerialPort(serialPortPath, mode)
})

func openSerialPort(path string, mode *serial.Mode) (serial.Port, error) {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()

	port, err := serial.Open(path, mode)
	if err != nil {
		return nil, err
	}
	setCloseOnExecFromFd3()
	return port, nil
}

func setCloseOnExecFromFd3() {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		serialLogger.Warn().Err(err).Msg("cannot list descriptors to set close-on-exec")
		return
	}
	for _, e := range entries {
		if fd, err := strconv.Atoi(e.Name()); err == nil && fd > 2 {
			unix.CloseOnExec(fd)
		}
	}
}

func (e *extensionPort) activate(extension string) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	// While the DC power extension installs a firmware, its port stays as it
	// is: nothing may be written to it and it is not closed.
	if e.dc != nil && e.dc.isApplying() {
		return errDCFirmwareApplying
	}

	previous, wasOpen := e.extension, e.port != nil
	e.deactivate()

	err := e.start(extension)
	if err != nil && wasOpen {
		_ = e.start(previous)
	}
	return err
}

func (e *extensionPort) start(extension string) error {
	mode := defaultMode
	if extension == "serial-console" {
		mode = e.settings.mode
	}
	port, err := e.open(mode)
	if err != nil {
		serialLogger.Error().
			Err(err).
			Str("path", serialPortPath).
			Str("extension", extension).
			Interface("mode", mode).
			Msg("Error opening serial port")
		return err
	}
	e.port = port
	e.extension = extension

	stop := make(chan struct{})
	e.stop = stop

	switch extension {
	case "atx-power":
		link := startATXLink()
		e.atx = link
		e.readerDone = startPortReader(func() { runATXControl(port, stop, link) })
	case "dc-power":
		registerDCMetrics()
		link := newDCPowerLink(port, stop)
		link.gate = &e.mu
		link.resumeInstall()
		e.dc = link
		publish, publishValues := publishDCReading, publishDCValues
		e.readerDone = startPortReader(func() {
			valuesDone := startPortReader(func() {
				link.runValues(func(state DCExtensionState) { publishValues(state, stop) })
			})
			runDCControl(port, stop, link, publish)
			<-valuesDone
		})
	case "serial-console":
		e.broker = NewConsoleBroker(e.sink, e.settings.norm)
		e.broker.Start()
		e.mux = NewSerialMux(port, e.broker)
		e.mux.SetEchoEnabled(e.settings.echo)
		e.mux.Start()
		e.readerDone = e.mux.readerDone
	}
	return nil
}

func (e *extensionPort) active(extension string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.port != nil && e.extension == extension
}

// dcPower returns the link to the DC power extension while it is active.
func (e *extensionPort) dcPower() *dcPowerLink {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.dc
}

func (e *extensionPort) deactivate() {
	if e.port == nil {
		return
	}
	close(e.stop)
	if e.dc != nil {
		// Wait for a line that is being written, so that the port is not
		// closed under it; with the stop channel closed no other follows.
		e.dc.shutdown()
		dropDCFirmwareUpload(nil)
	}
	if e.mux != nil {
		e.mux.Close()
		e.broker.Close()
	}
	e.port.Close()
	if e.readerDone != nil {
		<-e.readerDone
	}
	if e.atx != nil {
		e.atx.stop()
	}
	e.port, e.stop, e.readerDone, e.mux, e.broker, e.atx, e.dc = nil, nil, nil, nil, nil, nil, nil
}

func startPortReader(run func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		run()
	}()
	return done
}

// writeATX writes a command for the ATX power extension. It reaches the port
// only while that extension is the active one, so a command that was started
// before a switch cannot end up at another extension.
func (e *extensionPort) writeATX(data []byte) error {
	e.mu.Lock()
	port, extension := e.port, e.extension
	e.mu.Unlock()

	if port == nil {
		return errSerialPortClosed
	}
	if extension != "atx-power" {
		return errATXNotActive
	}
	_, err := port.Write(data)
	return err
}

func (e *extensionPort) console() (*SerialMux, *ConsoleBroker) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.mux, e.broker
}

func (e *extensionPort) setConsoleSettings(settings consoleSettings) {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.settings = settings
	if e.mux == nil {
		return
	}
	_ = e.port.SetMode(settings.mode)
	e.mux.SetEchoEnabled(settings.echo)
	e.broker.SetNormOptions(settings.norm)
}

func (e *extensionPort) attachSink(sink Sink) {
	e.mu.Lock()
	e.sink = sink
	broker := e.broker
	if broker != nil {
		broker.SetSink(sink)
	}
	e.mu.Unlock()

	if broker != nil {
		broker.Enqueue(consoleEvent{kind: evRX, data: []byte("[serial attached]\n")})
	}
}

func (e *extensionPort) detachSink(sink Sink) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.sink == sink {
		e.sink = nil
	}
	if e.broker != nil {
		e.broker.ClearSink(sink)
	}
}
