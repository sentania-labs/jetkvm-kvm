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

// From firmware 0.4.0 on, the DC power extension measures on its own: the
// range of the voltage, the highest current, voltage sags, energy, its own
// starts, and whether a load followed the last power command. The KVM asks for
// these values with STAT_ commands; every reply is one line that starts with
// "STAT;". The extension has no clock, so the KVM adds the time of day.
//
// One goroutine per link (runValues) asks, one command at a time, through
// dcPowerLink.ask. That lets power commands go first and never writes while a
// firmware update runs.

const (
	dcValuesProtocol    = 1
	dcValuesProbeTries  = 2
	dcValuesStartLimit  = 32
	dcValuesCurrentEnd  = 15999 // the sensor ends here: this much, or more
	dcValuesSameCommand = 3 * time.Second
	dcValuesClockStep   = 2 * time.Second
	// dcValuesFirstYear is before every real date. A clock that shows an
	// earlier one has not been set yet.
	dcValuesFirstYear = 2024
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
	errDCNoValues        = errors.New("the DC power extension does not report these values")
)

// DCExtensionState is what the DC power extension measured and counted.
type DCExtensionState struct {
	// Support is "supported", "unsupported" (firmware before 0.4.0),
	// "incompatible" (a later protocol), or "unknown" while the extension
	// has not been asked or sends no readings.
	Support string `json:"support"`
	// Values is null unless the extension answered lately.
	Values *DCExtensionValues `json:"values"`
}

// DCExtensionValues holds null for whatever the extension does not know. A
// time is null when the KVM cannot tell it.
type DCExtensionValues struct {
	ReadAt *time.Time `json:"readAt"`

	// Since the values were last cleared.
	MinVoltage *float64 `json:"minVoltage"`
	MaxVoltage *float64 `json:"maxVoltage"`
	MaxCurrent *float64 `json:"maxCurrent"`
	// MaxCurrentIsLimit says that the sensor was at its end: the current
	// was MaxCurrent or more.
	MaxCurrentIsLimit bool       `json:"maxCurrentIsLimit"`
	Sags              *int64     `json:"sags"`
	SagNow            *bool      `json:"sagNow"`
	LastSagAt         *time.Time `json:"lastSagAt"`
	EnergyWh          *float64   `json:"energyWh"`
	EnergySeconds     *int64     `json:"energySeconds"`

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
}

// dcValuesData is one round of answers. Times carry Go's monotonic clock, see
// dcWallTime.
type dcValuesData struct {
	readAt               time.Time
	span                 dcRange
	mWh, energySeconds   int64
	starts, powerStarts  int64
	entries, uptime      int64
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

// dcStatFields returns the first count fields after prefix. A later firmware
// may add fields at the end.
func dcStatFields(line string, prefix string, count int) ([]string, bool) {
	rest, ok := strings.CutPrefix(line, prefix)
	if !ok {
		return nil, false
	}
	fields := strings.Split(rest, ";")
	if len(fields) < count {
		return nil, false
	}
	return fields[:count], true
}

// dcStatNumbers reads numbers, where -1 stands for "not known".
func dcStatNumbers(fields []string) ([]int64, bool) {
	numbers := make([]int64, len(fields))
	for i, field := range fields {
		n, err := strconv.ParseInt(field, 10, 64)
		if err != nil || n < -1 {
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
	n, ok := dcStatNumbers(fields)
	if !ok || n[4] < 1 || n[4] > 100 || n[5] < 0 || n[6] < 0 {
		return dcValuesInfo{}, false
	}
	return dcValuesInfo{proto: proto, sagPct: n[4], floorMA: n[5], windowMS: n[6]}, true
}

func parseDCStarts(line string) (starts, powerStarts, entries, uptime int64, ok bool) {
	fields, ok := dcStatFields(line, "STAT;STARTS;", 4)
	if !ok {
		return 0, 0, 0, 0, false
	}
	n, ok := dcStatNumbers(fields)
	if !ok {
		return 0, 0, 0, 0, false
	}
	return n[0], n[1], n[2], n[3], true
}

func parseDCStart(line string, index int64) (dcStart, bool) {
	fields, ok := dcStatFields(line, fmt.Sprintf("STAT;START;%d;", index), 3)
	if !ok {
		return dcStart{}, false
	}
	n, ok := dcStatNumbers([]string{fields[0], fields[2]})
	if !ok || n[0] < 1 {
		return dcStart{}, false
	}
	return dcStart{n: n[0], kind: dcKnownWord(fields[1], "other", "power", "run", "watchdog", "jump"), ran: n[1]}, true
}

func parseDCRange(line string) (dcRange, bool) {
	fields, ok := dcStatFields(line, "STAT;RANGE;CLEAR;", 5)
	if !ok {
		return dcRange{}, false
	}
	n, ok := dcStatNumbers(fields)
	if !ok || n[4] > 1 || n[0] > n[1] {
		return dcRange{}, false
	}
	return dcRange{minMV: n[0], maxMV: n[1], maxMA: n[2], sags: n[3], sagNow: n[4]}, true
}

func parseDCEnergy(line string) (mWh, seconds int64, ok bool) {
	fields, ok := dcStatFields(line, "STAT;ENERGY;", 2)
	if !ok {
		return 0, 0, false
	}
	n, ok := dcStatNumbers(fields)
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
	n, ok := dcStatNumbers(fields[2:])
	if !ok {
		return dcLoad{}, false
	}
	load := dcLoad{
		command: dcKnownWord(fields[0], "", "on", "off", "none"),
		result:  dcKnownWord(fields[1], "unknown", "waiting", "confirmed", "unconfirmed"),
		mA:      n[0],
		ago:     n[1],
	}
	if load.command == "" || (load.command == "on" && load.ago < 0) {
		return dcLoad{}, false
	}
	return load, true
}

func parseDCLastInstall(line string) (how string, starts int64, ok bool) {
	fields, ok := dcStatFields(line, "STAT;UPD_LAST;", 2)
	if !ok {
		return "", 0, false
	}
	n, ok := dcStatNumbers(fields[1:])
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

// ask runs one STAT_ command. It lets every power command that waits go
// first, leaves the extension alone for a moment after one, and does not
// write while a firmware update runs.
func (l *dcPowerLink) ask(command string, replies ...string) (string, error) {
	for {
		l.txMu.Lock()
		if l.urgent.Load() == 0 && (l.lastSent.IsZero() || time.Since(l.lastSent) >= l.values.timeouts.quiet) {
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
	return l.converse("\n"+command, l.values.timeouts.reply, nil, func(line string) bool {
		for _, reply := range replies {
			if strings.HasPrefix(line, reply) {
				return true
			}
		}
		return false
	})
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
			case errors.Is(err, errSerialPortClosed):
				return
			case errors.Is(err, errDCFirmwareRunning), errors.Is(err, errDCFirmwareApplying):
			case err != nil:
				serialLogger.Warn().Err(err).Msg("cannot read the values of the DC power extension")
			default:
				publish(l.valuesState())
			}
		}
		timer.Reset(next)
	}
}

// detectValues asks whether the firmware reports values. Silence means a
// firmware before 0.4.0; a line can get lost, so it is asked twice.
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
			// It does answer, so it is no older firmware. Ask again later.
			return dcValuesSupportUnknown, errDCBadReply
		}
		info, support = got, dcValuesSupportSupported
		if got.proto != dcValuesProtocol {
			support = dcValuesSupportIncompatible
		}
		break
	}

	l.values.mu.Lock()
	l.values.support, l.values.info = support, info
	l.values.mu.Unlock()
	serialLogger.Info().Str("support", support).Msg("DC power extension values")
	return support, nil
}

// readValues runs one round. waiting says that the extension still watches
// whether a load follows the last power command. A round that fails changes
// nothing.
func (l *dcPowerLink) readValues() (waiting bool, err error) {
	v := l.values
	v.cycle.Lock()
	defer v.cycle.Unlock()

	support, err := l.detectValues()
	if err != nil || support != dcValuesSupportSupported {
		return false, err
	}
	v.mu.Lock()
	previous, complete, seen := v.data, v.complete, v.seen
	v.mu.Unlock()

	line, err := l.ask("STAT_STARTS", "STAT;STARTS;")
	if err != nil {
		return false, err
	}
	data := previous
	data.readAt = time.Now()
	var ok bool
	if data.starts, data.powerStarts, data.entries, data.uptime, ok = parseDCStarts(line); !ok {
		return false, errDCBadReply
	}
	if !complete || data.starts != previous.starts || data.entries != previous.entries || data.uptime < previous.uptime {
		history, err := l.readStartHistory(min(data.entries, dcValuesStartLimit))
		if err != nil {
			return false, err
		}
		var same bool
		data.history, same = stampDCStarts(previous.history, history, data.readAt, data.uptime)
		if !same {
			// Another board: what was seen of the last one says nothing.
			data.lastOn, data.sagAt, data.unconfirmedAt = nil, time.Time{}, time.Time{}
			seen = false
		}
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
	if data.span, ok = parseDCRange(line); !ok {
		return false, errDCBadReply
	}
	// Sags from before the KVM first looked have no time, and a count that
	// went back is one the extension lost with its power.
	if seen && data.span.sags > max(previous.span.sags, 0) {
		data.sagAt = time.Now()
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
	data.followLoad(load, time.Now())

	v.mu.Lock()
	v.data, v.complete, v.seen = data, true, true
	v.mu.Unlock()
	return load.result == "waiting", nil
}

func (l *dcPowerLink) readStartHistory(entries int64) ([]dcStart, error) {
	history := make([]dcStart, 0, max(entries, 0))
	for i := int64(0); i < entries; i++ {
		line, err := l.ask(fmt.Sprintf("STAT_START;%d", i), fmt.Sprintf("STAT;START;%d;", i), "STAT;ERR;")
		if err != nil {
			return nil, err
		}
		start, ok := parseDCStart(line, i)
		// The numbers fall from one entry to the next. If they do not, the
		// extension started again in between; the next round reads anew.
		if !ok || (i > 0 && start.n >= history[i-1].n) {
			return nil, errDCBadReply
		}
		history = append(history, start)
	}
	return history, nil
}

// stampDCStarts adds the time to each start. The start that runs now began
// uptime ago. One that came up since the last look, but is not the newest,
// gets the same time: it was a little earlier. Older ones the KVM never saw
// have none. same is false when the history is not a continuation of the
// previous one: another board is plugged in.
func stampDCStarts(previous []dcStart, history []dcStart, now time.Time, uptime int64) (stamped []dcStart, same bool) {
	known := make(map[int64]dcStart, len(previous))
	for _, start := range previous {
		known[start.n] = start
	}
	overlap := false
	same = true
	for _, start := range history {
		if old, ok := known[start.n]; ok {
			overlap = true
			same = same && old.kind == start.kind && old.ran == start.ran
		}
	}
	if len(previous) > 0 && !overlap {
		same = false
	}

	var newest time.Time
	if uptime >= 0 {
		newest = now.Add(-time.Duration(uptime) * time.Second)
	}
	for i, start := range history {
		old, isKnown := known[start.n]
		switch {
		case same && isKnown:
			start.at = old.at
		case i == 0, same && len(previous) > 0 && start.n > previous[0].n:
			start.at = newest
		}
		stamped = append(stamped, start)
	}
	return stamped, same
}

// followLoad keeps the outcome of the last power-on. The extension only knows
// its last power command, on or off, and forgets it when it restarts.
func (d *dcValuesData) followLoad(load dcLoad, now time.Time) {
	if load.command != "on" {
		if d.lastOn != nil && d.lastOn.result == "waiting" {
			on := *d.lastOn
			on.result = "unknown"
			d.lastOn = &on
		}
		return
	}
	at := now.Add(-time.Duration(load.ago) * time.Second)
	// ago_s is in whole seconds, so the same command is seen at slightly
	// different times.
	if d.lastOn != nil && at.Sub(d.lastOn.at).Abs() < dcValuesSameCommand {
		at = d.lastOn.at
	}
	d.lastOn = &dcPowerOn{result: load.result, mA: load.mA, at: at}
	if load.result == "unconfirmed" {
		d.unconfirmedAt = at
	}
}

// clearValues sets the energy counter to zero and starts the ranges and the
// count of sags anew. Repeating the command is harmless, so a lost reply gets
// a second try.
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
	_, err := l.ask("STAT_CLEAR", "STAT;OK;CLEAR")
	if errors.Is(err, errDCNoReply) {
		_, err = l.ask("STAT_CLEAR", "STAT;OK;CLEAR")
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

func (d *dcValuesData) export(info dcValuesInfo, now time.Time) *DCExtensionValues {
	values := &DCExtensionValues{
		ReadAt:               dcWallTime(d.readAt, now),
		MinVoltage:           dcThousandth(d.span.minMV),
		MaxVoltage:           dcThousandth(d.span.maxMV),
		MaxCurrent:           dcThousandth(d.span.maxMA),
		MaxCurrentIsLimit:    d.span.maxMA >= dcValuesCurrentEnd,
		Sags:                 dcCount(d.span.sags),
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
	if d.span.sagNow >= 0 {
		now := d.span.sagNow == 1
		values.SagNow = &now
	}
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
