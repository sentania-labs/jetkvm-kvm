package kvm

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/native"
	"github.com/rs/zerolog"
)

func (f *fakeEnrollmentCloud) cancelRequests() []fakeEnrollmentCancel {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeEnrollmentCancel(nil), f.cancels...)
}

// expectWithdrawalsEnded fails when a withdrawal is still on its way.
func expectWithdrawalsEnded(t *testing.T) {
	t.Helper()
	ended := make(chan struct{})
	go func() {
		cloudEnrollment.withdrawals.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the withdrawal did not end")
	}
}

// waitForWithdrawal waits until the cloud has got a withdrawal. The request may still be open.
func waitForWithdrawal(t *testing.T, f *fakeEnrollmentCloud) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(f.cancelRequests()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the cloud got no withdrawal")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// expectOneWithdrawal fails unless the cloud got exactly one withdrawal, for the enrollment
// that the device started.
func expectOneWithdrawal(t *testing.T, f *fakeEnrollmentCloud) {
	t.Helper()
	expectWithdrawalsEnded(t)
	cancels := f.cancelRequests()
	if len(cancels) != 1 {
		t.Fatalf("the cloud got %d withdrawals, want 1", len(cancels))
	}
	got := cancels[0]
	if got.method != http.MethodPost || got.contentType != "application/json" {
		t.Fatalf("the withdrawal was a %s of %q", got.method, got.contentType)
	}
	if len(got.body) != 2 || got.body["deviceId"] != GetDeviceID() {
		t.Fatalf("the withdrawal has fields %d and device %q", len(got.body), got.body["deviceId"])
	}
	f.mu.Lock()
	wantHash := f.starts[0]["secretHash"]
	f.mu.Unlock()
	hash := sha256.Sum256([]byte(got.body["secret"]))
	if hex.EncodeToString(hash[:]) != wantHash {
		t.Fatal("the withdrawal does not carry the secret of the enrollment")
	}
}

func expectNoWithdrawal(t *testing.T, f *fakeEnrollmentCloud) {
	t.Helper()
	expectWithdrawalsEnded(t)
	if got := len(f.cancelRequests()); got != 0 {
		t.Fatalf("the cloud got %d withdrawals, want none", got)
	}
}

func TestCloudEnrollmentWithdrawnOnEveryRetirePath(t *testing.T) {
	var otherRequests atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherRequests.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(other.Close)

	paths := map[string]func(t *testing.T){
		"cancel": func(t *testing.T) {
			if err := rpcCancelCloudEnrollment(); err != nil {
				t.Fatal(err)
			}
		},
		"cloud URL change": func(t *testing.T) {
			if err := rpcSetCloudUrl(other.URL, "https://app.example.test"); err != nil {
				t.Fatal(err)
			}
		},
		"browser adoption": func(t *testing.T) {
			if err := adoptCloudRegistration("browser-token", "client:browser", "https://issuer.example"); err != nil {
				t.Fatal(err)
			}
		},
		"deregistration": func(t *testing.T) {
			if err := rpcDeregisterDevice(); err == nil {
				t.Fatal("deregistering without a token succeeded")
			}
		},
		"factory reset": func(t *testing.T) {
			beginConfigDiscard()()
		},
		"configuration reset": func(t *testing.T) {
			if err := resetConfig(); err != nil {
				t.Fatal(err)
			}
		},
		"reboot": func(t *testing.T) {
			previousNative, previousCommand := nativeInstance, rebootCommand
			t.Cleanup(func() { nativeInstance, rebootCommand = previousNative, previousCommand })
			nativeInstance = &native.EmptyNativeInterface{}
			rebootCommand = func(...string) error { return errors.New("this test does not reboot") }
			if err := hwReboot(true, nil, 0); err == nil {
				t.Fatal("the test rebooted the machine")
			}
		},
	}
	for name, retire := range paths {
		t.Run(name, func(t *testing.T) {
			f := setupCloudEnrollmentTest(t)
			if _, err := rpcStartCloudEnrollment(nil); err != nil {
				t.Fatal(err)
			}
			retire(t)
			if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
				t.Fatalf("state is %+v, want idle", state)
			}
			expectOneWithdrawal(t, f)

			// Retiring again has nothing left to withdraw.
			cloudEnrollment.cancel()
			expectOneWithdrawal(t, f)
		})
	}
	// The withdrawal goes to the cloud the enrollment was made with, not to the new one.
	if got := otherRequests.Load(); got != 0 {
		t.Fatalf("the newly set cloud got %d requests", got)
	}
}

func TestCloudEnrollmentNotWithdrawnAfterItEnded(t *testing.T) {
	ends := map[string]struct {
		prepare func(f *fakeEnrollmentCloud)
		want    CloudEnrollmentStatus
	}{
		"approved": {func(f *fakeEnrollmentCloud) { f.answers = approvedAnswer("token", "client:subject") }, CloudEnrollmentApproved},
		"rejected": {func(f *fakeEnrollmentCloud) {
			f.answers = []fakeEnrollmentAnswer{{http.StatusOK, map[string]any{"status": "rejected"}}}
		}, CloudEnrollmentRejected},
		"expired": {func(f *fakeEnrollmentCloud) { f.lifetime = 150 * time.Millisecond }, CloudEnrollmentExpired},
		"forgotten by the cloud": {func(f *fakeEnrollmentCloud) {
			f.answers = []fakeEnrollmentAnswer{{http.StatusNotFound, nil}}
		}, CloudEnrollmentFailed},
		"unusable approval": {func(f *fakeEnrollmentCloud) { f.answers = approvedAnswer("", "client:subject") }, CloudEnrollmentFailed},
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			f := setupCloudEnrollmentTest(t)
			end.prepare(f)
			if _, err := rpcStartCloudEnrollment(nil); err != nil {
				t.Fatal(err)
			}
			waitForEnrollmentStatus(t, end.want)
			expectPollEnded(t)

			if err := rpcCancelCloudEnrollment(); err != nil {
				t.Fatal(err)
			}
			expectNoWithdrawal(t, f)
		})
	}

	t.Run("refused start", func(t *testing.T) {
		f := setupCloudEnrollmentTest(t)
		f.startStatus = http.StatusInternalServerError
		if _, err := rpcStartCloudEnrollment(nil); err == nil {
			t.Fatal("start succeeded")
		}
		cloudEnrollment.cancel()
		expectNoWithdrawal(t, f)
	})

	t.Run("never started", func(t *testing.T) {
		f := setupCloudEnrollmentTest(t)
		cloudEnrollment.cancel()
		expectNoWithdrawal(t, f)
	})

	// A start that is cancelled before the cloud answered never got a code.
	t.Run("cancelled during start", func(t *testing.T) {
		f := setupCloudEnrollmentTest(t)
		f.startsBlock = make(chan struct{})
		result := make(chan error, 1)
		go func() {
			_, err := rpcStartCloudEnrollment(nil)
			result <- err
		}()
		deadline := time.After(5 * time.Second)
		for asked := 0; asked == 0; {
			select {
			case err := <-result:
				close(f.startsBlock)
				t.Fatalf("start ended before it reached the cloud: %v", err)
			case <-deadline:
				close(f.startsBlock)
				t.Fatal("start did not reach the cloud")
			case <-time.After(5 * time.Millisecond):
			}
			f.mu.Lock()
			asked = len(f.starts)
			f.mu.Unlock()
		}
		cloudEnrollment.cancel()
		close(f.startsBlock)
		if err := <-result; err == nil {
			t.Fatal("start succeeded after a cancel")
		}
		expectNoWithdrawal(t, f)
	})
}

func TestCloudEnrollmentSlowCloudDoesNotDelayTheRetire(t *testing.T) {
	paths := map[string]func() error{
		"cancel": rpcCancelCloudEnrollment,
		"browser adoption": func() error {
			return adoptCloudRegistration("browser-token", "client:browser", "https://issuer.example")
		},
		"factory reset":       func() error { beginConfigDiscard()(); return nil },
		"configuration reset": resetConfig,
	}
	for name, retire := range paths {
		t.Run(name, func(t *testing.T) {
			f := setupCloudEnrollmentTest(t)
			f.cancelBlock = make(chan struct{})
			released := false
			release := func() {
				if !released {
					released = true
					close(f.cancelBlock)
				}
			}
			defer release()
			if _, err := rpcStartCloudEnrollment(nil); err != nil {
				t.Fatal(err)
			}

			result := make(chan error, 1)
			go func() { result <- retire() }()
			select {
			case err := <-result:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("the retire waited for the cloud")
			}
			if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
				t.Fatalf("state is %+v, want idle", state)
			}

			// The request is open at the cloud and holds neither lock.
			waitForWithdrawal(t, f)
			if !localAccessMu.TryLock() {
				t.Fatal("the withdrawal holds the config lock")
			}
			localAccessMu.Unlock()
			if !cloudEnrollment.mu.TryLock() {
				t.Fatal("the withdrawal holds the enrollment lock")
			}
			cloudEnrollment.mu.Unlock()

			release()
			expectOneWithdrawal(t, f)
		})
	}
}

func TestCloudEnrollmentWithdrawalGivesUpAfterItsDeadline(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.cancelBlock = make(chan struct{})
	defer close(f.cancelBlock)
	const timeout = 100 * time.Millisecond
	cloudEnrollmentWithdrawTimeout = timeout

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	cancelled := time.Now()
	if err := rpcCancelCloudEnrollment(); err != nil {
		t.Fatal(err)
	}
	// The cloud never answers. The device gives up at its deadline, not later.
	ended := make(chan struct{})
	go func() {
		cloudEnrollment.withdrawals.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(10 * timeout):
		t.Fatalf("the withdrawal was still waiting %v after a deadline of %v", 10*timeout, timeout)
	}
	if waited := time.Since(cancelled); waited < timeout {
		t.Fatalf("the withdrawal ended after %v, before its deadline of %v", waited, timeout)
	}
	// It does not ask again: the worker has ended, and it sent one request.
	expectOneWithdrawal(t, f)
}

// A cancel can queue the withdrawal just before the enrollment expires, and the worker can
// start just after.
func TestCloudEnrollmentExpiredByTheTimeTheWorkerRunsIsNotWithdrawn(t *testing.T) {
	f := setupCloudEnrollmentTest(t)

	withdrawCloudEnrollment(f.server.URL, "secret", time.Now().Add(-time.Millisecond))
	if got := len(f.cancelRequests()); got != 0 {
		t.Fatalf("the cloud got %d withdrawals for an expired enrollment, want none", got)
	}

	// The same worker does ask while the enrollment lives.
	withdrawCloudEnrollment(f.server.URL, "secret", time.Now().Add(time.Minute))
	if got := len(f.cancelRequests()); got != 1 {
		t.Fatalf("the cloud got %d withdrawals for a living enrollment, want 1", got)
	}
}

func TestCloudEnrollmentFailingCloudDoesNotFailTheCancel(t *testing.T) {
	var elsewhere atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(target.Close)

	failures := map[string]func(f *fakeEnrollmentCloud){
		"already approved":    func(f *fakeEnrollmentCloud) { f.cancelStatus = http.StatusConflict },
		"unknown":             func(f *fakeEnrollmentCloud) { f.cancelStatus = http.StatusNotFound },
		"rate limited":        func(f *fakeEnrollmentCloud) { f.cancelStatus = http.StatusTooManyRequests },
		"cloud error":         func(f *fakeEnrollmentCloud) { f.cancelStatus = http.StatusInternalServerError },
		"dropped connection":  func(f *fakeEnrollmentCloud) { f.dropCancels = true },
		"redirect":            func(f *fakeEnrollmentCloud) { f.redirectTo = target.URL + "/elsewhere" },
		"answer with a body":  func(f *fakeEnrollmentCloud) { f.cancelStatus = http.StatusOK },
		"unexpected 2xx code": func(f *fakeEnrollmentCloud) { f.cancelStatus = http.StatusAccepted },
	}
	for name, fail := range failures {
		t.Run(name, func(t *testing.T) {
			f := setupCloudEnrollmentTest(t)
			if _, err := rpcStartCloudEnrollment(nil); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			fail(f)
			redirected := f.redirectTo != ""
			f.mu.Unlock()

			if err := rpcCancelCloudEnrollment(); err != nil {
				t.Fatalf("cancel failed: %v", err)
			}
			if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle || state.Error != "" {
				t.Fatalf("state is %+v, want idle", state)
			}
			expectWithdrawalsEnded(t)
			// A redirecting cloud answers before it records the request.
			if !redirected {
				expectOneWithdrawal(t, f)
			}

			// The enrollment is gone on the device, so a new one can start.
			f.mu.Lock()
			f.redirectTo = ""
			f.mu.Unlock()
			if _, err := rpcStartCloudEnrollment(nil); err != nil {
				t.Fatalf("start after the cancel: %v", err)
			}
		})
	}
	if got := elsewhere.Load(); got != 0 {
		t.Fatalf("another service got %d requests", got)
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestCloudEnrollmentWithdrawalLogsNoSecretAndNoCloudText(t *testing.T) {
	target := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(target.Close)

	outcomes := map[string]func(f *fakeEnrollmentCloud){
		"withdrawn":        func(f *fakeEnrollmentCloud) {},
		"already approved": func(f *fakeEnrollmentCloud) { f.cancelStatus = http.StatusConflict },
		"redirect":         func(f *fakeEnrollmentCloud) { f.redirectTo = target.URL + "/leak-marker" },
		"no answer": func(f *fakeEnrollmentCloud) {
			f.cancelBlock = make(chan struct{})
			cloudEnrollmentWithdrawTimeout = 100 * time.Millisecond
		},
	}
	for name, prepare := range outcomes {
		t.Run(name, func(t *testing.T) {
			// Registered first, so it runs after the cleanup that waits for the goroutines that log.
			previousLogger := cloudLogger
			t.Cleanup(func() { cloudLogger = previousLogger })
			f := setupCloudEnrollmentTest(t)
			var out lockedBuffer
			captured := zerolog.New(&out).Level(zerolog.TraceLevel)
			cloudLogger = &captured

			if _, err := rpcStartCloudEnrollment(nil); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			secretHash := f.starts[0]["secretHash"]
			prepare(f)
			block := f.cancelBlock
			f.mu.Unlock()
			if block != nil {
				defer close(block)
			}

			cloudEnrollment.mu.Lock()
			secret := cloudEnrollment.current.secret
			cloudEnrollment.mu.Unlock()
			if err := rpcCancelCloudEnrollment(); err != nil {
				t.Fatal(err)
			}
			expectWithdrawalsEnded(t)
			expectPollEnded(t)

			logged := out.String()
			if strings.Contains(logged, secret) || strings.Contains(logged, secretHash) {
				t.Fatalf("the log holds the secret or its hash: %s", logged)
			}
			if strings.Contains(logged, "leak-marker") {
				t.Fatalf("the log repeats the cloud's text: %s", logged)
			}
			if lines := strings.Count(logged, "withdrawn"); lines != 1 {
				t.Fatalf("the withdrawal wrote %d log lines, want 1: %s", lines, logged)
			}
		})
	}
}
