package kvm

import (
	"encoding/csv"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/jetkvm/kvm/internal/dchistory"
)

const (
	dcHistoryPath = "/userdata/jetkvm/dc_history.v1"

	// An answer through the web UI's data channel must fit in one message of
	// 64 KB, so it has fewer rows than one over HTTP.
	dcHistoryRPCRows  = 300
	dcHistoryHTTPRows = 5000
)

// dcHistory is nil until initDCHistory has run.
var dcHistory atomic.Pointer[dchistory.Recorder]

func initDCHistory() {
	recorder := dchistory.New(dchistory.Options{
		Path:     dcHistoryPath,
		Clock:    dchistory.SystemClock(),
		Earliest: earliestClock(builtTimestamp),
		Synced:   func() bool { return timeSync != nil && timeSync.IsSyncSuccess() },
		Logger:   serialLogger,
	})
	dcHistory.Store(recorder)
	go recorder.Run(nil)
}

// earliestClock is the time before which the clock cannot be set: that of the
// build.
func earliestClock(built string) time.Time {
	earliest := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)
	if seconds, err := strconv.ParseInt(built, 10, 64); err == nil && seconds > earliest.Unix() {
		return time.Unix(seconds, 0)
	}
	return earliest
}

func closeDCHistory() {
	if recorder := dcHistory.Load(); recorder != nil {
		recorder.Close()
	}
}

// discardDCHistory deletes the history and ends the recording, so that nothing
// from before a factory reset is written after it.
func discardDCHistory() error {
	if recorder := dcHistory.Swap(nil); recorder != nil {
		return recorder.Discard()
	}
	return nil
}

// recordDCHistory runs on the serial reader, for each reading.
func recordDCHistory(on bool, restoreState int, milliVolts, milliAmps, milliWatts float64) {
	if recorder := dcHistory.Load(); recorder != nil {
		recorder.Record(dchistory.Reading{
			On: on, RestoreState: restoreState,
			MilliVolts: milliVolts, MilliAmps: milliAmps, MilliWatts: milliWatts,
		})
	}
}

// DCPowerHistory is a page of the history of the DC power extension.
type DCPowerHistory struct {
	// Active tells if the DC power extension is the active one. If not, the
	// page has no rows.
	Active bool `json:"active"`
	dchistory.Page
}

func queryDCHistory(query dchistory.Query) (*DCPowerHistory, error) {
	recorder := dcHistory.Load()
	if recorder == nil || !extPort.active("dc-power") {
		return &DCPowerHistory{Page: dchistory.Page{
			Resolution: query.Resolution, Rows: []dchistory.Row{}, Cursor: query.Cursor,
		}}, nil
	}
	page, err := recorder.Query(query)
	if err != nil {
		return nil, err
	}
	return &DCPowerHistory{Active: true, Page: *page}, nil
}

func rpcGetDCPowerHistory(since int64, resolution string, limit int, cursor string) (*DCPowerHistory, error) {
	return queryDCHistory(dchistory.Query{
		Since: since, Resolution: resolution, Limit: limit, Cursor: cursor, MaxRows: dcHistoryRPCRows,
	})
}

func handleAPIDCPowerHistory(c *gin.Context) {
	token, apiErr := authenticateAPIToken(c.GetHeader("Authorization"))
	if apiErr == nil {
		apiErr = apiRoleError(token, "getDCPowerHistory", rpcHandlers["getDCPowerHistory"].role())
	}
	if apiErr != nil {
		writeAPIError(c, nil, apiErr)
		return
	}
	badRequest := func(message string) {
		writeAPIError(c, nil, &apiError{Status: http.StatusBadRequest, Code: -32602, Message: message})
	}

	query := dchistory.Query{Resolution: c.Query("resolution"), Cursor: c.Query("cursor"), MaxRows: dcHistoryHTTPRows}
	var err error
	if raw := c.Query("since"); raw != "" {
		if query.Since, err = strconv.ParseInt(raw, 10, 64); err != nil {
			badRequest("since must be a Unix time in milliseconds")
			return
		}
	}
	if raw := c.Query("limit"); raw != "" {
		if query.Limit, err = strconv.Atoi(raw); err != nil {
			badRequest("limit must be a number")
			return
		}
	}
	format := c.DefaultQuery("format", "json")
	if format != "json" && format != "csv" {
		badRequest("format must be json or csv")
		return
	}

	history, err := queryDCHistory(query)
	if errors.Is(err, dchistory.ErrBadQuery) {
		badRequest(err.Error())
		return
	}
	if err != nil {
		apiLogger.Warn().Err(err).Str("token", token.Name).Msg("DC power history failed")
		writeAPIError(c, nil, &apiError{Status: http.StatusServiceUnavailable, Code: -32603, Message: err.Error()})
		return
	}
	c.Header("Cache-Control", "no-store")
	if format == "csv" {
		writeDCHistoryCSV(c, history)
		return
	}
	c.JSON(http.StatusOK, history)
}

func writeDCHistoryCSV(c *gin.Context, history *DCPowerHistory) {
	c.Header("X-History-Active", strconv.FormatBool(history.Active))
	c.Header("X-History-Clock-Set", strconv.FormatBool(history.ClockSet))
	c.Header("X-History-Resolution", history.Resolution)
	c.Header("X-History-From", strconv.FormatInt(history.From, 10))
	c.Header("X-History-To", strconv.FormatInt(history.To, 10))
	c.Header("X-History-More", strconv.FormatBool(history.More))
	c.Header("X-History-Missed", strconv.FormatBool(history.Missed))
	c.Header("X-History-Cursor", history.Cursor)
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Status(http.StatusOK)

	// A write only fails when the client has gone.
	out := csv.NewWriter(c.Writer)
	_ = out.Write([]string{
		"time", "readings", "isOn", "changed",
		"mV_min", "mV_avg", "mV_max", "mA_min", "mA_avg", "mA_max", "mW_min", "mW_avg", "mW_max",
		"restoreState",
	})
	for _, row := range history.Rows {
		line := []string{
			strconv.FormatInt(row.Time, 10), strconv.Itoa(row.Readings),
			strconv.FormatBool(row.On), strconv.FormatBool(row.Changed),
		}
		for _, values := range []dchistory.Values{row.MilliVolts, row.MilliAmps, row.MilliWatts} {
			for _, v := range values {
				line = append(line, strconv.Itoa(int(v)))
			}
		}
		restore := ""
		if row.RestoreState != nil {
			restore = strconv.Itoa(int(*row.RestoreState))
		}
		_ = out.Write(append(line, restore))
	}
	out.Flush()
}
