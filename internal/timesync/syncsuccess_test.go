package timesync

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/jetkvm/kvm/internal/network/types"
)

// Others ask for the result while the loop writes it; the race detector sees
// it when that is not synchronized.
func TestSyncSuccessIsReadWhileTheLoopRuns(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Date", time.Now().UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	nop := zerolog.Nop()
	ts := NewTimeSync(&TimeSyncOptions{
		Logger: &nop,
		NetworkConfig: &types.NetworkConfig{
			TimeSyncOrdering: []string{"http_user_provided"},
			TimeSyncHTTPUrls: []string{server.URL},
		},
		PreCheckFunc: func() (bool, error) { return true, nil },
	})
	ts.setClock = func(time.Time) error { return nil }
	ts.timer = time.NewTimer(0)
	ts.Start()

	deadline := time.Now().Add(10 * time.Second)
	for !ts.IsSyncSuccess() {
		if time.Now().After(deadline) {
			t.Fatal("no time sync")
		}
		time.Sleep(time.Millisecond)
	}
}
