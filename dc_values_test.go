package kvm

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// fakeDCValues plays the STAT_ commands of firmware 0.4.0 on top of
// fakeDCExtension. Its fields are guarded by the mutex of the extension.
type fakeDCValues struct {
	info        string
	starts      []string // STAT_START replies after the index, newest first
	startsTotal int64
	powerStarts int64
	uptime      int64
	span        string
	energy      string
	load        string
	updLast     string

	// silent leaves a command without a reply, count times; -1 is always.
	silent map[string]int
	// replace answers a command with this line instead.
	replace map[string]string
	// delay is how long the extension takes for every reply.
	delay time.Duration
	// saw is called for every command, before the reply.
	saw func(command string)

	// overlaps counts commands that came before the last one was answered,
	// or while a transfer or an install ran.
	overlaps int
	// powerOverlaps counts power commands that came that early.
	powerOverlaps int
	pending       bool
}

func newFakeDCValues() *fakeDCValues {
	return &fakeDCValues{
		info:        "STAT;INFO;1;5;600;8;90;30;5000",
		starts:      []string{"3;jump;7200", "2;power;600", "1;power;-1"},
		startsTotal: 3,
		powerStarts: 2,
		uptime:      100,
		span:        "11800;12400;2150;0;0",
		energy:      "1234567;86400",
		load:        "none;unknown;-1;-1",
		updLast:     "jump;0",
		silent:      map[string]int{},
		replace:     map[string]string{},
	}
}

// handle answers one STAT_ command or UPD_LAST. The caller holds the mutex of
// the extension, which is released while the reply is under way.
func (v *fakeDCValues) handle(x *fakeDCExtension, line string) {
	if v.pending || x.state != "idle" {
		v.overlaps++
	}
	if v.saw != nil {
		v.saw(line)
	}
	if left := v.silent[line]; left != 0 {
		v.silent[line] = left - 1
		return
	}
	reply := v.replace[line]
	if reply == "" {
		reply = v.reply(line)
	}
	if reply == "" {
		return
	}
	v.pending = true
	delay := v.delay
	go func() {
		time.Sleep(delay)
		x.mu.Lock()
		v.pending = false
		x.mu.Unlock()
		x.out <- reply
	}()
}

func (v *fakeDCValues) reply(line string) string {
	switch line {
	case "STAT_INFO":
		return v.info
	case "STAT_STARTS":
		return fmt.Sprintf("STAT;STARTS;%d;%d;%d;%d", v.startsTotal, v.powerStarts, len(v.starts), v.uptime)
	case "STAT_RANGE;CLEAR":
		return "STAT;RANGE;CLEAR;" + v.span
	case "STAT_ENERGY":
		return "STAT;ENERGY;" + v.energy
	case "STAT_LOAD":
		return "STAT;LOAD;" + v.load
	case "UPD_LAST":
		return "STAT;UPD_LAST;" + v.updLast
	case "STAT_CLEAR":
		v.span, v.energy = "-1;-1;-1;0;0", "0;0"
		return "STAT;OK;CLEAR"
	}
	if index, ok := strings.CutPrefix(line, "STAT_START;"); ok {
		i, err := strconv.Atoi(index)
		if err != nil || i < 0 || i >= len(v.starts) {
			return "STAT;ERR;index"
		}
		return fmt.Sprintf("STAT;START;%d;%s", i, v.starts[i])
	}
	return ""
}

var dcValuesTestTimeouts = func() dcLinkTimeouts {
	timeouts := dcTestTimeouts
	timeouts.poll = 20 * time.Millisecond
	timeouts.pollWaiting = 5 * time.Millisecond
	timeouts.quiet = 5 * time.Millisecond
	timeouts.stale = time.Minute
	return timeouts
}()

// useFakeDCValues activates an extension with firmware 0.4.0 and the poller.
func useFakeDCValues(t *testing.T, configure func(*fakeDCExtension)) *fakeDCExtension {
	t.Helper()
	return useFakeDCExtension(t, func(x *fakeDCExtension) {
		x.version, x.newVersion = "0.4.0", "0.4.1"
		x.timeouts = &dcValuesTestTimeouts
		x.values = newFakeDCValues()
		if configure != nil {
			configure(x)
		}
	})
}

func dcValuesOf(t *testing.T, ext *fakeDCExtension, what string, condition func(*DCExtensionValues) bool) *DCExtensionValues {
	t.Helper()
	var values *DCExtensionValues
	eventually(t, what, func() bool {
		values = getDCExtensionState().Values
		return values != nil && condition(values)
	})
	return values
}

func anyDCValues(*DCExtensionValues) bool { return true }

func isDC[T comparable](got *T, want T) bool { return got != nil && *got == want }

func near(at *time.Time, want time.Time) bool {
	return at != nil && at.Sub(want).Abs() < 4*time.Second
}

func TestDCValuesOfFirmware040AreRead(t *testing.T) {
	ext := useFakeDCValues(t, nil)
	if state := getDCExtensionState(); state.Support != dcValuesSupportUnknown || state.Values != nil {
		t.Fatalf("state before the extension sent anything: %+v", state)
	}
	if got := ext.count("STAT_"); got != 0 {
		t.Fatalf("%d commands sent before the extension showed that it is there", got)
	}

	probeDCExtension(t, ext)
	v := dcValuesOf(t, ext, "the values", anyDCValues)
	if getDCExtensionState().Support != dcValuesSupportSupported {
		t.Fatalf("support: %+v", getDCExtensionState())
	}
	if !isDC(v.MinVoltage, 11.8) || !isDC(v.MaxVoltage, 12.4) || !isDC(v.MaxCurrent, 2.15) || v.MaxCurrentIsLimit {
		t.Errorf("range: %v %v %v %v", v.MinVoltage, v.MaxVoltage, v.MaxCurrent, v.MaxCurrentIsLimit)
	}
	if !isDC(v.Sags, 0) || !isDC(v.SagNow, false) || v.LastSagAt != nil {
		t.Errorf("sags: %v %v %v", v.Sags, v.SagNow, v.LastSagAt)
	}
	if !isDC(v.EnergyWh, 1234.567) || !isDC(v.EnergySeconds, 86400) {
		t.Errorf("energy: %v %v", v.EnergyWh, v.EnergySeconds)
	}
	if v.LastPowerOn != nil || v.UnconfirmedPowerOnAt != nil {
		t.Errorf("a power-on that never was: %+v", v.LastPowerOn)
	}
	if !isDC(v.Starts, 3) || !isDC(v.ColdStarts, 2) || !isDC(v.UptimeSeconds, 100) || len(v.RecentStarts) != 3 {
		t.Fatalf("starts: %+v", v)
	}
	newest, first := v.RecentStarts[0], v.RecentStarts[2]
	if newest.Number != 3 || newest.Kind != "jump" || !isDC(newest.RanSeconds, 7200) || !near(newest.At, time.Now().Add(-100*time.Second)) {
		t.Errorf("newest start: %+v", newest)
	}
	if first.Number != 1 || first.Kind != "power" || first.RanSeconds != nil || first.At != nil {
		t.Errorf("first start: %+v", first)
	}
	if v.LastInstall.Result != "jump" || !isDC(v.LastInstall.Starts, 0) {
		t.Errorf("last install: %+v", v.LastInstall)
	}
	if v.SagPercent != 90 || v.LoadThreshold != 0.03 || v.LoadSeconds != 5 {
		t.Errorf("rules: %d %v %v", v.SagPercent, v.LoadThreshold, v.LoadSeconds)
	}

	// The history is long and changes only with a start.
	eventually(t, "more rounds", func() bool { return ext.count("STAT_ENERGY") >= 4 })
	if starts, installs := ext.count("STAT_START;"), ext.count("UPD_LAST"); starts != 3 || installs != 1 {
		t.Errorf("the history was read again without a start: %d STAT_START, %d UPD_LAST", starts, installs)
	}
	if got := ext.count("STAT_INFO"); got != 1 {
		t.Errorf("STAT_INFO asked %d times", got)
	}
}

func TestDCValuesOfAnOlderFirmwareAreNotSupported(t *testing.T) {
	ext := useFakeDCValues(t, func(x *fakeDCExtension) { x.version, x.values = "0.3.0", nil })
	probeDCExtension(t, ext)
	eventually(t, "the decision", func() bool {
		return getDCExtensionState().Support == dcValuesSupportUnsupported
	})
	time.Sleep(5 * dcValuesTestTimeouts.poll)
	if got := ext.count("STAT_INFO"); got != dcValuesProbeTries {
		t.Errorf("STAT_INFO asked %d times, want %d", got, dcValuesProbeTries)
	}
	if got := ext.count("STAT_") - ext.count("STAT_INFO") + ext.count("UPD_LAST"); got != 0 {
		t.Errorf("%d other commands sent to a firmware that does not know them", got)
	}
	if state := getDCExtensionState(); state.Values != nil {
		t.Errorf("values of a firmware that has none: %+v", state.Values)
	}
	if err := rpcClearDCExtensionValues(); !errors.Is(err, errDCNoValues) {
		t.Errorf("clear: %v", err)
	}
	if err := setDCPowerState(true); err != nil {
		t.Error(err)
	}
}

func TestDCValuesDetectionSurvivesALostLine(t *testing.T) {
	ext := useFakeDCValues(t, func(x *fakeDCExtension) { x.values.silent["STAT_INFO"] = 1 })
	probeDCExtension(t, ext)
	dcValuesOf(t, ext, "the values", anyDCValues)
}

func TestDCValuesOfAnotherProtocolAreNotUsed(t *testing.T) {
	ext := useFakeDCValues(t, func(x *fakeDCExtension) { x.values.info = "STAT;INFO;2;whatever" })
	probeDCExtension(t, ext)
	eventually(t, "the decision", func() bool {
		return getDCExtensionState().Support == dcValuesSupportIncompatible
	})
	time.Sleep(3 * dcValuesTestTimeouts.poll)
	if got := ext.count("STAT_"); got != 1 {
		t.Errorf("%d commands sent: %q", got, ext.received())
	}
}

func TestDCValuesAreAskedAgainAfterAnUpdate(t *testing.T) {
	ext := useFakeDCValues(t, func(x *fakeDCExtension) {
		x.version, x.newVersion = "0.3.0", "0.4.0"
		x.valuesAfterUpdate, x.values = x.values, nil
	})
	probeDCExtension(t, ext)
	eventually(t, "the decision on the old firmware", func() bool {
		return getDCExtensionState().Support == dcValuesSupportUnsupported
	})
	startDCFirmwareUpdate(t, dcFirmwareImage(2000))
	if update := waitDCFirmwareUpdate(t); update.Phase != dcFirmwarePhaseDone {
		t.Fatalf("update: %+v", update)
	}
	ext.reading("1;19420.00;1094.73;21279.30;1")
	dcValuesOf(t, ext, "the values of the new firmware", anyDCValues)
}

func TestDCValuesUnknownNumbersAreNull(t *testing.T) {
	ext := useFakeDCValues(t, func(x *fakeDCExtension) {
		v := x.values
		v.span, v.energy, v.load = "-1;-1;-1;0;0", "0;0", "on;unknown;-1;4"
		v.starts, v.startsTotal, v.powerStarts = nil, 0, 0
		v.updLast = "none;0"
	})
	probeDCExtension(t, ext)
	v := dcValuesOf(t, ext, "the values", anyDCValues)
	if v.MinVoltage != nil || v.MaxVoltage != nil || v.MaxCurrent != nil || v.MaxCurrentIsLimit {
		t.Errorf("range before the first sample: %+v", v)
	}
	if !isDC(v.EnergyWh, 0) || v.LastPowerOn.Result != "unknown" || v.LastPowerOn.Current != nil {
		t.Errorf("energy %v, power-on %+v", v.EnergyWh, v.LastPowerOn)
	}
	data, err := json.Marshal(getDCExtensionState())
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{`"minVoltage":null`, `"maxCurrent":null`, `"recentStarts":[]`, `"energyWh":0`} {
		if !strings.Contains(string(data), part) {
			t.Errorf("%s is missing in %s", part, data)
		}
	}
}

func TestDCValuesRepliesAreParsed(t *testing.T) {
	good := func(name string, ok bool) {
		t.Helper()
		if !ok {
			t.Errorf("%s was refused", name)
		}
	}
	info, ok := parseDCValuesInfo("STAT;INFO;1;5;600;8;90;30;5000")
	good("info", ok && info == dcValuesInfo{proto: 1, sagPct: 90, floorMA: 30, windowMS: 5000})
	_, ok = parseDCValuesInfo("STAT;INFO;1;5;600;8;90;30;5000;new;fields")
	good("info with more fields", ok)

	starts, power, entries, uptime, ok := parseDCStarts("STAT;STARTS;4294967295;4294967295;8;4294967295;1")
	good("starts at the limit", ok && starts == 4294967295 && power == starts && entries == 8 && uptime == starts)

	for _, kind := range []string{"power", "run", "watchdog", "jump", "other"} {
		start, ok := parseDCStart("STAT;START;7;12;"+kind+";0", 7)
		good("start of kind "+kind, ok && start == dcStart{n: 12, kind: kind})
	}
	start, ok := parseDCStart("STAT;START;0;4294967295;surprise;-1;x", 0)
	good("start of a kind added later", ok && start == dcStart{n: 4294967295, kind: "other", ran: -1})

	span, ok := parseDCRange("STAT;RANGE;CLEAR;0;32760;15999;4294967295;1;9")
	good("range at the limit", ok && span == dcRange{0, 32760, 15999, 4294967295, 1})
	if v := (&dcValuesData{span: span}).export(dcValuesInfo{}, time.Now()); !v.MaxCurrentIsLimit || !isDC(v.MaxVoltage, 32.76) || !isDC(v.SagNow, true) {
		t.Errorf("range at the limit: %+v", v)
	}

	mWh, seconds, ok := parseDCEnergy("STAT;ENERGY;999999999999;4294967295")
	good("energy at the limit", ok && mWh == 999999999999 && seconds == 4294967295)

	for _, result := range []string{"waiting", "confirmed", "unconfirmed", "unknown"} {
		load, ok := parseDCLoad("STAT;LOAD;on;" + result + ";-1;0")
		good("load "+result, ok && load == dcLoad{command: "on", result: result, mA: -1})
	}
	for _, how := range []string{"none", "jump", "finished", "failed"} {
		got, starts, ok := parseDCLastInstall("STAT;UPD_LAST;" + how + ";5")
		good("install "+how, ok && got == how && starts == 5)
	}

	info040 := func(line string) bool { _, ok := parseDCValuesInfo(line); return ok }
	bad := map[string]bool{}
	for _, line := range []string{
		"STAT;INFO;", "STAT;INFO;x", "STAT;INFO;-1", "STAT;INFO;1;5;600;8;90;30", "STAT;INFO;1;5;600;8;0;30;5000",
		"STAT;INFO;1;5;600;8;101;30;5000", "STAT;INFO;1;5;600;8;90;-1;5000", "STAT;INFO;1;5;600;8;90;30;", "STAT;OK;CLEAR",
	} {
		bad[line] = info040(line)
	}
	for _, line := range []string{"STAT;STARTS;1;2;3", "STAT;STARTS;1;2;3;x", "STAT;STARTS;1;2;3;-2", "STAT;STARTS;1.5;2;3;4", "STAT;STARTS;99999999999999999999;2;3;4"} {
		_, _, _, _, bad[line] = parseDCStarts(line)
	}
	for _, line := range []string{"STAT;START;1;5;power;3", "STAT;START;0;0;power;3", "STAT;START;0;-1;power;3", "STAT;START;0;5;power", "STAT;ERR;index"} {
		_, bad[line] = parseDCStart(line, 0)
	}
	for _, line := range []string{"STAT;RANGE;START;1;2;3;0;0", "STAT;RANGE;CLEAR;1;2;3;0", "STAT;RANGE;CLEAR;5;2;3;0;0", "STAT;RANGE;CLEAR;1;2;3;0;2", "STAT;RANGE;CLEAR;;2;3;0;0"} {
		_, bad[line] = parseDCRange(line)
	}
	for _, line := range []string{"STAT;ENERGY;5", "STAT;ENERGY;5;", "STAT;ENERGY;1e3;5"} {
		_, _, bad[line] = parseDCEnergy(line)
	}
	for _, line := range []string{"STAT;LOAD;on;confirmed;5", "STAT;LOAD;maybe;confirmed;5;5", "STAT;LOAD;on;confirmed;5;-1", "STAT;LOAD;on;confirmed;x;1"} {
		_, bad[line] = parseDCLoad(line)
	}
	for _, line := range []string{"STAT;UPD_LAST;jump", "STAT;UPD_LAST;jump;x"} {
		_, _, bad[line] = parseDCLastInstall(line)
	}
	for line, taken := range bad {
		if taken {
			t.Errorf("%q was taken", line)
		}
	}
}

func TestDCValuesMalformedReplyKeepsTheLastValues(t *testing.T) {
	ext := useFakeDCValues(t, nil)
	probeDCExtension(t, ext)
	dcValuesOf(t, ext, "the values", anyDCValues)

	ext.set(func() {
		ext.values.replace["STAT_ENERGY"] = "STAT;ENERGY;12;garbage"
		ext.values.span = "1;2;3;0;0"
	})
	asked := ext.count("STAT_ENERGY")
	eventually(t, "rounds with a malformed reply", func() bool { return ext.count("STAT_ENERGY") > asked+3 })
	if v := getDCExtensionState().Values; v == nil || !isDC(v.EnergyWh, 1234.567) || !isDC(v.MinVoltage, 11.8) {
		t.Fatalf("half of a failed round was taken: %+v", v)
	}

	ext.set(func() { delete(ext.values.replace, "STAT_ENERGY") })
	dcValuesOf(t, ext, "the values after the fault", func(v *DCExtensionValues) bool { return isDC(v.MinVoltage, 0.001) })
}

func TestDCValuesThatGotOldAreNotShown(t *testing.T) {
	ext := useFakeDCValues(t, func(x *fakeDCExtension) {
		timeouts := dcValuesTestTimeouts
		timeouts.stale = 300 * time.Millisecond
		x.timeouts = &timeouts
	})
	probeDCExtension(t, ext)
	dcValuesOf(t, ext, "the values", anyDCValues)
	ext.set(func() { ext.values.silent["STAT_STARTS"] = -1 })
	eventually(t, "the end of old values", func() bool { return getDCExtensionState().Values == nil })
	if got := getDCExtensionState().Support; got != dcValuesSupportSupported {
		t.Errorf("support %q", got)
	}
}

func TestDCValuesLeaveTheLinkToPowerCommands(t *testing.T) {
	ext := useFakeDCValues(t, func(x *fakeDCExtension) {
		timeouts := dcValuesTestTimeouts
		timeouts.poll = time.Millisecond
		x.timeouts = &timeouts
		x.values.delay = 2 * time.Millisecond
	})
	probeDCExtension(t, ext)
	dcValuesOf(t, ext, "the values", anyDCValues)

	for i := range 40 {
		before := len(ext.received())
		if err := setDCPowerState(i%2 == 0); err != nil {
			t.Fatal(err)
		}
		commands := ext.received()[before:]
		at := slices.IndexFunc(commands, func(c string) bool { return strings.HasPrefix(c, "PWR_") })
		// One command can be under way, and one more can start between the
		// count and the power command; no further one may get in front.
		if at < 0 || at > 1 {
			t.Fatalf("a power command waited behind %d commands: %q", at, commands)
		}
	}
	ext.set(func() {
		if ext.values.overlaps != 0 {
			t.Errorf("%d commands came before the last one was answered", ext.values.overlaps)
		}
		if ext.values.powerOverlaps != 0 {
			t.Errorf("%d power commands came before the last command was answered", ext.values.powerOverlaps)
		}
	})
}

func TestDCValuesAreNotAskedDuringAnUpdate(t *testing.T) {
	gate := make(chan struct{})
	ext := useFakeDCValues(t, func(x *fakeDCExtension) {
		timeouts := dcValuesTestTimeouts
		timeouts.poll = time.Millisecond
		x.timeouts = &timeouts
		x.dataDelay = time.Millisecond
		x.applyGate = gate
	})
	probeDCExtension(t, ext)
	dcValuesOf(t, ext, "the values", anyDCValues)

	startDCFirmwareUpdate(t, dcFirmwareImage(8000))
	eventually(t, "the transfer", func() bool { return dcFirmwareState(t).Update.BytesSent > 0 })
	if err := rpcClearDCExtensionValues(); !errors.Is(err, errDCFirmwareRunning) {
		t.Errorf("clear during the transfer: %v", err)
	}
	eventually(t, "the install", func() bool { return ext.count("UPD_APPLY") == 1 })
	time.Sleep(20 * time.Millisecond)
	if err := rpcClearDCExtensionValues(); err == nil {
		t.Error("clear during the install was accepted")
	}
	close(gate)
	if update := waitDCFirmwareUpdate(t); update.Phase != dcFirmwarePhaseDone {
		t.Fatalf("update: %+v", update)
	}

	commands := ext.received()
	begin := slices.IndexFunc(commands, func(c string) bool { return strings.HasPrefix(c, "UPD_BEGIN") })
	apply := slices.Index(commands, "UPD_APPLY")
	for _, command := range commands[begin : apply+1] {
		if strings.HasPrefix(command, "STAT_") || command == "UPD_LAST" {
			t.Errorf("%s was sent during the update", command)
		}
	}
	ext.set(func() {
		if ext.values.overlaps != 0 {
			t.Errorf("%d commands came at a wrong time", ext.values.overlaps)
		}
	})
}

func TestDCValuesClear(t *testing.T) {
	ext := useFakeDCValues(t, func(x *fakeDCExtension) {
		x.values.span = "9000;12400;2150;5;1"
		x.values.silent["STAT_CLEAR"] = 1 // a lost line
	})
	if err := rpcClearDCExtensionValues(); err == nil {
		t.Error("cleared before anything is known about the extension")
	}
	probeDCExtension(t, ext)
	dcValuesOf(t, ext, "the values", anyDCValues)

	if err := rpcClearDCExtensionValues(); err != nil {
		t.Fatal(err)
	}
	v := getDCExtensionState().Values
	if v == nil || v.MinVoltage != nil || !isDC(v.Sags, 0) || !isDC(v.EnergyWh, 0) || !isDC(v.ColdStarts, 2) || len(v.RecentStarts) != 3 {
		t.Fatalf("values right after the clear: %+v", v)
	}
	if got := ext.count("STAT_CLEAR"); got != 2 {
		t.Errorf("STAT_CLEAR sent %d times", got)
	}

	// The count is lower than before the clear, and still a new sag.
	ext.set(func() { ext.values.span = "9000;12400;2150;1;0" })
	v = dcValuesOf(t, ext, "the new sag", func(v *DCExtensionValues) bool { return isDC(v.Sags, 1) })
	if !near(v.LastSagAt, time.Now()) {
		t.Errorf("time of the sag: %v", v.LastSagAt)
	}
}

func TestDCValuesClearNeedsTheExtension(t *testing.T) {
	useFakeExtensionPort(t)
	if err := rpcClearDCExtensionValues(); !errors.Is(err, errDCNotActive) {
		t.Errorf("clear without the extension: %v", err)
	}
	if state, err := rpcGetDCExtensionValues(); err != nil || state.Support != dcValuesSupportUnknown || state.Values != nil {
		t.Errorf("state without the extension: %+v, %v", state, err)
	}
}

func TestDCValuesMethodsNeedTheRolesOfThePowerControl(t *testing.T) {
	for method, like := range map[string]string{
		"getDCExtensionValues":   "getDCPowerState",
		"clearDCExtensionValues": "setDCPowerState",
	} {
		if got, want := rpcHandlers[method].role(), rpcHandlers[like].role(); got != want {
			t.Errorf("%s needs role %v, %s needs %v", method, got, like, want)
		}
	}
	if rpcHandlers["getDCExtensionValues"].role() != APIRoleView || rpcHandlers["clearDCExtensionValues"].role() != APIRoleControl {
		t.Error("reading needs the view role and clearing the control role")
	}
}

func TestDCValuesGetTheTimeOfTheKVM(t *testing.T) {
	ext := useFakeDCValues(t, func(x *fakeDCExtension) { x.values.span = "9000;12400;2150;5;0" })
	probeDCExtension(t, ext)
	v := dcValuesOf(t, ext, "the values", anyDCValues)
	if v.LastSagAt != nil {
		t.Errorf("sags from before the KVM looked have the time %v", v.LastSagAt)
	}

	ext.set(func() { ext.values.span = "9000;12400;2150;6;1" })
	v = dcValuesOf(t, ext, "a new sag", func(v *DCExtensionValues) bool { return isDC(v.Sags, 6) })
	if !near(v.LastSagAt, time.Now()) || !isDC(v.SagNow, true) {
		t.Errorf("new sag: at %v, now %v", v.LastSagAt, v.SagNow)
	}
	sagAt := *v.LastSagAt

	// The extension loses power twice: the first start is seen afterwards
	// only. The sags of its last minutes are lost with it.
	ext.set(func() {
		f := ext.values
		f.starts = append([]string{"5;power;1", "4;power;90"}, f.starts...)
		f.startsTotal, f.powerStarts, f.uptime = 5, 4, 2
		f.span = "9000;12400;2150;5;0"
	})
	v = dcValuesOf(t, ext, "the cold starts", func(v *DCExtensionValues) bool { return isDC(v.ColdStarts, 4) })
	if len(v.RecentStarts) != 5 || !near(v.RecentStarts[0].At, time.Now().Add(-2*time.Second)) || !near(v.RecentStarts[1].At, time.Now().Add(-2*time.Second)) {
		t.Errorf("new cold starts: %+v", v.RecentStarts)
	}
	if !near(v.RecentStarts[2].At, time.Now().Add(-100*time.Second)) || v.RecentStarts[4].At != nil {
		t.Errorf("older starts: %+v", v.RecentStarts)
	}
	if v.LastSagAt == nil || !v.LastSagAt.Equal(sagAt) {
		t.Errorf("a count that went back moved the time of the last sag to %v", v.LastSagAt)
	}
}

func TestDCValuesFollowThePowerOn(t *testing.T) {
	ext := useFakeDCValues(t, nil)
	probeDCExtension(t, ext)
	dcValuesOf(t, ext, "the values", anyDCValues)
	result := func(want string) func(*DCExtensionValues) bool {
		return func(v *DCExtensionValues) bool { return v.LastPowerOn != nil && v.LastPowerOn.Result == want }
	}

	ext.set(func() { ext.values.load = "on;waiting;-1;0" })
	v := dcValuesOf(t, ext, "the wait for the load", result("waiting"))
	if v.UnconfirmedPowerOnAt != nil {
		t.Error("a power-on that is still watched counts as not confirmed")
	}
	ext.set(func() { ext.values.load = "on;unconfirmed;12;7" })
	v = dcValuesOf(t, ext, "the outcome", result("unconfirmed"))
	if !isDC(v.LastPowerOn.Current, 0.012) || !near(v.LastPowerOn.At, time.Now().Add(-7*time.Second)) || v.UnconfirmedPowerOnAt == nil || !v.UnconfirmedPowerOnAt.Equal(*v.LastPowerOn.At) {
		t.Errorf("unconfirmed: %+v, %v", v.LastPowerOn, v.UnconfirmedPowerOnAt)
	}
	unconfirmed := *v.UnconfirmedPowerOnAt

	// The extension forgets the power-on with the next PWR_OFF, the KVM not.
	ext.set(func() { ext.values.load, ext.values.span = "off;confirmed;0;1", "1;2;3;0;0" })
	v = dcValuesOf(t, ext, "a round after the power-off", func(v *DCExtensionValues) bool { return isDC(v.MinVoltage, 0.001) })
	if !result("unconfirmed")(v) {
		t.Errorf("last power-on after a power-off: %+v", v.LastPowerOn)
	}

	ext.set(func() { ext.values.load = "on;confirmed;850;0" })
	v = dcValuesOf(t, ext, "the next power-on", result("confirmed"))
	if !near(v.LastPowerOn.At, time.Now()) || !v.UnconfirmedPowerOnAt.Equal(unconfirmed) {
		t.Errorf("confirmed: %+v, last unconfirmed %v", v.LastPowerOn, v.UnconfirmedPowerOnAt)
	}
}

func TestDCPowerOnThatWasCutShortIsUnknown(t *testing.T) {
	now := time.Now()
	d := dcValuesData{}
	d.followLoad(dcLoad{command: "on", result: "waiting", mA: -1}, now)
	d.followLoad(dcLoad{command: "off", result: "confirmed"}, now)
	if d.lastOn == nil || d.lastOn.result != "unknown" {
		t.Errorf("%+v", d.lastOn)
	}
	// The same command keeps its time, whatever the rounding of its age.
	d.followLoad(dcLoad{command: "on", result: "waiting", ago: 0}, now)
	at := d.lastOn.at
	d.followLoad(dcLoad{command: "on", result: "confirmed", ago: 3}, now.Add(3900*time.Millisecond))
	if !d.lastOn.at.Equal(at) {
		t.Errorf("the time of one command moved from %v to %v", at, d.lastOn.at)
	}
}

func TestDCStartsOfAnotherBoardAreNotMixed(t *testing.T) {
	now := time.Now()
	old := []dcStart{{n: 5, kind: "power", ran: 10, at: now.Add(-time.Hour)}, {n: 4, kind: "power", ran: 7}}
	for name, history := range map[string][]dcStart{
		"other entries":  {{n: 6, kind: "power", ran: 1}, {n: 5, kind: "jump", ran: 10}},
		"no common":      {{n: 40, kind: "power", ran: 1}, {n: 39, kind: "power", ran: 1}},
		"empty":          nil,
		"smaller number": {{n: 2, kind: "power", ran: 1}},
	} {
		stamped, same := stampDCStarts(old, history, now, 10)
		if same {
			t.Errorf("%s: taken for the same board", name)
		}
		for i, start := range stamped {
			if (i == 0) != start.at.Equal(now.Add(-10*time.Second)) || (i > 0 && !start.at.IsZero()) {
				t.Errorf("%s: start %d has the time %v", name, i, start.at)
			}
		}
	}
}

func TestDCWallTimeFollowsAClockThatIsSet(t *testing.T) {
	// time.Now() keeps a monotonic reading, so a moment noted before the
	// clock was set differs in wall time only. Without the reading both
	// times are plain, which is what a clock that was not touched gives.
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	if got := dcWallTime(now.Add(-time.Hour), now); got == nil || !got.Equal(now.Add(-time.Hour)) {
		t.Errorf("an hour ago: %v", got)
	}
	if dcWallTime(time.Time{}, now) != nil {
		t.Error("a moment that was never noted has a time")
	}
	unset := time.Date(1970, 1, 1, 0, 5, 0, 0, time.UTC)
	if got := dcWallTime(unset, unset.Add(time.Minute)); got != nil {
		t.Errorf("a clock that is not set gave %v", got)
	}
}

func TestDCVersionOfADevelopmentBuildIsKept(t *testing.T) {
	const release, dev = "0.4.0", "0.4.0-dev202612250350"
	for _, versions := range [][2]string{{release, dev}, {dev, release}, {dev, dev}, {dev, "0.4.0-dev202612260100"}} {
		t.Run(versions[0]+" to "+versions[1], func(t *testing.T) {
			ext := useFakeDCValues(t, func(x *fakeDCExtension) { x.version, x.newVersion = versions[0], versions[1] })
			if state := probeDCExtension(t, ext); state.Version != versions[0] {
				t.Fatalf("version %q", state.Version)
			}
			startDCFirmwareUpdate(t, dcFirmwareImage(1000))
			update := waitDCFirmwareUpdate(t)
			if update.Phase != dcFirmwarePhaseDone || update.OldVersion != versions[0] || update.NewVersion != versions[1] {
				t.Fatalf("update: %+v", update)
			}
		})
	}
	// The longest one the extension sends.
	long := "0.4.0-dev202612250350-012345678"
	if version, ok := parseDCVersionLine("EXTVER;jetkvm-dc;" + long); !ok || len(long) != 31 || version != long {
		t.Errorf("version of %d characters: %q, %v", len(long), version, ok)
	}
}

// Whatever a .upd file says about its version at 0x1c or 0x30 does not decide
// whether the KVM takes it: both forms, and a file without one, are sent as
// they are.
func TestDCFirmwareFileIsTakenWithEveryFormOfVersion(t *testing.T) {
	for name, fields := range map[string][2]string{
		"release":     {"0.4.0", "0.4.0"},
		"development": {"0.4.0-dev", "0.4.0-dev202612250350"},
		"older":       {"0.3.0", strings.Repeat("\xff", 32)},
	} {
		payload := dcFirmwareImage(1000)[dcFirmwareHeaderSize:]
		clear(payload[0x0c:0x40])
		copy(payload[0x1c-dcFirmwareHeaderSize:], fields[0])
		copy(payload[0x30-dcFirmwareHeaderSize:], fields[1])
		if err := checkDCFirmwareImage(dcFirmwareFile(payload)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestDCValuesReachMQTT(t *testing.T) {
	useConfig(t, &Config{ActiveExtension: "dc-power", MqttConfig: &MQTTConfig{Enabled: true, EnableHADiscovery: true}})
	client := &retainingClient{connected: true, retained: map[string]string{}}
	m := &MQTTManager{client: client, deviceID: "dev", baseTopic: "jetkvm"}
	m.connected.Store(true)
	data := dcValuesData{readAt: time.Now(), span: dcRange{11800, 12400, -1, 2, 0}, mWh: 1500, energySeconds: 60, installHow: "jump"}
	supported := DCExtensionState{Support: dcValuesSupportSupported, Values: data.export(dcValuesInfo{}, time.Now())}
	entities := func() (n int) {
		for topic, payload := range client.retained {
			if strings.HasPrefix(topic, "homeassistant/") && strings.Contains(payload, "jetkvm/dc/values") {
				n++
			}
		}
		return n
	}

	m.followDCValues(supported, nil)
	var got DCExtensionValues
	if err := json.Unmarshal([]byte(client.retained["jetkvm/dc/values"]), &got); err != nil || !reflect.DeepEqual(&got, supported.Values) {
		t.Fatalf("published %q, %v", client.retained["jetkvm/dc/values"], err)
	}
	if n := entities(); n != len(dcValuesEntities()) {
		t.Fatalf("%d discovery entries", n)
	}

	// Silence is no reason to take the entries away.
	m.followDCValues(DCExtensionState{Support: dcValuesSupportUnknown}, nil)
	if entities() == 0 || client.retained["jetkvm/dc/values"] == "" {
		t.Fatal("entries removed while nothing is known")
	}
	m.followDCValues(DCExtensionState{Support: dcValuesSupportUnsupported}, nil)
	if n := entities(); n != 0 || client.retained["jetkvm/dc/values"] != "" {
		t.Fatalf("%d entries left for a firmware without values", n)
	}

	stopped := make(chan struct{})
	close(stopped)
	m.followDCValues(DCExtensionState{Support: dcValuesSupportSupported}, stopped)
	if n := entities(); n != 0 {
		t.Fatalf("%d entries published after the extension was unloaded", n)
	}
	m.followDCValues(supported, nil)
	m.followDCValues(DCExtensionState{Support: dcValuesSupportUnsupported}, nil)
	m.followDCValues(supported, nil)
	m.removeDCDiscovery()
	if n := entities(); n != 0 {
		t.Fatalf("%d entries left after the extension was unloaded", n)
	}
}

func TestDCValuesReachPrometheus(t *testing.T) {
	gather := func(state DCExtensionState) map[string]float64 {
		t.Helper()
		registry := prometheus.NewPedanticRegistry()
		registry.MustRegister(dcValuesCollector{read: func() DCExtensionState { return state }})
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]float64{}
		for _, family := range families {
			metric := family.GetMetric()[0]
			got[family.GetName()] = metric.GetGauge().GetValue() + metric.GetCounter().GetValue()
		}
		return got
	}
	if got := gather(DCExtensionState{Support: dcValuesSupportUnsupported}); len(got) != 0 {
		t.Errorf("metrics of a firmware without values: %v", got)
	}
	data := dcValuesData{
		span: dcRange{11800, 12400, -1, 2, 1}, mWh: 1500, starts: 9, powerStarts: 4, installHow: "jump",
		lastOn: &dcPowerOn{result: "unconfirmed", mA: 3, at: time.Now()},
	}
	got := gather(DCExtensionState{Support: dcValuesSupportSupported, Values: data.export(dcValuesInfo{}, time.Now())})
	want := map[string]float64{
		"jetkvm_dc_voltage_min_volts": 11.8, "jetkvm_dc_voltage_max_volts": 12.4,
		"jetkvm_dc_voltage_sags_total": 2, "jetkvm_dc_voltage_sag": 1, "jetkvm_dc_energy_watt_hours_total": 1.5,
		"jetkvm_dc_extension_starts_total": 9, "jetkvm_dc_extension_cold_starts_total": 4,
		"jetkvm_dc_last_power_on_confirmed": 0, "jetkvm_dc_extension_last_install_info": 1,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("metrics\n%v, want\n%v", got, want)
	}
}

func TestDCValuesInWords(t *testing.T) {
	if got := dcValuesText(DCExtensionState{Support: dcValuesSupportUnsupported}); got != "" {
		t.Errorf("without values: %q", got)
	}
	data := dcValuesData{span: dcRange{11800, 12400, 15999, 2, 0}, mWh: 1500, powerStarts: -1}
	got := dcValuesText(DCExtensionState{Values: data.export(dcValuesInfo{}, time.Now())})
	want := " Energy: 1.500 Wh. Lowest voltage: 11.80 V. Highest voltage: 12.40 V. Highest current: 16.00 A or more. Voltage sags: 2."
	if got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

func TestDCValuesAreNotPublishedAfterTheExtensionIsUnloaded(t *testing.T) {
	var mu sync.Mutex
	published, unloaded, late := 0, false, 0
	original := publishDCValues
	publishDCValues = func(DCExtensionState, <-chan struct{}) {
		mu.Lock()
		defer mu.Unlock()
		published++
		if unloaded {
			late++
		}
	}
	defer func() { publishDCValues = original }()

	ext := useFakeDCValues(t, nil)
	probeDCExtension(t, ext)
	eventually(t, "published values", func() bool { mu.Lock(); defer mu.Unlock(); return published > 1 })
	if err := extPort.activate(""); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	unloaded = true
	mu.Unlock()
	time.Sleep(3 * dcValuesTestTimeouts.poll)
	mu.Lock()
	defer mu.Unlock()
	if late != 0 {
		t.Errorf("%d states published after the extension was unloaded", late)
	}
	if n := ext.closedWrites.Load(); n != 0 {
		t.Errorf("%d writes to the closed port", n)
	}
}
