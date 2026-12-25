package kvm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A pairing adds its CA to the ones the device has and removes none, whatever part of the
// file the cloud sends.
func TestCloudPairingAddsItsCAToTheFile(t *testing.T) {
	first, second := newTestCert(t, "first CA", true, nil), newTestCert(t, "second CA", true, nil)
	note := "# written by hand\n"
	for name, c := range map[string]struct {
		file string // CLOUD stands for the CA of the cloud
		sent string
		want string
	}{
		"no file":               {"", "CLOUD", "CLOUD"},
		"another CA":            {note + string(first.pem), "CLOUD", note + string(first.pem) + "CLOUD"},
		"no line end":           {strings.TrimSpace(string(first.pem)), "CLOUD", string(first.pem) + "CLOUD"},
		"has it already":        {string(first.pem) + "CLOUD", "CLOUD", string(first.pem) + "CLOUD"},
		"has one of two":        {note + "CLOUD" + string(first.pem), "CLOUD" + string(second.pem), note + "CLOUD" + string(first.pem) + string(second.pem)},
		"junk before the certs": {"-----BEGIN NOTHING\n" + string(first.pem), "CLOUD", "-----BEGIN NOTHING\n" + string(first.pem) + "CLOUD"},
	} {
		t.Run(name, func(t *testing.T) {
			h := setupPairingTest(t, "noPassword")
			fill := func(text string) string { return strings.ReplaceAll(text, "CLOUD", string(h.ca.pem)) }
			if c.file != "" {
				if err := os.WriteFile(extraCAPath, []byte(fill(c.file)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			h.expectPaired(h.complete(with(h.startProof(), map[string]any{"extraCaPem": fill(c.sent)})))
			if data, _ := os.ReadFile(extraCAPath); string(data) != fill(c.want) {
				t.Fatalf("the extra CA file is\n%s\nwant\n%s", data, fill(c.want))
			}
		})
	}
}

func TestCloudPairingRefusesACAThatDoesNotFitTheFile(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	full := string(newTestCert(t, "old CA", true, nil).pem) + strings.Repeat("#", extraCAMaxBytes-1500)
	if err := os.WriteFile(extraCAPath, []byte(full), 0o600); err != nil {
		t.Fatal(err)
	}
	two := string(h.ca.pem) + string(newTestCert(t, "one", true, nil).pem) + string(newTestCert(t, "more", true, nil).pem)
	h.expectUntouched(func() {
		expectRefusal(t, h.complete(with(h.startProof(), map[string]any{"extraCaPem": two})), 400, "invalid_ca")
	})
	if len(h.cloud.starts) != 0 {
		t.Fatal("the cloud was asked")
	}
}

// failFlushes makes the flushes of a directory fail for which fail says so.
func failFlushes(t *testing.T, fail func(dir string) bool) {
	t.Helper()
	previous := extraCASyncDir
	extraCASyncDir = func(dir string) error {
		if fail(dir) {
			return errors.New("no flush")
		}
		return previous(dir)
	}
	t.Cleanup(func() { extraCASyncDir = previous })
}

// A config that storage may not have is not saved. The caller is told so, the old state is
// back, and what is needed to undo the CA stays until storage has the old config.
func TestCloudPairingFailsWhenTheConfigIsNotFlushed(t *testing.T) {
	for name, c := range map[string]struct {
		failures   int
		wantRecord bool
	}{
		"once":   {1, false},
		"always": {1000, true},
	} {
		t.Run(name, func(t *testing.T) {
			h := setupPairingTest(t, "")
			old := string(newTestCert(t, "old CA", true, nil).pem)
			if err := os.WriteFile(extraCAPath, []byte(old), 0o600); err != nil {
				t.Fatal(err)
			}
			proof := h.startProof()
			before, _ := os.ReadFile(configPath)
			left := c.failures
			failFlushes(t, func(dir string) bool {
				if dir != filepath.Dir(configPath) || left == 0 {
					return false
				}
				left--
				return true
			})
			expectRefusal(t, h.complete(proof), 500, "save_failed")
			if after, _ := os.ReadFile(configPath); string(after) != string(before) || config.CloudURL != pairingOldAPI || config.LocalAuthMode != "" {
				t.Fatalf("the config is not the old one: %s", after)
			}
			if _, err := os.Stat(cloudPairingUndoPath()); (err == nil) != c.wantRecord {
				t.Fatalf("the record: %v", err)
			}

			// The next start of the app has storage that works, and the old config.
			left = 0
			recoverCloudPairing()
			if data, _ := os.ReadFile(extraCAPath); string(data) != old {
				t.Fatalf("the extra CA file is %s", data)
			}
			if _, err := os.Stat(cloudPairingUndoPath()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the record is still there: %v", err)
			}
			h.expectPaired(h.complete(proof))
		})
	}
}

// The record that comes back with a power loss after the pairing got through, when the
// config has changed since: the CA of the pairing stays.
func TestCloudPairingRecordOfAFinishedPairingIsDropped(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	old, _ := os.ReadFile(configPath)
	h.expectPaired(h.complete(h.startProof()))
	config.CloudToken = "issued later"
	if err := SaveConfig(); err != nil {
		t.Fatal(err)
	}
	record, _ := json.Marshal(cloudPairingUndo{PreviousConfigSHA256: hashConfigFile(old)})
	if err := os.WriteFile(cloudPairingUndoPath(), record, 0o600); err != nil {
		t.Fatal(err)
	}
	recoverCloudPairing()
	if data, _ := os.ReadFile(extraCAPath); string(data) != string(h.ca.pem) || len(deviceFiles(t)) != 2 {
		t.Fatalf("the files are %v", deviceFiles(t))
	}
}

func (h *pairingTest) completeFor(ctx context.Context, fields map[string]any) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/cloud/pairing/complete", strings.NewReader(h.body(fields))).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

// The cloud has answered and the pairing is about to save when the caller hangs up.
func TestCloudPairingCallerGoneBeforeTheSave(t *testing.T) {
	h := setupPairingTest(t, "")
	proof := h.startProof()
	ctx, hangUp := context.WithCancel(context.Background())
	defer hangUp()
	h.expectUntouched(func() {
		extraCAMu.Lock() // the save waits for this
		answer := make(chan *httptest.ResponseRecorder, 1)
		go func() { answer <- h.completeFor(ctx, proof) }()
		h.waitForStart()
		deadline := time.Now().Add(5 * time.Second)
		for localAccessMu.TryLock() {
			localAccessMu.Unlock()
			if time.Now().After(deadline) {
				extraCAMu.Unlock()
				t.Fatal("the save did not begin")
			}
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		hangUp()
		extraCAMu.Unlock()
		expectRefusal(t, <-answer, 403, "cancelled")
	})
	cloudEnrollment.withdrawals.Wait()
	if cloudEnrollment.busy() || len(h.cloud.cancelRequests()) != 1 {
		t.Fatal("the enrollment was not withdrawn")
	}
}

// The caller hangs up after the first write: the device is paired, all of it.
func TestCloudPairingCallerGoneDuringTheSave(t *testing.T) {
	h := setupPairingTest(t, "")
	proof := h.startProof()
	ctx, hangUp := context.WithCancel(context.Background())
	defer hangUp()
	failFlushes(t, func(string) bool { hangUp(); return false })
	h.expectPaired(h.completeFor(ctx, proof))
	if data, _ := os.ReadFile(extraCAPath); string(data) != string(h.ca.pem) || config.LocalAuthMode != "noPassword" || len(deviceFiles(t)) != 2 {
		t.Fatalf("mode %q, files %v", config.LocalAuthMode, deviceFiles(t))
	}
	// The enrollment does not end with the caller either.
	waitForPoll(t, h.cloud)
}

// Without a CA the pairing has nothing to do with the extra CA file, whatever is there.
func TestCloudPairingWithoutACAIgnoresTheFile(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	if err := os.Symlink("elsewhere", extraCAPath); err != nil {
		t.Fatal(err)
	}
	pairedCloudTransport.Store(transportWithRoots(certPool(h.ca.cert)))
	h.expectPaired(h.complete(with(h.startProof(), map[string]any{"extraCaPem": nil})))
	if target, err := os.Readlink(extraCAPath); err != nil || target != "elsewhere" {
		t.Fatalf("the file is %q, %v", target, err)
	}
}
