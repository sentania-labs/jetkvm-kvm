package kvm

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/dchistory"
)

var dcHistoryTestStart = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).UnixMilli()

// dcHistoryTestPath is the file of the last history that a test made.
var dcHistoryTestPath string

// useDCHistory gives the KVM an empty history. Its clock stands still until
// the test moves it, in milliseconds.
func useDCHistory(t *testing.T) (*dchistory.Recorder, *atomic.Int64) {
	t.Helper()
	var elapsed atomic.Int64
	dcHistoryTestPath = filepath.Join(t.TempDir(), "history")
	recorder := dchistory.New(dchistory.Options{
		Path:   dcHistoryTestPath,
		Clock:  func() (int64, int64) { return dcHistoryTestStart + elapsed.Load(), elapsed.Load() },
		Synced: func() bool { return true },
		Logger: serialLogger,
	})
	previous := dcHistory.Swap(recorder)
	t.Cleanup(func() {
		dcHistory.Store(previous)
		recorder.Close()
	})
	return recorder, &elapsed
}

func recentDCHistory(t *testing.T, cursor string) *DCPowerHistory {
	t.Helper()
	history, err := rpcGetDCPowerHistory(0, "", 0, cursor)
	if cursor == "" {
		history, err = rpcGetDCPowerHistory(0, dchistory.ResolutionSecond, 0, "")
	}
	if err != nil {
		t.Fatal(err)
	}
	return history
}

func TestDCHistoryRecordsTheExtension(t *testing.T) {
	_, elapsed := useDCHistory(t)

	if history := recentDCHistory(t, ""); history.Active || len(history.Rows) != 0 {
		t.Fatalf("without the extension: %+v", history)
	}

	ext := useFakeDCExtension(t, func(x *fakeDCExtension) { x.updatable, x.answersVersion = false, false })
	ext.reading("1;19420.40;1094.73;21279.60;1")
	eventually(t, "the first reading", func() bool { return len(recentDCHistory(t, "").Rows) == 1 })
	elapsed.Add(1000)
	ext.reading("0;19430;0;0")
	eventually(t, "the second reading", func() bool { return len(recentDCHistory(t, "").Rows) == 2 })

	history := recentDCHistory(t, "")
	got, err := json.Marshal(history.Rows)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`[{"time":%d,"readings":1,"isOn":true,"changed":false,"mV":[19420,19420,19420],"mA":[1095,1095,1095],"mW":[21280,21280,21280],"restoreState":1},`+
		`{"time":%d,"readings":1,"isOn":false,"changed":false,"mV":[19430,19430,19430],"mA":[0,0,0],"mW":[0,0,0],"restoreState":-1}]`,
		dcHistoryTestStart, dcHistoryTestStart+1000)
	if string(got) != want || !history.Active {
		t.Fatalf("got  %s\nwant %s", got, want)
	}

	// Another extension: no rows, but the client keeps its place.
	if err := extPort.activate(""); err != nil {
		t.Fatal(err)
	}
	inactive := recentDCHistory(t, history.Cursor)
	if inactive.Active || len(inactive.Rows) != 0 || inactive.Cursor != history.Cursor {
		t.Fatalf("with the extension inactive: %+v", inactive)
	}
}

func (at *apiAccessTest) dcHistory(token, query string) *httptest.ResponseRecorder {
	at.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/dc-power/history?"+query, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	at.router.ServeHTTP(rec, req)
	return rec
}

func TestDCHistoryOverHTTP(t *testing.T) {
	at := setupAPIAccessTest(t)
	recorder, elapsed := useDCHistory(t)
	useFakeDCExtension(t, func(x *fakeDCExtension) { x.updatable, x.answersVersion = false, false })
	for i := range 1000 {
		recorder.Record(dchistory.Reading{On: true, RestoreState: 1, MilliVolts: 20000, MilliAmps: 5000, MilliWatts: float64(100_000 + i)})
		elapsed.Add(1000)
	}
	recorder.Flush()
	view := at.token("view", 0)

	var history DCPowerHistory
	rec := at.dcHistory(view, "resolution=10s&limit=60")
	if err := json.Unmarshal(rec.Body.Bytes(), &history); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("%d %v: %s", rec.Code, err, rec.Body)
	}
	if len(history.Rows) != 60 || !history.More || !history.Active || !history.ClockSet ||
		history.From != dcHistoryTestStart || history.To != dcHistoryTestStart+600_000 {
		t.Fatalf("wrong page: %d rows, %+v", len(history.Rows), history)
	}

	rec = at.dcHistory(view, "format=csv&cursor="+history.Cursor)
	lines, err := csv.NewReader(rec.Body).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 41 || rec.Header().Get("X-History-More") != "false" || rec.Header().Get("X-History-Cursor") == "" {
		t.Fatalf("%d lines, headers %v", len(lines), rec.Header())
	}
	wantLine := fmt.Sprintf("%d,10,true,false,20000,20000,20000,5000,5000,5000,100600,100605,100609,", dcHistoryTestStart+600_000)
	if got := strings.Join(lines[1], ","); got != wantLine {
		t.Fatalf("got  %s\nwant %s", got, wantLine)
	}

	for _, query := range []string{"since=yesterday", "since=-1", "limit=x", "limit=-1", "resolution=1m", "cursor=x", "format=xml"} {
		if rec := at.dcHistory(view, query); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d", query, rec.Code)
		}
	}
	if rec := at.dcHistory(view, "resolution=1s&limit=100000"); strings.Count(rec.Body.String(), `"time"`) != 1000 {
		t.Error("the readings are not all in one answer")
	}
}

// An answer to the web UI is one message, which may not be larger than 64 KB.
func TestDCHistoryAnswerFitsTheDataChannel(t *testing.T) {
	recorder, elapsed := useDCHistory(t)
	useFakeDCExtension(t, func(x *fakeDCExtension) { x.updatable, x.answersVersion = false, false })
	for range 1000 {
		recorder.Record(dchistory.Reading{RestoreState: -1, MilliVolts: 20000, MilliAmps: -5000, MilliWatts: -100_000})
		elapsed.Add(1000)
	}
	history := recentDCHistory(t, "")
	raw, err := json.Marshal(JSONRPCResponse{JSONRPC: "2.0", Result: history, ID: "00000000-0000-0000-0000-000000000000"})
	if err != nil {
		t.Fatal(err)
	}
	if len(history.Rows) != dcHistoryRPCRows || !history.More || len(raw) > 65535 {
		t.Fatalf("%d rows in %d bytes, more %v", len(history.Rows), len(raw), history.More)
	}
}

func TestDCHistoryNeedsTheRoleOfTheReadings(t *testing.T) {
	at := setupAPIAccessTest(t)
	if history, state := rpcHandlers["getDCPowerHistory"].role(), rpcHandlers["getDCPowerState"].role(); history != state || history != APIRoleView {
		t.Fatalf("the history needs %s, the readings %s", history, state)
	}
	if rec := at.dcHistory("", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a token: status %d", rec.Code)
	}
	view := at.token("view", 0)
	if rec := at.dcHistory(view, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"active":false`) {
		t.Errorf("view token: status %d, %s", rec.Code, rec.Body)
	}
	if response := at.call("Bearer "+view, "getDCPowerHistory"); response.status != http.StatusOK || response.Error.Code != 0 {
		t.Errorf("view token over RPC: %+v", response)
	}

	// The route has no rule of its own: it follows the method.
	handler := rpcHandlers["getDCPowerHistory"]
	handler.Role = APIRoleControl
	rpcHandlers["getDCPowerHistory"] = handler
	if rec := at.dcHistory(view, ""); rec.Code != http.StatusForbidden {
		t.Errorf("a role that is too low: status %d", rec.Code)
	}
	config.APIAccess.Enabled = false
	if rec := at.dcHistory(view, ""); rec.Code != http.StatusForbidden {
		t.Errorf("API access off: status %d", rec.Code)
	}
}

func TestEarliestClock(t *testing.T) {
	fallback := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	for built, want := range map[string]int64{"": fallback, "x": fallback, "5": fallback, "1780000000": 1780000000} {
		if got := earliestClock(built).Unix(); got != want {
			t.Errorf("built %q: %d, want %d", built, got, want)
		}
	}
}

// Nothing from before a factory reset may come back in the seconds until the
// reboot, by a query or by the recorder.
func TestFactoryResetEndsTheDCHistory(t *testing.T) {
	previous := factoryResetPaths
	t.Cleanup(func() { factoryResetPaths = previous })

	for _, flushed := range []bool{false, true} {
		recorder, elapsed := useDCHistory(t)
		useFakeDCExtension(t, func(x *fakeDCExtension) { x.updatable, x.answersVersion = false, false })
		path := dcHistoryTestPath
		factoryResetPaths = []string{path}
		for range 10 {
			recordDCHistory(true, 1, 20000, 5000, 100_000)
			elapsed.Add(1000)
		}
		if flushed {
			recorder.Flush()
		}
		if errs := removeUserData(); len(errs) > 0 {
			t.Fatal(errs)
		}
		recordDCHistory(true, 1, 20000, 5000, 100_000)
		history, err := rpcGetDCPowerHistory(0, dchistory.ResolutionBucket, 0, "")
		if err != nil || len(history.Rows) != 0 {
			t.Fatalf("after the reset: %v, %+v", err, history)
		}
		// A query and a tick that began before the reset.
		_, _ = recorder.Query(dchistory.Query{Resolution: dchistory.ResolutionBucket, MaxRows: 1})
		recorder.Close()
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the file is there after the reset (flushed before: %v): %v", flushed, err)
		}
	}
}
