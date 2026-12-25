package kvm

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jetkvm/kvm/internal/sync"
)

// The DC power extension measures on its own when its firmware can: the
// range of the voltage, the highest current, voltage sags, energy, its own
// starts, and whether a load followed the last power command. The KVM asks for
// these values with STAT_ commands; every reply is one line that starts with
// "STAT;". The extension has no clock, so the KVM adds the time of day.
//
// One goroutine per link (runValues) asks, one command at a time, through
// dcPowerLink.ask. Power and update commands go first: a question is written
// only when none of them waits, and gives way to one that comes while it waits
// for its reply. The extension may drop a command that arrives while it is
// busy with a question, so it is left alone until it has answered, or until it
// must be done (dcLinkTimeouts.settle).

const (
	dcValuesProtocol    = 1
	dcValuesProbeTries  = 2
	dcValuesMisses      = 3 // silent rounds until the firmware is asked again
	dcValuesClearTries  = 3
	dcValuesSameCommand = 2 * time.Second
	dcValuesClockStep   = 2 * time.Second
	// dcValuesFirstYear is before every real date. A clock that shows an
	// earlier one has not been set yet.
	dcValuesFirstYear = 2024
)

// Limits of the contract. A reply beyond them is damaged.
const (
	dcValuesLineLimit   = 200
	dcValuesCountLimit  = 4294967295
	dcValuesEnergyLimit = 999999999999
	dcValuesVoltLimit   = 32760
	dcValuesAmpLimit    = 16000
	dcValuesCurrentEnd  = 15999 // the sensor ends here: this much, or more
	dcValuesStartLimit  = 32
	dcValuesFirstStarts = 5
)

const (
	dcValuesSupportUnknown     = "unknown"
	dcValuesSupportSupported   = "supported"
	dcValuesSupportUnsupported = "unsupported"
	// dcValuesSupportIncompatible is a firmware that reports values by
	// another protocol than the one this KVM knows.
	dcValuesSupportIncompatible = "incompatible"
)

var (
	errDCBadReply        = errors.New("the DC power extension sent a reply that cannot be read")
	errDCFirmwareRunning = errors.New("a firmware update of the DC power extension is running")
	errDCGaveWay         = errors.New("another command for the DC power extension went first")
	errDCRestarted       = errors.New("the DC power extension restarted in between")
	errDCNoValues        = errors.New("the DC power extension does not report these values")
)

// DCExtensionState is what the DC power extension measured and counted.
type DCExtensionState struct {
	// Support is "supported", "unsupported" (the firmware does not answer),
	// "incompatible" (a later protocol), or "unknown" while the extension
	// has not been asked or sends no readings.
	Support string `json:"support"`
	// Values is null unless the extension answered lately.
	Values *DCExtensionValues `json:"values"`
}

// DCExtensionRange is what was measured since some moment.
type DCExtensionRange struct {
	MinVoltage *float64 `json:"minVoltage"`
	MaxVoltage *float64 `json:"maxVoltage"`
	MaxCurrent *float64 `json:"maxCurrent"`
	// MaxCurrentIsLimit says that the sensor was at its end: the current
	// was MaxCurrent or more.
	MaxCurrentIsLimit bool   `json:"maxCurrentIsLimit"`
	Sags              *int64 `json:"sags"`
	SagNow            *bool  `json:"sagNow"`
}

// DCExtensionValues holds null for whatever the extension does not know. A
// time is null when the KVM cannot tell it: the KVM notes times while it runs
// and does not keep them.
type DCExtensionValues struct {
	ReadAt *time.Time `json:"readAt"`

	// Since the values were last cleared.
	DCExtensionRange
	LastSagAt     *time.Time `json:"lastSagAt"`
	EnergyWh      *float64   `json:"energyWh"`
	EnergySeconds *int64     `json:"energySeconds"`

	// SinceStart is since the firmware of the extension started. A clear
	// does not change it.
	SinceStart *DCExtensionRange `json:"sinceStart"`

	// LastPowerOn is the last PWR_ON the KVM knows the outcome of.
	LastPowerOn *DCPowerOnResult `json:"lastPowerOn"`
	// UnconfirmedPowerOnAt is the last one no load followed.
	UnconfirmedPowerOnAt *time.Time `json:"unconfirmedPowerOnAt"`

	// Kept by the extension for good.
	Starts        *int64             `json:"starts"`
	ColdStarts    *int64             `json:"coldStarts"`
	UptimeSeconds *int64             `json:"uptimeSeconds"`
	RecentStarts  []DCExtensionStart `json:"recentStarts"`
	LastInstall   *DCLastInstall     `json:"lastInstall"`

	// The rules the extension measures by.
	SagPercent    int64   `json:"sagPercent"`
	LoadThreshold float64 `json:"loadThreshold"`
	LoadSeconds   float64 `json:"loadSeconds"`
}

type DCPowerOnResult struct {
	// Result is "waiting", "confirmed", "unconfirmed" or "unknown".
	// "unconfirmed" is no failure: the output was switched on, and what is
	// connected drew less than the threshold.
	Result  string     `json:"result"`
	Current *float64   `json:"current"`
	At      *time.Time `json:"at"`
}

type DCExtensionStart struct {
	Number int64 `json:"number"`
	// Kind is "power", "run", "watchdog", "jump" or "other".
	Kind string `json:"kind"`
	// RanSeconds is how long the firmware ran before this start: exact for
	// "jump", at least that long for the others.
	RanSeconds *int64     `json:"ranSeconds"`
	At         *time.Time `json:"at"`
}

type DCLastInstall struct {
	// Result is "none", "jump", "finished", "failed" or "unknown".
	Result string `json:"result"`
	Starts *int64 `json:"starts"`
}

type dcValuesInfo struct {
	proto    int64
	saveS    int64
	kept     int64
	sagPct   int64
	floorMA  int64
	windowMS int64
}

type dcRange struct {
	minMV, maxMV, maxMA, sags, sagNow int64
}

type dcStart struct {
	n    int64
	kind string
	ran  int64
	at   time.Time
}

type dcPowerOn struct {
	result string
	mA     int64
	at     time.Time
	// sent is the PWR_ON of the KVM this is the outcome of.
	sent dcSentPowerOn
}

// dcSentPowerOn counts the PWR_ON commands written to the port.
type dcSentPowerOn struct {
	count int
	at    time.Time
}

// dcValuesData is one round of answers. Times carry Go's monotonic clock, see
// dcWallTime.
type dcValuesData struct {
	readAt             time.Time
	span, sinceStart   dcRange
	mWh, energySeconds int64
	dcStarts
	history              []dcStart
	installHow           string
	installStarts        int64
	sagAt, unconfirmedAt time.Time
	lastOn               *dcPowerOn
}

type dcValues struct {
	// timeouts never change while the link lives.
	timeouts dcLinkTimeouts

	// wake asks for a round now.
	wake chan struct{}

	// cycle is held for a round of commands and for a clear, so that no
	// answer from before a clear is stored after it.
	// Lock order: cycle, txMu, then mu of the link or mu below.
	cycle sync.Mutex
	// misses counts the rounds in a row without any reply, checkedAt is
	// when a firmware without values was last asked, and powerOn is the last
	// PWR_ON written before the last question. All guarded by cycle.
	misses    int
	checkedAt time.Time
	powerOn   dcSentPowerOn

	mu sync.Mutex
	// support is unknown until the firmware that runs now has been asked.
	support string
	info    dcValuesInfo
	// data keeps what was seen while the link lives, also across a new
	// detection; complete says that this firmware has answered a round.
	data     dcValuesData
	complete bool
	seen     bool
}

func newDCValues(timeouts dcLinkTimeouts) *dcValues {
	return &dcValues{timeouts: timeouts, wake: make(chan struct{}, 1), support: dcValuesSupportUnknown}
}

func (v *dcValues) nudge() {
	select {
	case v.wake <- struct{}{}:
	default:
	}
}

// forgetFirmware makes the next round ask what the firmware can do.
func (v *dcValues) forgetFirmware() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.support = dcValuesSupportUnknown
	v.complete = false
}

func hasAnyPrefix(line string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

// dcStatFields returns the first count fields after prefix. A later firmware
// may add fields at the end. Every reply is a short line of printable ASCII;
// anything else was damaged on its way.
func dcStatFields(line string, prefix string, count int) ([]string, bool) {
	rest, ok := strings.CutPrefix(line, prefix)
	if !ok || len(line) >= dcValuesLineLimit {
		return nil, false
	}
	for i := range len(line) {
		if line[i] < 0x20 || line[i] > 0x7e {
			return nil, false
		}
	}
	fields := strings.Split(rest, ";")
	if len(fields) < count {
		return nil, false
	}
	return fields[:count], true
}

// dcStatNumbers reads one number per limit. -1 stands for "not known".
func dcStatNumbers(fields []string, limits ...int64) ([]int64, bool) {
	numbers := make([]int64, len(limits))
	for i, limit := range limits {
		n, err := strconv.ParseInt(fields[i], 10, 64)
		if err != nil || n < -1 || n > limit || strconv.FormatInt(n, 10) != fields[i] {
			return nil, false
		}
		numbers[i] = n
	}
	return numbers, true
}

func parseDCValuesInfo(line string) (dcValuesInfo, bool) {
	fields, ok := dcStatFields(line, "STAT;INFO;", 1)
	if !ok {
		return dcValuesInfo{}, false
	}
	proto, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || proto < 0 {
		return dcValuesInfo{}, false
	}
	if proto != dcValuesProtocol {
		// The other fields may mean anything.
		return dcValuesInfo{proto: proto}, true
	}
	fields, ok = dcStatFields(line, "STAT;INFO;", 7)
	if !ok {
		return dcValuesInfo{}, false
	}
	n, ok := dcStatNumbers(fields[1:], dcValuesCountLimit, dcValuesCountLimit, dcValuesStartLimit, 100, dcValuesAmpLimit, dcValuesCountLimit)
	if !ok || n[0] < 1 || n[1] < 1 || n[2] < 1 || n[3] < 1 || n[4] < 0 || n[5] < 0 {
		return dcValuesInfo{}, false
	}
	return dcValuesInfo{proto: proto, saveS: n[1], kept: n[2], sagPct: n[3], floorMA: n[4], windowMS: n[5]}, true
}

type dcStarts struct {
	starts, powerStarts, entries, uptime int64
}

func parseDCStarts(line string, kept int64) (dcStarts, bool) {
	fields, ok := dcStatFields(line, "STAT;STARTS;", 4)
	if !ok {
		return dcStarts{}, false
	}
	n, ok := dcStatNumbers(fields, dcValuesCountLimit, dcValuesCountLimit, kept, dcValuesCountLimit)
	if !ok || n[1] > n[0] || n[2] > n[0] {
		return dcStarts{}, false
	}
	return dcStarts{starts: n[0], powerStarts: n[1], entries: n[2], uptime: n[3]}, true
}

func parseDCStart(line string, index int64) (dcStart, bool) {
	fields, ok := dcStatFields(line, fmt.Sprintf("STAT;START;%d;", index), 3)
	if !ok {
		return dcStart{}, false
	}
	n, ok := dcStatNumbers([]string{fields[0], fields[2]}, dcValuesCountLimit, dcValuesCountLimit)
	if !ok || n[0] < 1 {
		return dcStart{}, false
	}
	return dcStart{n: n[0], kind: dcKnownWord(fields[1], "other", "power", "run", "watchdog", "jump"), ran: n[1]}, true
}

// parseDCRange reads the range since "CLEAR" or since "START".
func parseDCRange(line string, since string) (dcRange, bool) {
	fields, ok := dcStatFields(line, "STAT;RANGE;"+since+";", 5)
	if !ok {
		return dcRange{}, false
	}
	n, ok := dcStatNumbers(fields, dcValuesVoltLimit, dcValuesVoltLimit, dcValuesAmpLimit, dcValuesCountLimit, 1)
	if !ok || n[0] > n[1] || (n[0] < 0) != (n[1] < 0) {
		return dcRange{}, false
	}
	return dcRange{minMV: n[0], maxMV: n[1], maxMA: n[2], sags: n[3], sagNow: n[4]}, true
}

func parseDCEnergy(line string) (mWh, seconds int64, ok bool) {
	fields, ok := dcStatFields(line, "STAT;ENERGY;", 2)
	if !ok {
		return 0, 0, false
	}
	n, ok := dcStatNumbers(fields, dcValuesEnergyLimit, dcValuesCountLimit)
	if !ok {
		return 0, 0, false
	}
	return n[0], n[1], true
}

type dcLoad struct {
	command, result string
	mA, ago         int64
}

func parseDCLoad(line string) (dcLoad, bool) {
	fields, ok := dcStatFields(line, "STAT;LOAD;", 4)
	if !ok {
		return dcLoad{}, false
	}
	n, ok := dcStatNumbers(fields[2:], dcValuesAmpLimit, dcValuesCountLimit)
	if !ok {
		return dcLoad{}, false
	}
	load := dcLoad{
		command: dcKnownWord(fields[0], "", "on", "off", "none"),
		result:  dcKnownWord(fields[1], "unknown", "waiting", "confirmed", "unconfirmed"),
		mA:      n[0],
		ago:     n[1],
	}
	if load.command == "" || (load.command == "none") != (load.ago < 0) {
		return dcLoad{}, false
	}
	return load, true
}

func parseDCLastInstall(line string) (how string, starts int64, ok bool) {
	fields, ok := dcStatFields(line, "STAT;UPD_LAST;", 2)
	if !ok {
		return "", 0, false
	}
	n, ok := dcStatNumbers(fields[1:], dcValuesFirstStarts)
	if !ok {
		return "", 0, false
	}
	return dcKnownWord(fields[0], "unknown", "none", "jump", "finished", "failed"), n[0], true
}

func dcKnownWord(word string, otherwise string, known ...string) string {
	for _, k := range known {
		if word == k {
			return word
		}
	}
	return otherwise
}

// ask runs one STAT_ command; replies are the starts of its replies. The
// caller holds cycle. It is written only when no power or update command
// waits, not shortly after a power command, and not while a firmware update
// runs. When such a command comes while the reply is awaited, ask gives way
// once the extension is done with the question.
func (l *dcPowerLink) ask(command string, replies ...string) (string, error) {
	timeouts := l.values.timeouts
	for {
		l.txMu.Lock()
		if l.urgent.Load() == 0 && (l.lastSent.IsZero() || time.Since(l.lastSent) >= timeouts.quiet) {
			break
		}
		l.txMu.Unlock()
		select {
		case <-l.stop:
			return "", errSerialPortClosed
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer l.txMu.Unlock()

	if l.isUpdating() {
		return "", errDCFirmwareRunning
	}
	l.values.powerOn = l.powerOn
	waiter := make(chan string, 1)
	l.mu.Lock()
	l.waiter, l.question = waiter, replies
	l.mu.Unlock()
	defer l.unlisten()

	err := l.writeLine("\n" + command)
	written := time.Now()
	l.busyUntil = written.Add(timeouts.settle)
	if err != nil {
		return "", err
	}
	settled := time.NewTimer(timeouts.settle)
	defer settled.Stop()
	late := time.NewTimer(timeouts.reply)
	defer late.Stop()
	for {
		select {
		case line := <-waiter:
			l.busyUntil = time.Time{}
			return line, nil
		case <-l.stop:
			return "", errSerialPortClosed
		case <-late.C:
			return "", errDCNoReply
		case <-settled.C:
		case <-l.hurry:
		}
		if l.urgent.Load() > 0 && time.Since(written) >= timeouts.settle {
			return "", errDCGaveWay
		}
	}
}

// askFirmwareAgain makes the next reading start the questions for the version,
// the update capability and the values anew.
func (l *dcPowerLink) askFirmwareAgain() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.updating {
		l.probed = false
	}
}

// valuesReady tells whether the extension is there, has been asked for its
// version, and is not being updated.
func (l *dcPowerLink) valuesReady() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.probed && !l.updating && l.broken == nil && l.aliveLocked(time.Now())
}

// runValues asks for the values until the port closes. publish gets the state
// after every round.
func (l *dcPowerLink) runValues(publish func(DCExtensionState)) {
	if l.values.timeouts.poll <= 0 {
		return
	}
	timer := time.NewTimer(l.values.timeouts.poll)
	defer timer.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-l.values.wake:
		case <-timer.C:
		}
		next := l.values.timeouts.poll
		if l.valuesReady() {
			waiting, err := l.readValues()
			if waiting {
				next = l.values.timeouts.pollWaiting
			}
			switch {
			case err == nil, errors.Is(err, errDCFirmwareRunning):
			case errors.Is(err, errSerialPortClosed):
				return
			case errors.Is(err, errDCGaveWay), errors.Is(err, errDCRestarted):
				next = l.values.timeouts.pollWaiting
			default:
				serialLogger.Warn().Err(err).Msg("cannot read the values of the DC power extension")
			}
		}
		// Also without new values: the last ones may have become too old.
		publish(l.valuesState())
		timer.Reset(next)
	}
}

// detectValues asks whether the firmware reports values. Silence means a
// firmware without them; a line can get lost, so it is asked twice.
func (l *dcPowerLink) detectValues() (support string, err error) {
	l.values.mu.Lock()
	support = l.values.support
	l.values.mu.Unlock()
	if support != dcValuesSupportUnknown {
		return support, nil
	}

	var info dcValuesInfo
	support = dcValuesSupportUnsupported
	for try := 0; try < dcValuesProbeTries; try++ {
		line, err := l.ask("STAT_INFO", "STAT;INFO;")
		if errors.Is(err, errDCNoReply) {
			continue
		}
		if err != nil {
			return dcValuesSupportUnknown, err
		}
		got, ok := parseDCValuesInfo(line)
		if !ok {
			// It does answer, so the firmware knows the question. Ask again later.
			return dcValuesSupportUnknown, errDCBadReply
		}
		info, support = got, dcValuesSupportSupported
		if got.proto != dcValuesProtocol {
			support = dcValuesSupportIncompatible
		}
		break
	}

	l.values.checkedAt = time.Now()
	l.values.mu.Lock()
	l.values.support, l.values.info = support, info
	l.values.mu.Unlock()
	serialLogger.Info().Str("support", support).Msg("DC power extension values")
	return support, nil
}

// recheckFirmware asks a firmware without values once in a while whether it is
// still the same: an extension can be swapped so quickly that its readings
// show no gap.
func (l *dcPowerLink) recheckFirmware() error {
	v := l.values
	if time.Since(v.checkedAt) < v.timeouts.recheck {
		return nil
	}
	v.checkedAt = time.Now()
	line, err := l.ask("STAT_INFO", "STAT;INFO;")
	if errors.Is(err, errDCNoReply) {
		return nil
	}
	if err != nil {
		return err
	}
	v.mu.Lock()
	support := v.support
	v.mu.Unlock()
	if info, ok := parseDCValuesInfo(line); ok && (info.proto == dcValuesProtocol || support == dcValuesSupportUnsupported) {
		l.askFirmwareAgain()
	}
	return nil
}

// readValues runs one round. waiting says that the extension still watches
// whether a load follows the last power command. A round that fails changes
// nothing.
func (l *dcPowerLink) readValues() (waiting bool, err error) {
	v := l.values
	v.cycle.Lock()
	defer v.cycle.Unlock()

	support, err := l.detectValues()
	if err != nil {
		return false, err
	}
	if support != dcValuesSupportSupported {
		return false, l.recheckFirmware()
	}
	v.mu.Lock()
	previous, info, complete, seen := v.data, v.info, v.complete, v.seen
	v.mu.Unlock()

	line, err := l.ask("STAT_STARTS", "STAT;STARTS;")
	if errors.Is(err, errDCNoReply) {
		if v.misses++; v.misses >= dcValuesMisses {
			// It may have been swapped for an older one.
			v.misses = 0
			l.askFirmwareAgain()
		}
	}
	if err != nil {
		return false, err
	}
	v.misses = 0
	data := previous
	data.readAt = time.Now()
	var ok bool
	if data.dcStarts, ok = parseDCStarts(line, info.kept); !ok {
		return false, errDCBadReply
	}

	sameBoard := true
	if !complete || !seen || data.starts != previous.starts || data.entries != previous.entries || !previous.isSameStart(&data) {
		if data.history, err = l.readStartHistory(data.dcStarts); err != nil {
			return false, err
		}
		sameBoard = !seen || previous.isSameBoard(&data, info.saveS)
		if !sameBoard {
			// What was seen of the last one says nothing.
			data.lastOn, data.sagAt, data.unconfirmedAt = nil, time.Time{}, time.Time{}
			seen = false
		}
		var known []dcStart
		if seen {
			known = previous.history
		}
		data.history = stampDCStarts(known, data.history, data.readAt, data.uptime)
		if line, err = l.ask("UPD_LAST", "STAT;UPD_LAST;"); err != nil {
			return false, err
		}
		if data.installHow, data.installStarts, ok = parseDCLastInstall(line); !ok {
			return false, errDCBadReply
		}
	}

	if line, err = l.ask("STAT_RANGE;CLEAR", "STAT;RANGE;CLEAR;"); err != nil {
		return false, err
	}
	if data.span, ok = parseDCRange(line, "CLEAR"); !ok {
		return false, errDCBadReply
	}
	// Sags from before the KVM first looked have no time, and a count that
	// went back is one the extension lost with its power.
	if seen && data.span.sags > max(previous.span.sags, 0) {
		data.sagAt = time.Now()
	}
	if line, err = l.ask("STAT_RANGE;START", "STAT;RANGE;START;"); err != nil {
		return false, err
	}
	if data.sinceStart, ok = parseDCRange(line, "START"); !ok {
		return false, errDCBadReply
	}

	if line, err = l.ask("STAT_ENERGY", "STAT;ENERGY;"); err != nil {
		return false, err
	}
	if data.mWh, data.energySeconds, ok = parseDCEnergy(line); !ok {
		return false, errDCBadReply
	}

	if line, err = l.ask("STAT_LOAD", "STAT;LOAD;"); err != nil {
		return false, err
	}
	load, ok := parseDCLoad(line)
	if !ok {
		return false, errDCBadReply
	}
	data.followLoad(load, v.powerOn, time.Now())

	// Answers from before and after a restart do not fit together.
	if line, err = l.ask("STAT_STARTS", "STAT;STARTS;"); err != nil {
		return false, err
	}
	end := dcValuesData{readAt: time.Now()}
	if end.dcStarts, ok = parseDCStarts(line, info.kept); !ok {
		return false, errDCBadReply
	}
	if end.starts != data.starts || !data.isSameStart(&end) {
		return false, errDCRestarted
	}

	v.mu.Lock()
	v.data, v.complete, v.seen = data, true, true
	v.mu.Unlock()
	if !sameBoard {
		// Another board may have another firmware.
		l.askFirmwareAgain()
	}
	return load.result == "waiting", nil
}

// readStartHistory reads the list that belongs to counts.
func (l *dcPowerLink) readStartHistory(counts dcStarts) ([]dcStart, error) {
	history := make([]dcStart, 0, max(counts.entries, 0))
	for i := range counts.entries {
		line, err := l.ask(fmt.Sprintf("STAT_START;%d", i), fmt.Sprintf("STAT;START;%d;", i), "STAT;ERR;")
		if err != nil {
			return nil, err
		}
		start, ok := parseDCStart(line, i)
		if !ok {
			return nil, errDCBadReply
		}
		// The first entry is the start that was counted last, and the
		// numbers fall from there. If not, the extension started again.
		if i == 0 && start.n != counts.starts || i > 0 && start.n >= history[i-1].n {
			return nil, errDCRestarted
		}
		history = append(history, start)
	}
	return history, nil
}

// dcSlack is how far the clocks of the KVM and the extension may be apart
// after some seconds, with whole seconds and the time of a reply on top.
func dcSlack(seconds float64) float64 { return 3 + seconds/100 }

// isSameStart tells whether the firmware ran on from d to later: its uptime
// grew as much as time went by.
func (d *dcValuesData) isSameStart(later *dcValuesData) bool {
	if d.uptime < 0 || later.uptime < 0 {
		return d.uptime == later.uptime
	}
	elapsed := later.readAt.Sub(d.readAt).Seconds()
	return math.Abs(float64(later.uptime-d.uptime)-elapsed) <= dcSlack(elapsed)
}

// isSameBoard tells whether later can be the board that gave d. Boards have no
// serial number, but the counts only grow, entries of the start list never
// change, and what ran since d cannot have taken longer than the time since.
func (d *dcValuesData) isSameBoard(later *dcValuesData, saveS int64) bool {
	newStarts, newPowerStarts := later.starts-d.starts, later.powerStarts-d.powerStarts
	if newStarts < 0 || newPowerStarts < 0 || newPowerStarts > newStarts {
		return false
	}
	if newStarts == 0 && !d.isSameStart(later) {
		return false
	}
	known := make(map[int64]dcStart, len(d.history))
	for _, start := range d.history {
		known[start.n] = start
	}
	elapsed := later.readAt.Sub(d.readAt).Seconds()
	slack := dcSlack(elapsed)
	sinceThen := 0.0
	if newStarts > 0 {
		sinceThen = float64(max(later.uptime, 0))
	}
	for _, start := range later.history {
		if old, ok := known[start.n]; ok && (old.kind != start.kind || old.ran != start.ran) {
			return false
		}
		ran := float64(start.ran)
		switch {
		case start.ran < 0:
		case start.n > d.starts+1:
			sinceThen += ran
		case start.n == d.starts+1 && d.uptime >= 0:
			// This is how long the start seen last ran in the end. It is
			// saved every saveS seconds.
			uptime := float64(d.uptime)
			if ran > uptime+elapsed+slack || ran+float64(saveS)+slack < uptime {
				return false
			}
		}
	}
	return sinceThen <= elapsed+slack
}

// stampDCStarts adds the time to each start. The start that runs now began
// uptime ago. One that came up since the last look, but is not the newest,
// gets the same time: it was a little earlier. Older ones the KVM never saw
// have none. previous is empty for a board that was not seen before.
func stampDCStarts(previous []dcStart, history []dcStart, now time.Time, uptime int64) []dcStart {
	known := make(map[int64]time.Time, len(previous))
	for _, start := range previous {
		known[start.n] = start.at
	}
	var newest time.Time
	if uptime >= 0 {
		newest = now.Add(-time.Duration(uptime) * time.Second)
	}
	stamped := make([]dcStart, 0, len(history))
	for i, start := range history {
		if at := known[start.n]; !at.IsZero() {
			start.at = at
		} else if i == 0 || (len(previous) > 0 && start.n > previous[0].n) {
			start.at = newest
		}
		stamped = append(stamped, start)
	}
	return stamped
}

// followLoad keeps the outcome of the last power-on. The extension only knows
// its last power command, on or off, and forgets it when it restarts. sent is
// the last PWR_ON the KVM had written when it asked.
func (d *dcValuesData) followLoad(load dcLoad, sent dcSentPowerOn, now time.Time) {
	last := d.lastOn
	if load.command != "on" {
		if last != nil && last.result == "waiting" {
			on := *last
			on.result = "unknown"
			d.lastOn = &on
		}
		return
	}
	// ago_s is in whole seconds, so the same command is seen at slightly
	// different times. An outcome is final: another one is another command.
	at := now.Add(-time.Duration(load.ago) * time.Second)
	switch {
	case last != nil && last.sent.count == sent.count && at.Sub(last.at).Abs() < dcValuesSameCommand &&
		(last.result == "waiting" || (last.result == load.result && last.mA == load.mA)):
		at = last.at
	case at.Sub(sent.at).Abs() < dcValuesSameCommand:
		at = sent.at
	}
	d.lastOn = &dcPowerOn{result: load.result, mA: load.mA, at: at, sent: sent}
	if load.result == "unconfirmed" {
		d.unconfirmedAt = at
	}
}

// clearValues sets the energy counter to zero and starts the ranges and the
// count of sags anew. Repeating the command is harmless, so it is sent again
// when its reply was lost or another command went first.
func (l *dcPowerLink) clearValues() error {
	v := l.values
	v.cycle.Lock()
	defer v.cycle.Unlock()

	v.mu.Lock()
	supported := v.support == dcValuesSupportSupported
	v.mu.Unlock()
	if !supported {
		return errDCNoValues
	}
	var err error
	for range dcValuesClearTries {
		_, err = l.ask("STAT_CLEAR", "STAT;OK;CLEAR")
		if !errors.Is(err, errDCNoReply) && !errors.Is(err, errDCGaveWay) {
			break
		}
	}
	if err != nil {
		return err
	}

	v.mu.Lock()
	v.data.span = dcRange{minMV: -1, maxMV: -1, maxMA: -1}
	v.data.mWh, v.data.energySeconds = 0, 0
	v.data.sagAt = time.Time{}
	v.mu.Unlock()
	v.nudge()
	return nil
}

// valuesState is what the KVM knows now. Values that could not be read for a
// while are not shown as if they were current.
func (l *dcPowerLink) valuesState() DCExtensionState {
	now := time.Now()
	l.mu.Lock()
	known := l.broken == nil && (l.updating || (l.probed && l.aliveLocked(now)))
	l.mu.Unlock()

	v := l.values
	v.mu.Lock()
	defer v.mu.Unlock()
	if !known {
		return DCExtensionState{Support: dcValuesSupportUnknown}
	}
	state := DCExtensionState{Support: v.support}
	if v.support == dcValuesSupportSupported && v.complete && now.Sub(v.data.readAt) < l.values.timeouts.stale {
		state.Values = v.data.export(v.info, now)
	}
	return state
}

// dcWallTime gives the time of day of a moment. The clock of the KVM may be
// set after the moment was noted, so the time that has passed since then,
// which does not depend on the clock, is taken off the time now.
func dcWallTime(at time.Time, now time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	wall := now.Round(0).Add(-now.Sub(at))
	if noted := at.Round(0); wall.Sub(noted).Abs() < dcValuesClockStep {
		wall = noted
	}
	wall = wall.UTC().Truncate(time.Second)
	if wall.Year() < dcValuesFirstYear {
		return nil
	}
	return &wall
}

func dcCount(n int64) *int64 {
	if n < 0 {
		return nil
	}
	return &n
}

func dcThousandth(n int64) *float64 {
	if n < 0 {
		return nil
	}
	value := float64(n) / 1000
	return &value
}

func (r dcRange) export() DCExtensionRange {
	out := DCExtensionRange{
		MinVoltage:        dcThousandth(r.minMV),
		MaxVoltage:        dcThousandth(r.maxMV),
		MaxCurrent:        dcThousandth(r.maxMA),
		MaxCurrentIsLimit: r.maxMA >= dcValuesCurrentEnd,
		Sags:              dcCount(r.sags),
	}
	if r.sagNow >= 0 {
		now := r.sagNow == 1
		out.SagNow = &now
	}
	return out
}

func (d *dcValuesData) export(info dcValuesInfo, now time.Time) *DCExtensionValues {
	values := &DCExtensionValues{
		ReadAt:               dcWallTime(d.readAt, now),
		DCExtensionRange:     d.span.export(),
		LastSagAt:            dcWallTime(d.sagAt, now),
		EnergyWh:             dcThousandth(d.mWh),
		EnergySeconds:        dcCount(d.energySeconds),
		UnconfirmedPowerOnAt: dcWallTime(d.unconfirmedAt, now),
		Starts:               dcCount(d.starts),
		ColdStarts:           dcCount(d.powerStarts),
		UptimeSeconds:        dcCount(d.uptime),
		RecentStarts:         make([]DCExtensionStart, 0, len(d.history)),
		LastInstall:          &DCLastInstall{Result: d.installHow, Starts: dcCount(d.installStarts)},
		SagPercent:           info.sagPct,
		LoadThreshold:        float64(info.floorMA) / 1000,
		LoadSeconds:          math.Round(float64(info.windowMS)/100) / 10,
	}
	sinceStart := d.sinceStart.export()
	values.SinceStart = &sinceStart
	if d.lastOn != nil {
		values.LastPowerOn = &DCPowerOnResult{
			Result:  d.lastOn.result,
			Current: dcThousandth(d.lastOn.mA),
			At:      dcWallTime(d.lastOn.at, now),
		}
	}
	for _, start := range d.history {
		values.RecentStarts = append(values.RecentStarts, DCExtensionStart{
			Number:     start.n,
			Kind:       start.kind,
			RanSeconds: dcCount(start.ran),
			At:         dcWallTime(start.at, now),
		})
	}
	return values
}

// getDCExtensionState must not be called by what the port waits for when it
// closes: it takes the lock of the port.
func getDCExtensionState() DCExtensionState {
	link := extPort.dcPower()
	if link == nil {
		return DCExtensionState{Support: dcValuesSupportUnknown}
	}
	return link.valuesState()
}

func rpcGetDCExtensionValues() (DCExtensionState, error) {
	return getDCExtensionState(), nil
}

func rpcClearDCExtensionValues() error {
	link := extPort.dcPower()
	if link == nil {
		return errDCNotActive
	}
	return link.clearValues()
}

// publishDCValues sends the values to MQTT. stop is closed when the extension
// is unloaded.
var publishDCValues = func(state DCExtensionState, stop <-chan struct{}) {
	if mqttManager != nil {
		mqttManager.followDCValues(state, stop)
	}
}

// dcValuesText adds the values to the power state in words.
func dcValuesText(state DCExtensionState) string {
	if state.Values == nil {
		return ""
	}
	v := state.Values
	var text strings.Builder
	if v.EnergyWh != nil {
		fmt.Fprintf(&text, " Energy: %.3f Wh.", *v.EnergyWh)
	}
	if v.MinVoltage != nil && v.MaxVoltage != nil {
		fmt.Fprintf(&text, " Lowest voltage: %.2f V. Highest voltage: %.2f V.", *v.MinVoltage, *v.MaxVoltage)
	}
	if v.MaxCurrent != nil {
		orMore := ""
		if v.MaxCurrentIsLimit {
			orMore = " or more"
		}
		fmt.Fprintf(&text, " Highest current: %.2f A%s.", *v.MaxCurrent, orMore)
	}
	if v.Sags != nil {
		fmt.Fprintf(&text, " Voltage sags: %d.", *v.Sags)
	}
	if v.ColdStarts != nil {
		fmt.Fprintf(&text, " Cold starts of the extension: %d.", *v.ColdStarts)
	}
	return text.String()
}
