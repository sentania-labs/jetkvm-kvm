package kvm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/native"
)

type fakeEnrollmentCloud struct {
	server *httptest.Server

	mu          sync.Mutex
	startStatus int
	// retryAfter is the header of every 429.
	retryAfter string
	// expiresAt replaces the expiry that lifetime gives.
	expiresAt time.Time
	userCode  string
	interval  int
	lifetime  time.Duration
	// answers are given to the polls in order. The last one repeats.
	answers     []fakeEnrollmentAnswer
	starts      []map[string]string
	polls       []map[string]string
	pollTimes   []time.Time
	startsBlock chan struct{}
	// pollBlock holds every poll until it is closed or the request ends.
	pollBlock chan struct{}
	// startRaw and pollRaw replace the JSON answer with these bytes.
	startRaw string
	pollRaw  string
	// redirectTo answers every request with a redirect to this URL.
	redirectTo string
	// dropPolls closes the connection of this many polls without an answer.
	dropPolls int
	// cancels are the withdrawals the cloud got. cancelStatus is its answer to them.
	cancels      []fakeEnrollmentCancel
	cancelStatus int
	// cancelBlock holds every withdrawal until it is closed or the request ends.
	cancelBlock chan struct{}
	// dropCancels closes the connection of every withdrawal without an answer.
	dropCancels bool
}

type fakeEnrollmentCancel struct {
	method      string
	contentType string
	body        map[string]string
}

type fakeEnrollmentAnswer struct {
	status int
	body   map[string]any
}

func (f *fakeEnrollmentCloud) pollCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.polls)
}

func setupCloudEnrollmentTest(t *testing.T) *fakeEnrollmentCloud {
	t.Helper()

	f := &fakeEnrollmentCloud{
		startStatus:  http.StatusCreated,
		userCode:     "BCDF-GHJK",
		interval:     2,
		lifetime:     time.Minute,
		cancelStatus: http.StatusNoContent,
		answers:      []fakeEnrollmentAnswer{{http.StatusOK, map[string]any{"status": "pending"}}},
	}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)

		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if f.retryAfter != "" {
			w.Header().Set("Retry-After", f.retryAfter)
		}
		if f.redirectTo != "" {
			http.Redirect(w, r, f.redirectTo, http.StatusTemporaryRedirect)
			return
		}
		switch r.URL.Path {
		case "/devices/enrollments":
			f.starts = append(f.starts, body)
			if f.startsBlock != nil {
				block := f.startsBlock
				f.mu.Unlock()
				<-block
				f.mu.Lock()
			}
			w.WriteHeader(f.startStatus)
			if f.startRaw != "" {
				_, _ = w.Write([]byte(f.startRaw))
			} else if f.startStatus == http.StatusCreated {
				expiresAt := f.expiresAt
				if expiresAt.IsZero() {
					expiresAt = time.Now().Add(f.lifetime)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"userCode":  f.userCode,
					"expiresAt": expiresAt.UTC().Format(time.RFC3339Nano),
					"interval":  f.interval,
				})
			}
		case "/devices/enrollments/poll":
			f.polls = append(f.polls, body)
			f.pollTimes = append(f.pollTimes, time.Now())
			if f.pollBlock != nil {
				block := f.pollBlock
				f.mu.Unlock()
				select {
				case <-block:
				case <-r.Context().Done():
				}
				f.mu.Lock()
			}
			if len(f.polls) <= f.dropPolls {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
				return
			}
			answer := f.answers[min(len(f.polls), len(f.answers))-1]
			w.WriteHeader(answer.status)
			if f.pollRaw != "" {
				_, _ = w.Write([]byte(f.pollRaw))
			} else if answer.body != nil {
				_ = json.NewEncoder(w).Encode(answer.body)
			}
		case "/devices/enrollments/cancel":
			f.cancels = append(f.cancels, fakeEnrollmentCancel{r.Method, r.Header.Get("Content-Type"), body})
			if f.cancelBlock != nil {
				block := f.cancelBlock
				f.mu.Unlock()
				select {
				case <-block:
				case <-r.Context().Done():
				}
				f.mu.Lock()
			}
			if f.dropCancels {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					_ = conn.Close()
				}
				return
			}
			w.WriteHeader(f.cancelStatus)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	previousConfig, previousPath, previousUnit := config, configPath, cloudEnrollmentIntervalUnit
	previousCapture, previousWithdrawTimeout := cloudEnrollmentCapture, cloudEnrollmentWithdrawTimeout
	// No test reaches the video capture. A start goes on without an image.
	cloudEnrollmentCapture = func(time.Duration) (*native.Snapshot, error) {
		return nil, errors.New("this test has no capture")
	}
	previousStore, previousClockSet, previousNewPeriod := cloudEnrollmentPath, cloudEnrollmentClockSet, cloudEnrollmentNewPeriod
	previousRemovalRetry := cloudEnrollmentRemovalRetry
	cloudEnrollment.endReset()
	config = &Config{CloudURL: f.server.URL}
	configPath = filepath.Join(t.TempDir(), "kvm_config.json")
	cloudEnrollmentPath = filepath.Join(t.TempDir(), "cloud-enrollment.json")
	cloudEnrollmentClockSet = func() bool { return true }
	cloudEnrollmentIntervalUnit = 10 * time.Millisecond
	t.Cleanup(func() {
		cloudEnrollment.cancel()
		// A poll that is left behind makes this wait forever.
		cloudEnrollment.wg.Wait()
		// A withdrawal still reaches the fake cloud and reads the timeout.
		cloudEnrollment.withdrawals.Wait()
		// A capture that a start left behind still reads the capture function.
		for cloudEnrollmentCapturing.Load() {
			time.Sleep(time.Millisecond)
		}
		f.server.Close()
		config, configPath, cloudEnrollmentIntervalUnit = previousConfig, previousPath, previousUnit
		cloudEnrollmentCapture, cloudEnrollmentWithdrawTimeout = previousCapture, previousWithdrawTimeout
		cloudEnrollment.mu.Lock()
		if cloudEnrollment.removal != nil {
			cloudEnrollment.removal.Stop()
		}
		cloudEnrollment.leftover, cloudEnrollment.resetting = false, false
		cloudEnrollment.mu.Unlock()
		cloudEnrollmentRemovalRetry = previousRemovalRetry
		cloudEnrollmentPath, cloudEnrollmentClockSet, cloudEnrollmentNewPeriod = previousStore, previousClockSet, previousNewPeriod
		cloudEnrollment.mu.Lock()
		cloudEnrollment.state = CloudEnrollmentState{}
		cloudEnrollment.mu.Unlock()
	})
	return f
}

func waitForEnrollmentStatus(t *testing.T, want CloudEnrollmentStatus) CloudEnrollmentState {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if state := rpcGetCloudEnrollmentState(); state.Status == want {
			return state
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("enrollment status is %q, want %q", rpcGetCloudEnrollmentState().Status, want)
	return CloudEnrollmentState{}
}

// expectPollEnded fails when the poll goroutine does not end.
func expectPollEnded(t *testing.T) {
	t.Helper()
	ended := make(chan struct{})
	go func() {
		cloudEnrollment.wg.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the poll goroutine did not end")
	}
}

func expectNoMorePolls(t *testing.T, f *fakeEnrollmentCloud) {
	t.Helper()
	before := f.pollCount()
	time.Sleep(100 * time.Millisecond)
	if after := f.pollCount(); after != before {
		t.Fatalf("the cloud got %d polls after the poll should have stopped", after-before)
	}
}

func TestCloudEnrollmentStartSendsOnlyTheHashOfTheSecret(t *testing.T) {
	f := setupCloudEnrollmentTest(t)

	started, err := rpcStartCloudEnrollment(nil)
	if err != nil {
		t.Fatal(err)
	}
	if started.UserCode != "BCDF-GHJK" || started.Interval != 2 || time.Until(started.ExpiresAt) <= 0 {
		t.Fatalf("start returned %+v", started)
	}
	state := rpcGetCloudEnrollmentState()
	if state.Status != CloudEnrollmentPending || state.UserCode != "BCDF-GHJK" || state.ExpiresAt == nil {
		t.Fatalf("state is %+v, want pending with the code", state)
	}

	waitForEnrollmentStatus(t, CloudEnrollmentPending)
	deadline := time.Now().Add(5 * time.Second)
	for f.pollCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.starts) != 1 || len(f.polls) == 0 {
		t.Fatalf("cloud got %d starts and %d polls", len(f.starts), len(f.polls))
	}
	if f.starts[0]["deviceId"] != GetDeviceID() || f.polls[0]["deviceId"] != GetDeviceID() {
		t.Fatal("the requests do not carry the device ID")
	}
	secret := f.polls[0]["secret"]
	sum := sha256.Sum256([]byte(secret))
	if len(secret) != 64 || f.starts[0]["secretHash"] != hex.EncodeToString(sum[:]) {
		t.Fatalf("start sent hash %q, want the SHA-256 of the 64 character poll secret", f.starts[0]["secretHash"])
	}
	if _, found := f.starts[0]["secret"]; found {
		t.Fatal("start sent the secret itself")
	}
}

func TestCloudEnrollmentPendingThenApprovedStoresTheCredential(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.answers = []fakeEnrollmentAnswer{
		{http.StatusOK, map[string]any{"status": "pending"}},
		{http.StatusOK, map[string]any{"status": "pending"}},
		{http.StatusOK, map[string]any{"status": "approved", "secretToken": "issued-token", "googleIdentity": "client:subject"}},
	}

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	state := waitForEnrollmentStatus(t, CloudEnrollmentApproved)
	if state.UserCode != "" || state.Error != "" {
		t.Fatalf("approved state is %+v", state)
	}
	expectPollEnded(t)
	expectNoMorePolls(t, f)

	if got := f.pollCount(); got != 3 {
		t.Fatalf("cloud got %d polls, want 3", got)
	}
	if config.CloudToken != "issued-token" || config.GoogleIdentity != "client:subject" {
		t.Fatalf("config has token %q, identity %q", config.CloudToken, config.GoogleIdentity)
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var saved Config
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.CloudToken != "issued-token" {
		t.Fatalf("saved token is %q", saved.CloudToken)
	}
}

func TestCloudEnrollmentApprovedWithoutTokenFails(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.answers = []fakeEnrollmentAnswer{{http.StatusOK, map[string]any{"status": "approved"}}}

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	state := waitForEnrollmentStatus(t, CloudEnrollmentFailed)
	if state.Error == "" || config.CloudToken != "" {
		t.Fatalf("state %+v, token %q", state, config.CloudToken)
	}
	expectPollEnded(t)
}

func TestCloudEnrollmentRejected(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.answers = []fakeEnrollmentAnswer{
		{http.StatusOK, map[string]any{"status": "pending"}},
		{http.StatusOK, map[string]any{"status": "rejected"}},
	}

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	waitForEnrollmentStatus(t, CloudEnrollmentRejected)
	expectPollEnded(t)
	expectNoMorePolls(t, f)
	if config.CloudToken != "" {
		t.Fatalf("a rejected enrollment stored token %q", config.CloudToken)
	}
}

func TestCloudEnrollmentExpiresAtTheTimeTheCloudGave(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.lifetime = 150 * time.Millisecond

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	waitForEnrollmentStatus(t, CloudEnrollmentExpired)
	expectPollEnded(t)
	expectNoMorePolls(t, f)
}

func TestCloudEnrollmentCloudForgetsTheEnrollment(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.answers = []fakeEnrollmentAnswer{{http.StatusNotFound, nil}}

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	waitForEnrollmentStatus(t, CloudEnrollmentFailed)
	expectPollEnded(t)
}

func TestCloudEnrollmentCancel(t *testing.T) {
	f := setupCloudEnrollmentTest(t)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	for f.pollCount() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if err := rpcCancelCloudEnrollment(); err != nil {
		t.Fatal(err)
	}
	if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle || state.UserCode != "" {
		t.Fatalf("state after cancel is %+v", state)
	}
	expectPollEnded(t)
	expectNoMorePolls(t, f)

	// A cancel with nothing running is fine, and a new start works.
	if err := rpcCancelCloudEnrollment(); err != nil {
		t.Fatal(err)
	}
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatalf("start after cancel: %v", err)
	}
}

func TestCloudEnrollmentApprovalAfterCancelIsNotStored(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.answers = []fakeEnrollmentAnswer{{http.StatusOK, map[string]any{"status": "approved", "secretToken": "late-token"}}}

	// Hold the config lock before the first poll (200ms) so the poll gets its answer but cannot store it.
	f.interval = 20
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	localAccessMu.Lock()
	for f.pollCount() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	cloudEnrollment.cancel()
	localAccessMu.Unlock()

	expectPollEnded(t)
	if config.CloudToken != "" {
		t.Fatalf("a cancelled enrollment stored token %q", config.CloudToken)
	}
	if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
		t.Fatalf("state is %+v, want idle", state)
	}
}

func TestCloudEnrollmentStopsWhenTheCloudURLChanges(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.answers = []fakeEnrollmentAnswer{{http.StatusOK, map[string]any{"status": "pending"}}}
	other := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(other.Close)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	for f.pollCount() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if err := rpcSetCloudUrl(other.URL, "https://app.example.test"); err != nil {
		t.Fatal(err)
	}

	if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
		t.Fatalf("state is %+v, want idle", state)
	}
	expectPollEnded(t)
	expectNoMorePolls(t, f)
}

func TestCloudEnrollmentAlreadyAdopted(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	config.CloudToken = "existing-token"

	if _, err := rpcStartCloudEnrollment(nil); err == nil {
		t.Fatal("an adopted device started an enrollment")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.starts) != 0 {
		t.Fatal("the cloud was asked although the device is adopted")
	}
	if config.CloudToken != "existing-token" {
		t.Fatalf("token changed to %q", config.CloudToken)
	}
}

func TestCloudEnrollmentNoCloudURL(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	config.CloudURL = ""

	if _, err := rpcStartCloudEnrollment(nil); err == nil {
		t.Fatal("an enrollment started without a cloud URL")
	}
	if len(f.starts) != 0 || rpcGetCloudEnrollmentState().Status != CloudEnrollmentIdle {
		t.Fatal("an enrollment left traces without a cloud URL")
	}
}

func TestCloudEnrollmentCloudErrors(t *testing.T) {
	for what, status := range map[string]int{
		"cloud has the device":   http.StatusConflict,
		"cloud refuses the body": http.StatusUnprocessableEntity,
		"cloud is rate limited":  http.StatusTooManyRequests,
		"cloud fails":            http.StatusInternalServerError,
	} {
		t.Run(what, func(t *testing.T) {
			f := setupCloudEnrollmentTest(t)
			f.startStatus = status

			if _, err := rpcStartCloudEnrollment(nil); err == nil {
				t.Fatal("start succeeded")
			}
			if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
				t.Fatalf("state is %+v, want idle", state)
			}
			expectPollEnded(t)
			if f.pollCount() != 0 {
				t.Fatal("the device polled for an enrollment the cloud refused")
			}
		})
	}
}

func TestCloudEnrollmentCloudUnreachable(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.server.Close()

	if _, err := rpcStartCloudEnrollment(nil); err == nil {
		t.Fatal("start succeeded without a cloud")
	}
	if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
		t.Fatalf("state is %+v, want idle", state)
	}
}

func TestCloudEnrollmentUnusableAnswerToStart(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.lifetime = -time.Minute

	if _, err := rpcStartCloudEnrollment(nil); err == nil {
		t.Fatal("start accepted an enrollment that is already over")
	}
	f.lifetime = 8 * 24 * time.Hour
	if _, err := rpcStartCloudEnrollment(nil); err == nil {
		t.Fatal("start accepted an enrollment that lasts eight days")
	}
	f.lifetime = time.Minute
	f.userCode = ""
	if _, err := rpcStartCloudEnrollment(nil); err == nil {
		t.Fatal("start accepted an enrollment without a user code")
	}
}

func TestCloudEnrollmentSecondStartWhilePendingKeepsTheFirst(t *testing.T) {
	f := setupCloudEnrollmentTest(t)

	first, err := rpcStartCloudEnrollment(nil)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.userCode = "ZZZZ-ZZZZ"
	f.mu.Unlock()
	second, err := rpcStartCloudEnrollment(nil)
	if err != nil {
		t.Fatal(err)
	}

	if second != first {
		t.Fatalf("second start returned %+v, want %+v", second, first)
	}
	f.mu.Lock()
	starts := len(f.starts)
	f.mu.Unlock()
	if starts != 1 {
		t.Fatalf("the cloud got %d starts, want 1", starts)
	}
	if state := rpcGetCloudEnrollmentState(); state.UserCode != first.UserCode {
		t.Fatalf("state is %+v", state)
	}
}

func TestCloudEnrollmentSimultaneousStartsAskTheCloudOnce(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.startsBlock = make(chan struct{})

	results := make(chan CloudEnrollmentStart, 2)
	for range 2 {
		go func() {
			started, err := rpcStartCloudEnrollment(nil)
			if err != nil {
				t.Error(err)
			}
			results <- started
		}()
	}
	time.Sleep(100 * time.Millisecond)
	close(f.startsBlock)

	a, b := <-results, <-results
	if a != b {
		t.Fatalf("starts returned %+v and %+v", a, b)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.starts) != 1 {
		t.Fatalf("the cloud got %d starts, want 1", len(f.starts))
	}
}

func TestCloudEnrollmentCancelDuringStart(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.startsBlock = make(chan struct{})

	result := make(chan error, 1)
	go func() {
		_, err := rpcStartCloudEnrollment(nil)
		result <- err
	}()
	for {
		f.mu.Lock()
		asked := len(f.starts)
		f.mu.Unlock()
		if asked > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cloudEnrollment.cancel()
	close(f.startsBlock)

	if err := <-result; err == nil {
		t.Fatal("start succeeded after a cancel")
	}
	if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
		t.Fatalf("state is %+v, want idle", state)
	}
	expectPollEnded(t)
	if f.pollCount() != 0 {
		t.Fatal("the device polled after a cancel")
	}
}

func TestCloudEnrollmentPollsNoFasterThanTheCloudInterval(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.interval = 5
	cloudEnrollmentIntervalUnit = 20 * time.Millisecond

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	for f.pollCount() < 4 {
		time.Sleep(5 * time.Millisecond)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 1; i < len(f.pollTimes); i++ {
		if gap := f.pollTimes[i].Sub(f.pollTimes[i-1]); gap < 100*time.Millisecond {
			t.Fatalf("polls %d and %d are %s apart, want at least 100ms", i-1, i, gap)
		}
	}
}

func TestCloudEnrollmentKeepsPollingThroughCloudErrors(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.answers = []fakeEnrollmentAnswer{
		{http.StatusInternalServerError, nil},
		{http.StatusTooManyRequests, nil},
		{http.StatusOK, map[string]any{"status": "approved", "secretToken": "issued-token", "googleIdentity": "client:subject"}},
	}

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	waitForEnrollmentStatus(t, CloudEnrollmentApproved)
	if config.CloudToken != "issued-token" {
		t.Fatalf("token is %q", config.CloudToken)
	}
}

func approvedAnswer(token, identity string) []fakeEnrollmentAnswer {
	return []fakeEnrollmentAnswer{{http.StatusOK, map[string]any{
		"status": "approved", "secretToken": token, "googleIdentity": identity,
	}}}
}

func approvedAnswerWithIssuer(token, identity, issuer string) []fakeEnrollmentAnswer {
	return []fakeEnrollmentAnswer{{http.StatusOK, map[string]any{
		"status": "approved", "secretToken": token, "googleIdentity": identity, "oidcIssuer": issuer,
	}}}
}

func savedEnrollmentConfig(t *testing.T) Config {
	t.Helper()
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var saved Config
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	return saved
}

// expectSessionAccepted checks a cloud session login against the registration the enrollment stored.
func expectSessionAccepted(t *testing.T, what string, login string, accepted bool) {
	t.Helper()
	device, _ := signalingPair(t)
	err := authenticateSession(context.Background(), device, WebRTCSessionRequest{OidcGoogle: login})
	if (err == nil) != accepted {
		t.Fatalf("%s: session accepted is %v, want %v (error: %v)", what, err == nil, accepted, err)
	}
}

func TestCloudEnrollmentApprovalStoresTheCloudsIssuer(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	google := startFakeGoogle(t)
	provider := startFakeIssuer(t)
	f.answers = approvedAnswerWithIssuer("issued-token", "cloud-client:user-1", provider.url)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	waitForEnrollmentStatus(t, CloudEnrollmentApproved)
	expectPollEnded(t)

	if config.CloudToken != "issued-token" || config.GoogleIdentity != "cloud-client:user-1" || config.CloudOIDCIssuer != provider.url {
		t.Fatalf("config has token %q, identity %q, issuer %q, want issuer %q",
			config.CloudToken, config.GoogleIdentity, config.CloudOIDCIssuer, provider.url)
	}
	if saved := savedEnrollmentConfig(t); saved.CloudToken != "issued-token" || saved.CloudOIDCIssuer != provider.url {
		t.Fatalf("saved token %q, issuer %q, want issuer %q", saved.CloudToken, saved.CloudOIDCIssuer, provider.url)
	}

	expectSessionAccepted(t, "login from the cloud's issuer", provider.idToken(t, "cloud-client", "user-1"), true)
	expectSessionAccepted(t, "Google login", google.idToken(t, "cloud-client", "user-1"), false)
	expectSessionAccepted(t, "another user of the cloud's issuer", provider.idToken(t, "cloud-client", "user-2"), false)
}

func TestCloudEnrollmentApprovalWithoutAnIssuerUsesGoogle(t *testing.T) {
	for what, answer := range map[string][]fakeEnrollmentAnswer{
		"no issuer":    approvedAnswer("issued-token", "cloud-client:user-1"),
		"empty issuer": approvedAnswerWithIssuer("issued-token", "cloud-client:user-1", ""),
	} {
		t.Run(what, func(t *testing.T) {
			f := setupCloudEnrollmentTest(t)
			google := startFakeGoogle(t)
			provider := startFakeIssuer(t)
			f.answers = answer
			// An issuer left from an earlier registration does not survive.
			config.CloudOIDCIssuer = provider.url

			if _, err := rpcStartCloudEnrollment(nil); err != nil {
				t.Fatal(err)
			}
			waitForEnrollmentStatus(t, CloudEnrollmentApproved)
			expectPollEnded(t)

			if config.CloudToken != "issued-token" || config.CloudOIDCIssuer != "" {
				t.Fatalf("config has token %q, issuer %q, want no issuer", config.CloudToken, config.CloudOIDCIssuer)
			}
			if saved := savedEnrollmentConfig(t); saved.CloudToken != "issued-token" || saved.CloudOIDCIssuer != "" {
				t.Fatalf("saved token %q, issuer %q, want no issuer", saved.CloudToken, saved.CloudOIDCIssuer)
			}

			expectSessionAccepted(t, "Google login", google.idToken(t, "cloud-client", "user-1"), true)
			expectSessionAccepted(t, "login from an issuer that is not Google", provider.idToken(t, "cloud-client", "user-1"), false)
		})
	}
}

func TestCloudEnrollmentApprovalRefusesAnIssuerThatIsNotAnHTTPURL(t *testing.T) {
	// The issuers the adoption test refuses.
	for _, issuer := range []string{"accounts.google.com", "ftp://issuer.example", "https://", "javascript:alert(1)", "://issuer"} {
		t.Run(issuer, func(t *testing.T) {
			f := setupCloudEnrollmentTest(t)
			f.answers = approvedAnswerWithIssuer("issued-token", "cloud-client:user-1", issuer)
			config.CloudOIDCIssuer = "https://previous-issuer.example"

			if _, err := rpcStartCloudEnrollment(nil); err != nil {
				t.Fatal(err)
			}
			state := waitForEnrollmentStatus(t, CloudEnrollmentFailed)
			if !strings.Contains(state.Error, "not an http(s) URL") || strings.Contains(state.Error, issuer) {
				t.Fatalf("error is %q, want the reason without the text the cloud sent", state.Error)
			}
			expectPollEnded(t)
			expectNoMorePolls(t, f)
			if config.CloudToken != "" || config.GoogleIdentity != "" || config.CloudOIDCIssuer != "https://previous-issuer.example" {
				t.Fatalf("config has token %q, identity %q, issuer %q", config.CloudToken, config.GoogleIdentity, config.CloudOIDCIssuer)
			}
			if _, err := os.Stat(configPath); err == nil {
				t.Fatal("the config was saved")
			}
		})
	}
}

func TestCloudEnrollmentIssuerIsClearedByDeregister(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.answers = approvedAnswerWithIssuer("issued-token", "cloud-client:user-1", "https://issuer.example")
	cloudConnectionStateLock.Lock()
	previousState := cloudConnectionState
	cloudConnectionStateLock.Unlock()
	t.Cleanup(func() {
		cloudConnectionStateLock.Lock()
		cloudConnectionState = previousState
		cloudConnectionStateLock.Unlock()
	})

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	waitForEnrollmentStatus(t, CloudEnrollmentApproved)
	expectPollEnded(t)
	if config.CloudOIDCIssuer != "https://issuer.example" {
		t.Fatalf("issuer is %q", config.CloudOIDCIssuer)
	}

	if err := rpcDeregisterDevice(); err != nil {
		t.Fatal(err)
	}
	if saved := savedEnrollmentConfig(t); config.CloudOIDCIssuer != "" || saved.CloudOIDCIssuer != "" || saved.CloudToken != "" || saved.GoogleIdentity != "" {
		t.Fatalf("after deregister: issuer %q, saved token %q, identity %q, issuer %q",
			config.CloudOIDCIssuer, saved.CloudToken, saved.GoogleIdentity, saved.CloudOIDCIssuer)
	}
}

func TestCloudEnrollmentDoesNotFollowRedirects(t *testing.T) {
	other := make(chan string, 8)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		other <- r.URL.Path
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(target.Close)

	t.Run("start", func(t *testing.T) {
		f := setupCloudEnrollmentTest(t)
		f.redirectTo = target.URL + "/elsewhere"
		if _, err := rpcStartCloudEnrollment(nil); err == nil {
			t.Fatal("start followed a redirect")
		}
		if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
			t.Fatalf("state is %+v, want idle", state)
		}
	})

	t.Run("poll", func(t *testing.T) {
		f := setupCloudEnrollmentTest(t)
		if _, err := rpcStartCloudEnrollment(nil); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		f.redirectTo = target.URL + "/elsewhere"
		f.mu.Unlock()
		time.Sleep(150 * time.Millisecond)
	})

	select {
	case path := <-other:
		t.Fatalf("another service got a request for %s", path)
	default:
	}
}

func TestCloudEnrollmentApprovalNeedsAWellFormedIdentity(t *testing.T) {
	for _, identity := range []string{"", "client", ":subject", "client:", ":"} {
		t.Run("identity "+identity, func(t *testing.T) {
			f := setupCloudEnrollmentTest(t)
			f.answers = approvedAnswer("issued-token", identity)

			if _, err := rpcStartCloudEnrollment(nil); err != nil {
				t.Fatal(err)
			}
			if state := waitForEnrollmentStatus(t, CloudEnrollmentFailed); state.Error == "" {
				t.Fatal("failed without an error")
			}
			expectPollEnded(t)
			if config.CloudToken != "" || config.GoogleIdentity != "" {
				t.Fatalf("config has token %q, identity %q", config.CloudToken, config.GoogleIdentity)
			}
			if _, err := os.Stat(configPath); err == nil {
				t.Fatal("the config was saved")
			}
		})
	}
}

func TestCloudEnrollmentURLChangeBeforeApprovalIsNotStored(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	other := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(other.Close)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	localAccessMu.Lock()
	changed := make(chan error, 1)
	go func() { changed <- rpcSetCloudUrl(other.URL, "https://app.example.test") }()
	time.Sleep(100 * time.Millisecond)
	f.mu.Lock()
	f.answers = approvedAnswer("late-token", "client:subject")
	f.mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	localAccessMu.Unlock()

	if err := <-changed; err != nil {
		t.Fatal(err)
	}
	expectPollEnded(t)
	if config.CloudToken != "" || config.CloudURL != other.URL {
		t.Fatalf("token %q, URL %q", config.CloudToken, config.CloudURL)
	}
}

func TestCloudEnrollmentBrowserAdoptionRetiresTheEnrollment(t *testing.T) {
	f := setupCloudEnrollmentTest(t)

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	if err := adoptCloudRegistration("browser-token", "client:browser", "https://issuer.example"); err != nil {
		t.Fatal(err)
	}
	if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
		t.Fatalf("state is %+v, want idle", state)
	}
	// The cloud approving it now changes nothing.
	f.mu.Lock()
	f.answers = approvedAnswerWithIssuer("late-token", "client:late", "https://late-issuer.example")
	f.mu.Unlock()
	expectPollEnded(t)
	expectNoMorePolls(t, f)
	if _, err := rpcStartCloudEnrollment(nil); err == nil {
		t.Fatal("an adopted device started an enrollment")
	}
	if config.CloudToken != "browser-token" || config.GoogleIdentity != "client:browser" || config.CloudOIDCIssuer != "https://issuer.example" {
		t.Fatalf("token %q, identity %q, issuer %q", config.CloudToken, config.GoogleIdentity, config.CloudOIDCIssuer)
	}
}

func TestCloudEnrollmentApprovalDoesNotReplaceAToken(t *testing.T) {
	setupCloudEnrollmentTest(t)
	session := &cloudEnrollmentSession{cloudURL: config.CloudURL, expiresAt: time.Now().Add(time.Minute), cancel: func() {}}
	cloudEnrollment.mu.Lock()
	cloudEnrollment.current = session
	cloudEnrollment.mu.Unlock()
	config.CloudToken = "existing-token"

	if err := cloudEnrollment.approve(session, "late-token", "client:late", "https://late-issuer.example"); err == nil {
		t.Fatal("approval replaced a token")
	}
	if config.CloudToken != "existing-token" {
		t.Fatalf("token is %q", config.CloudToken)
	}
}

func TestCloudEnrollmentFactoryResetStopsTheApproval(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}

	unlock := beginConfigDiscard()
	f.mu.Lock()
	f.answers = approvedAnswer("late-token", "client:late")
	f.mu.Unlock()
	if err := os.Remove(configPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	unlock()

	expectPollEnded(t)
	if _, err := os.Stat(configPath); err == nil {
		t.Fatal("the config was written back after the reset")
	}
	if config.CloudToken != "" {
		t.Fatalf("token is %q", config.CloudToken)
	}
}

func TestCloudEnrollmentDeregisterRetiresItEvenWithoutAToken(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	if err := rpcDeregisterDevice(); err == nil {
		t.Fatal("deregistering without a token succeeded")
	}
	if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
		t.Fatalf("state is %+v, want idle", state)
	}
	expectPollEnded(t)
	expectNoMorePolls(t, f)
}

func TestCloudEnrollmentStartWaitsForTheConfigLock(t *testing.T) {
	f := setupCloudEnrollmentTest(t)

	localAccessMu.Lock()
	result := make(chan error, 1)
	go func() {
		_, err := rpcStartCloudEnrollment(nil)
		result <- err
	}()
	time.Sleep(100 * time.Millisecond)
	f.mu.Lock()
	asked := len(f.starts)
	f.mu.Unlock()
	if asked != 0 {
		localAccessMu.Unlock()
		t.Fatal("start reached the cloud while a registration change held the lock")
	}
	config.CloudToken = "browser-token"
	localAccessMu.Unlock()

	if err := <-result; err == nil {
		t.Fatal("start succeeded for a device adopted meanwhile")
	}
}

func TestCloudEnrollmentFailedSaveKeepsThePreviousCredential(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.answers = approvedAnswerWithIssuer("issued-token", "client:subject", "https://issuer.example")
	config.GoogleIdentity = "previous:identity"
	config.CloudOIDCIssuer = "https://previous-issuer.example"
	configPath = filepath.Join(t.TempDir(), "missing", "kvm_config.json")

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	waitForEnrollmentStatus(t, CloudEnrollmentFailed)
	expectPollEnded(t)
	if config.CloudToken != "" || config.GoogleIdentity != "previous:identity" || config.CloudOIDCIssuer != "https://previous-issuer.example" {
		t.Fatalf("token %q, identity %q, issuer %q", config.CloudToken, config.GoogleIdentity, config.CloudOIDCIssuer)
	}
}

func TestCloudEnrollmentNeverPollsFasterThanTheCloudAsked(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.interval = 120
	f.lifetime = 10 * time.Minute
	cloudEnrollmentIntervalUnit = 5 * time.Millisecond

	started, err := rpcStartCloudEnrollment(nil)
	if err != nil {
		t.Fatal(err)
	}
	if started.Interval != 120 {
		t.Fatalf("interval is %d, want the 120 the cloud asked for", started.Interval)
	}
	time.Sleep(450 * time.Millisecond)
	if got := f.pollCount(); got != 0 {
		t.Fatalf("%d polls before the first interval of 600ms", got)
	}
}

func TestCloudEnrollmentRefusesAnUnusableInterval(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.interval = 301

	if _, err := rpcStartCloudEnrollment(nil); err == nil {
		t.Fatal("start accepted an interval above 5 minutes")
	}
	f.interval = 300
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatalf("start refused an interval of 5 minutes: %v", err)
	}
}

func TestCloudEnrollmentPollEndsWithTheEnrollment(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.lifetime = 150 * time.Millisecond
	f.pollBlock = make(chan struct{})
	t.Cleanup(func() { close(f.pollBlock) })

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	waitForEnrollmentStatus(t, CloudEnrollmentExpired)
	// The request is still waiting for the cloud. It must be dropped at the deadline.
	expectPollEnded(t)
}

func TestCloudEnrollmentApprovalAfterExpiryIsNotStored(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.interval = 20
	f.lifetime = 500 * time.Millisecond
	f.answers = approvedAnswer("late-token", "client:late")

	// The first poll comes after 200ms. Hold the lock before then, until the enrollment is over.
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	localAccessMu.Lock()
	for f.pollCount() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	localAccessMu.Unlock()

	expectPollEnded(t)
	if config.CloudToken != "" {
		t.Fatalf("an expired enrollment stored token %q", config.CloudToken)
	}
	if state := rpcGetCloudEnrollmentState(); state.Status == CloudEnrollmentApproved {
		t.Fatalf("state is %+v", state)
	}
}

func TestCloudEnrollmentErrorsDoNotCarryTheCloudsText(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.answers = []fakeEnrollmentAnswer{{http.StatusOK, map[string]any{"status": "leak-marker"}}}

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	state := waitForEnrollmentStatus(t, CloudEnrollmentFailed)
	if strings.Contains(state.Error, "leak-marker") {
		t.Fatalf("the error repeats the cloud's text: %q", state.Error)
	}

	f2 := setupCloudEnrollmentTest(t)
	f2.startRaw = `{"userCode": leak-marker}`
	_, err := rpcStartCloudEnrollment(nil)
	if err == nil || strings.Contains(err.Error(), "leak-marker") || strings.Contains(err.Error(), "invalid character") {
		t.Fatalf("the error repeats the cloud's text: %v", err)
	}
}

func TestCloudEnrollmentUserCodeShapeAndLifetime(t *testing.T) {
	for _, code := range []string{"ABCD-EFGH", "bcdf-ghjk", "BCDFGHJK", "BCDF-GHJ", "BCDF-GHJKL", "BCDF GHJK", "BCDF-GHJ1"} {
		f := setupCloudEnrollmentTest(t)
		f.userCode = code
		if _, err := rpcStartCloudEnrollment(nil); err == nil {
			t.Fatalf("start accepted the user code %q", code)
		}
	}

	f := setupCloudEnrollmentTest(t)
	f.lifetime = 7*24*time.Hour + 2*time.Hour
	if _, err := rpcStartCloudEnrollment(nil); err == nil {
		t.Fatal("start accepted a lifetime of 7 days and 2 hours")
	}
	f.lifetime = 7 * 24 * time.Hour
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatalf("start refused a lifetime of 7 days: %v", err)
	}
}

func TestCloudEnrollmentRefusesDataAfterTheAnswer(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.startRaw = `{"userCode":"BCDF-GHJK","expiresAt":"` + time.Now().Add(time.Minute).UTC().Format(time.RFC3339) + `","interval":2} trailing`
	if _, err := rpcStartCloudEnrollment(nil); err == nil {
		t.Fatal("start accepted data after the answer")
	}

	f2 := setupCloudEnrollmentTest(t)
	f2.pollRaw = `{"status":"approved","secretToken":"t","googleIdentity":"a:b"} {"x":1}`
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if config.CloudToken != "" {
		t.Fatalf("a poll answer with trailing data stored token %q", config.CloudToken)
	}
}

func TestCloudEnrollmentCollectsAnApprovalLostOnce(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.dropPolls = 1
	f.answers = approvedAnswer("issued-token", "client:subject")

	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	waitForEnrollmentStatus(t, CloudEnrollmentApproved)
	if got := f.pollCount(); got != 2 {
		t.Fatalf("cloud got %d polls, want 2", got)
	}
	if config.CloudToken != "issued-token" || config.GoogleIdentity != "client:subject" {
		t.Fatalf("token %q, identity %q", config.CloudToken, config.GoogleIdentity)
	}
}
