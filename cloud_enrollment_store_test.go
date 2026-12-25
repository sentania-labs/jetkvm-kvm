package kvm

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/native"
	"github.com/rs/zerolog"
)

// stopEnrollmentApp ends the app as a restart does: nothing is cancelled. The next one has a
// new manager and finds what is stored.
func stopEnrollmentApp() {
	cloudEnrollment.mu.Lock()
	if cloudEnrollment.removal != nil {
		cloudEnrollment.removal.Stop()
	}
	cloudEnrollment.leftover = false
	if cloudEnrollment.current != nil {
		cloudEnrollment.current.cancel()
		cloudEnrollment.current = nil
	}
	cloudEnrollment.mu.Unlock()
	cloudEnrollment.wg.Wait()
	cloudEnrollment.withdrawals.Wait()
	cloudEnrollment = cloudEnrollmentManager{}
}

func restartEnrollmentApp() {
	stopEnrollmentApp()
	cloudEnrollment.resume()
}

func startStoredEnrollment(t *testing.T) storedCloudEnrollment {
	t.Helper()
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	stored, ok := loadStoredCloudEnrollment()
	if !ok {
		t.Fatal("the enrollment is not stored")
	}
	return stored
}

func expectNoStoredEnrollment(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(cloudEnrollmentPath))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("%s is left", entries[0].Name())
	}
}

// setAnswers replaces what the cloud answers to the polls from now on.
func (f *fakeEnrollmentCloud) setAnswers(answers []fakeEnrollmentAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = answers
}

func rebootForTest(t *testing.T) {
	t.Helper()
	previousNative, previousCommand := nativeInstance, rebootCommand
	t.Cleanup(func() { nativeInstance, rebootCommand = previousNative, previousCommand })
	nativeInstance = &native.EmptyNativeInterface{}
	rebootCommand = func(...string) error { return errors.New("this test does not reboot") }
	if err := hwReboot(true, nil, 0); err == nil {
		t.Fatal("the test rebooted the machine")
	}
}

func TestCloudEnrollmentGoesOnAfterARestart(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	f.lifetime = 48 * time.Hour
	cloudEnrollmentIntervalUnit = time.Millisecond
	fakeEnrollmentCapture(t, enrollmentTestJPEG(t, 320, 180, false), nil)

	stored := startStoredEnrollment(t)
	before := rpcGetCloudEnrollmentState()
	if !before.ScreenSent {
		t.Fatal("the test sent no image")
	}
	info, err := os.Stat(cloudEnrollmentPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the file has mode %v, %v", info.Mode(), err)
	}

	restartEnrollmentApp()
	after := rpcGetCloudEnrollmentState()
	if after.Status != CloudEnrollmentPending || after.UserCode != before.UserCode || !after.ScreenSent ||
		after.ExpiresAt == nil || !after.ExpiresAt.Equal(*before.ExpiresAt) {
		t.Fatalf("the state is %+v, want %+v", after, before)
	}
	// Asking again gives the same code.
	if started, err := rpcStartCloudEnrollment(nil); err != nil || started.UserCode != before.UserCode {
		t.Fatalf("a start gave %+v, %v", started, err)
	}

	f.mu.Lock()
	polls := len(f.polls)
	f.mu.Unlock()
	f.setAnswers(approvedAnswer("issued-token", "client:subject"))
	waitForEnrollmentStatus(t, CloudEnrollmentApproved)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.starts) != 1 || len(f.polls) <= polls || f.polls[len(f.polls)-1]["secret"] != stored.Secret {
		t.Fatalf("the cloud got %d starts and %d polls", len(f.starts), len(f.polls))
	}
	if config.CloudToken != "issued-token" {
		t.Fatalf("token is %q", config.CloudToken)
	}
	expectNoStoredEnrollment(t)
}

func TestCloudEnrollmentFileGoesWithTheEnrollment(t *testing.T) {
	answer := func(status int, body map[string]any) func(*testing.T, *fakeEnrollmentCloud) {
		return func(t *testing.T, f *fakeEnrollmentCloud) {
			f.setAnswers([]fakeEnrollmentAnswer{{status, body}})
		}
	}
	for name, end := range map[string]struct {
		act  func(*testing.T, *fakeEnrollmentCloud)
		want CloudEnrollmentStatus
	}{
		"approved": {func(t *testing.T, f *fakeEnrollmentCloud) { f.setAnswers(approvedAnswer("token", "a:b")) }, CloudEnrollmentApproved},
		"rejected": {answer(http.StatusOK, map[string]any{"status": "rejected"}), CloudEnrollmentRejected},
		"unknown":  {answer(http.StatusNotFound, nil), CloudEnrollmentFailed},
		"cancelled": {func(*testing.T, *fakeEnrollmentCloud) {
			_ = rpcCancelCloudEnrollment()
		}, CloudEnrollmentIdle},
		"cancelled without the cloud": {func(t *testing.T, f *fakeEnrollmentCloud) {
			f.server.Close()
			_ = rpcCancelCloudEnrollment()
		}, CloudEnrollmentIdle},
		"cloud changed": {func(t *testing.T, f *fakeEnrollmentCloud) {
			if err := rpcSetCloudUrl("https://other.example.test", ""); err != nil {
				t.Fatal(err)
			}
		}, CloudEnrollmentIdle},
		"adopted": {func(t *testing.T, f *fakeEnrollmentCloud) {
			if err := adoptCloudRegistration("browser-token", "a:b", ""); err != nil {
				t.Fatal(err)
			}
		}, CloudEnrollmentIdle},
		"config reset": {func(t *testing.T, f *fakeEnrollmentCloud) {
			if err := resetConfig(); err != nil {
				t.Fatal(err)
			}
		}, CloudEnrollmentIdle},
		"factory reset": {func(*testing.T, *fakeEnrollmentCloud) { beginConfigDiscard()() }, CloudEnrollmentIdle},
	} {
		t.Run(name, func(t *testing.T) {
			f := setupCloudEnrollmentTest(t)
			startStoredEnrollment(t)
			end.act(t, f)
			waitForEnrollmentStatus(t, end.want)
			expectNoStoredEnrollment(t)
			restartEnrollmentApp()
			if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
				t.Fatalf("after a restart the state is %+v", state)
			}
		})
	}

	t.Run("expired", func(t *testing.T) {
		f := setupCloudEnrollmentTest(t)
		f.lifetime = 150 * time.Millisecond
		startStoredEnrollment(t)
		waitForEnrollmentStatus(t, CloudEnrollmentExpired)
		expectNoStoredEnrollment(t)
	})
	if !slices.Contains(factoryResetPaths, "/userdata/jetkvm/cloud-enrollment.json") {
		t.Error("the factory reset does not remove the file")
	}
}

func TestCloudEnrollmentDropsAStoredOneItCannotUse(t *testing.T) {
	change := func(change func(*storedCloudEnrollment)) func(*testing.T) {
		return func(t *testing.T) {
			stored, _ := loadStoredCloudEnrollment()
			change(&stored)
			if err := stored.write(); err != nil {
				t.Fatal(err)
			}
		}
	}
	edit := func(edit func(record string) string) func(*testing.T) {
		return func(t *testing.T) {
			data, err := os.ReadFile(cloudEnrollmentPath)
			if err == nil {
				err = os.WriteFile(cloudEnrollmentPath, []byte(edit(string(data))), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	replaceWith := func(replace func(target string) error) func(*testing.T) {
		return func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "target")
			err := os.Rename(cloudEnrollmentPath, target)
			if err == nil {
				err = replace(target)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, prepare := range map[string]func(*testing.T){
		"another cloud": func(*testing.T) { config.CloudURL = "https://other.example.test" },
		"adopted":       func(*testing.T) { config.CloudToken = "token" },
		"junk": func(t *testing.T) {
			if err := os.WriteFile(cloudEnrollmentPath, []byte(`{"secret":"leak-marker`), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"bad secret":          change(func(s *storedCloudEnrollment) { s.Secret = "leak-marker" }),
		"bad code":            change(func(s *storedCloudEnrollment) { s.UserCode = "leak-marker" }),
		"no expiry":           change(func(s *storedCloudEnrollment) { s.ExpiresAt = time.Time{} }),
		"another scheme":      change(func(s *storedCloudEnrollment) { s.CloudURL = "file:///leak-marker" }),
		"wait without an end": change(func(s *storedCloudEnrollment) { s.WaitMS = 5 }),
		"ended":               change(func(s *storedCloudEnrollment) { s.Ended = true }),
		"empty":               edit(func(string) string { return "" }),
		"unknown field":       edit(func(record string) string { return strings.Replace(record, "{", `{"leak-marker":1,`, 1) }),
		"more after it":       edit(func(record string) string { return record + "{}" }),
		"too large":           edit(func(record string) string { return record + strings.Repeat(" ", 64<<10) }),
		"link":                replaceWith(func(target string) error { return os.Symlink(target, cloudEnrollmentPath) }),
		"broken link":         replaceWith(func(target string) error { return os.Symlink(target+"-gone", cloudEnrollmentPath) }),
		"directory":           replaceWith(func(string) error { return os.Mkdir(cloudEnrollmentPath, 0o700) }),
		"pipe":                replaceWith(func(string) error { return syscall.Mkfifo(cloudEnrollmentPath, 0o600) }),
		"bad interval":        change(func(s *storedCloudEnrollment) { s.Interval = -1 }),
	} {
		t.Run(name, func(t *testing.T) {
			var logged lockedBuffer
			previousLogger := cloudLogger
			logger := zerolog.New(&logged).Level(zerolog.TraceLevel)
			cloudLogger = &logger
			t.Cleanup(func() { cloudLogger = previousLogger })
			f := setupCloudEnrollmentTest(t)
			startStoredEnrollment(t)
			stopEnrollmentApp()
			// What a write leaves that the power cut off.
			if err := os.WriteFile(filepath.Join(filepath.Dir(cloudEnrollmentPath), ".cloud-enrollment.json.123"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			prepare(t)
			before := f.pollCount()
			cloudEnrollment.resume()
			if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
				t.Fatalf("the state is %+v", state)
			}
			expectNoStoredEnrollment(t)
			cloudEnrollment.wg.Wait()
			if f.pollCount() != before {
				t.Fatal("the cloud was asked")
			}
			if strings.Contains(logged.String(), "leak-marker") {
				t.Fatalf("the log has the content of the file: %s", logged.String())
			}
		})
	}
}

// storeEnrollmentThatExpired leaves an enrollment in storage that is over by the clock.
func storeEnrollmentThatExpired(t *testing.T) {
	t.Helper()
	stored := startStoredEnrollment(t)
	stopEnrollmentApp()
	stored.ExpiresAt = time.Now().Add(-time.Hour)
	if err := stored.write(); err != nil {
		t.Fatal(err)
	}
}

func TestCloudEnrollmentStoredOneThatExpiredIsDropped(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	storeEnrollmentThatExpired(t)
	before := f.pollCount()
	cloudEnrollment.resume()
	waitForEnrollmentStatus(t, CloudEnrollmentExpired)
	expectPollEnded(t)
	expectNoStoredEnrollment(t)
	if f.pollCount() != before {
		t.Fatal("the cloud was asked for an enrollment that is over")
	}
}

func TestCloudEnrollmentWaitsForTheClock(t *testing.T) {
	setup := func(t *testing.T) (*fakeEnrollmentCloud, chan struct{}) {
		f := setupCloudEnrollmentTest(t)
		cloudEnrollmentIntervalUnit = time.Millisecond
		clockSet := make(chan struct{})
		cloudEnrollmentClockSet = func() bool {
			select {
			case <-clockSet:
				return true
			default:
				return false
			}
		}
		storeEnrollmentThatExpired(t)
		before := f.pollCount()
		cloudEnrollment.resume()
		deadline := time.Now().Add(5 * time.Second)
		for f.pollCount() < before+2 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentPending || f.pollCount() < before+2 {
			t.Fatalf("the state is %+v after %d polls", state, f.pollCount()-before)
		}
		return f, clockSet
	}
	t.Run("then it expires", func(t *testing.T) {
		_, clockSet := setup(t)
		close(clockSet)
		waitForEnrollmentStatus(t, CloudEnrollmentExpired)
		expectNoStoredEnrollment(t)
	})
	t.Run("the cloud decides", func(t *testing.T) {
		f, _ := setup(t)
		f.setAnswers(approvedAnswer("issued-token", "client:subject"))
		waitForEnrollmentStatus(t, CloudEnrollmentApproved)
	})
	t.Run("the cloud has dropped it", func(t *testing.T) {
		f, _ := setup(t)
		f.setAnswers([]fakeEnrollmentAnswer{{http.StatusNotFound, nil}})
		waitForEnrollmentStatus(t, CloudEnrollmentFailed)
		expectNoStoredEnrollment(t)
	})
	t.Run("a cancel is sent", func(t *testing.T) {
		f, _ := setup(t)
		cloudEnrollment.cancel()
		waitForWithdrawal(t, f)
	})
}

func TestCloudEnrollmentReboot(t *testing.T) {
	t.Run("a stored one goes on", func(t *testing.T) {
		f := setupCloudEnrollmentTest(t)
		startStoredEnrollment(t)
		rebootForTest(t)
		expectNoWithdrawal(t, f)
		restartEnrollmentApp()
		waitForEnrollmentStatus(t, CloudEnrollmentPending)
	})
	t.Run("before the app has read the file", func(t *testing.T) {
		setupCloudEnrollmentTest(t)
		startStoredEnrollment(t)
		stopEnrollmentApp()
		rebootForTest(t)
		cloudEnrollment.resume()
		waitForEnrollmentStatus(t, CloudEnrollmentPending)
	})
	t.Run("one that storage did not take is withdrawn", func(t *testing.T) {
		f := setupCloudEnrollmentTest(t)
		// The directory cannot be made, because a file has its name.
		blocked := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(blocked, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		cloudEnrollmentPath = filepath.Join(blocked, "cloud-enrollment.json")
		if _, err := rpcStartCloudEnrollment(nil); err != nil {
			t.Fatalf("a full disk stops the enrollment: %v", err)
		}
		waitForEnrollmentStatus(t, CloudEnrollmentPending)
		rebootForTest(t)
		expectOneWithdrawal(t, f)
	})
	t.Run("one of a pairing is withdrawn", func(t *testing.T) {
		h := setupPairingTest(t, "noPassword")
		h.expectPaired(h.complete(h.startProof()))
		rebootForTest(t)
		waitForWithdrawal(t, h.cloud)
	})
}

func TestCloudEnrollmentOfAPairingIsNotStored(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	h.expectPaired(h.complete(h.startProof()))
	expectNoStoredEnrollment(t)
	if code, isNew := cloudEnrollment.displayCode(); code != "" || isNew {
		t.Fatal("the display gets the code of a pairing")
	}
	restartEnrollmentApp()
	if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
		t.Fatalf("after a restart the state is %+v", state)
	}
}

func TestCloudEnrollmentOfAPairingStaysShort(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	h.cloud.lifetime = 48 * time.Hour
	if rec := h.complete(h.startProof()); rec.Code != http.StatusBadGateway {
		t.Fatalf("a pairing for two days answered %d", rec.Code)
	}
}

func TestCloudEnrollmentSecretStaysInItsFile(t *testing.T) {
	var logged lockedBuffer
	previousLogger := cloudLogger
	logger := zerolog.New(&logged).Level(zerolog.TraceLevel)
	cloudLogger = &logger
	t.Cleanup(func() { cloudLogger = previousLogger })

	setupCloudEnrollmentTest(t)
	started, err := rpcStartCloudEnrollment(nil)
	if err != nil {
		t.Fatal(err)
	}
	stored, _ := loadStoredCloudEnrollment()
	restartEnrollmentApp()
	if err := SaveConfig(); err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	answers, _ := json.Marshal([]any{started, rpcGetCloudEnrollmentState()})
	cloudEnrollment.cancel()
	cloudEnrollment.withdrawals.Wait()
	for where, text := range map[string]string{"the config": string(saved), "an RPC answer": string(answers), "the log": logged.String()} {
		if text == "" || strings.Contains(text, stored.Secret) {
			t.Errorf("%s has the secret, or nothing", where)
		}
	}
}

func TestCloudEnrollmentPollsSlowerWhenItIsNotNew(t *testing.T) {
	gaps := func(f *fakeEnrollmentCloud, from int) time.Duration {
		deadline := time.Now().Add(5 * time.Second)
		for f.pollCount() < from+2 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.pollTimes) < from+2 {
			t.Fatal("the polls stopped")
		}
		return f.pollTimes[from+1].Sub(f.pollTimes[from])
	}
	// The slow interval is 60 units.
	const unit = 5 * time.Millisecond
	setup := func(t *testing.T) *fakeEnrollmentCloud {
		f := setupCloudEnrollmentTest(t)
		cloudEnrollmentIntervalUnit = unit
		return f
	}
	t.Run("old", func(t *testing.T) {
		f := setup(t)
		cloudEnrollmentNewPeriod = 0
		startStoredEnrollment(t)
		if gap := gaps(f, 0); gap < 60*unit-unit {
			t.Fatalf("the polls are %s apart", gap)
		}
	})
	t.Run("resumed", func(t *testing.T) {
		f := setup(t)
		startStoredEnrollment(t)
		stopEnrollmentApp()
		before := f.pollCount()
		cloudEnrollment.resume()
		if gap := gaps(f, before); gap < 60*unit-unit {
			t.Fatalf("the polls are %s apart", gap)
		}
	})
	t.Run("refused as too many", func(t *testing.T) {
		f := setup(t)
		f.answers = []fakeEnrollmentAnswer{{http.StatusTooManyRequests, nil}, {http.StatusOK, map[string]any{"status": "pending"}}}
		startStoredEnrollment(t)
		if gap := gaps(f, 0); gap < 60*unit-unit {
			t.Fatalf("the poll after the refusal came %s later", gap)
		}
	})
	t.Run("told how long to wait", func(t *testing.T) {
		f := setup(t)
		f.retryAfter = "120"
		f.answers = []fakeEnrollmentAnswer{{http.StatusTooManyRequests, nil}, {http.StatusOK, map[string]any{"status": "pending"}}}
		startStoredEnrollment(t)
		if gap := gaps(f, 0); gap < 120*unit-unit {
			t.Fatalf("the poll after the refusal came %s later", gap)
		}
	})
	t.Run("the cloud asked for a longer interval", func(t *testing.T) {
		if got := cloudEnrollmentSlow(300 * cloudEnrollmentIntervalUnit); got != 300*cloudEnrollmentIntervalUnit {
			t.Fatalf("the interval is %s", got)
		}
	})
}

func TestCloudEnrollmentOutageIsOneWarning(t *testing.T) {
	var logged lockedBuffer
	previousLogger := cloudLogger
	logger := zerolog.New(&logged).Level(zerolog.WarnLevel)
	cloudLogger = &logger
	t.Cleanup(func() { cloudLogger = previousLogger })
	f := setupCloudEnrollmentTest(t)
	f.answers = []fakeEnrollmentAnswer{{http.StatusBadGateway, nil}}
	startStoredEnrollment(t)
	for f.pollCount() < 5 {
		time.Sleep(time.Millisecond)
	}
	if got := strings.Count(logged.String(), "poll refused"); got != 1 {
		t.Fatalf("%d warnings for one outage", got)
	}
}

func TestCloudEnrollmentHomeLine(t *testing.T) {
	const home = "Cloud code: BCDF-GHJK"
	previousIPv6 := homeInfoShowsIPv6
	t.Cleanup(func() { homeInfoShowsIPv6 = previousIPv6 })
	homeInfoShowsIPv6 = func() bool { return false }

	expect := func(t *testing.T, display *enrollmentDisplayNative, text string, macShown bool) {
		t.Helper()
		if got := display.label(cloudEnrollmentHomeLabel); got != text {
			t.Fatalf("the home screen has %q, want %q", got, text)
		}
		display.mu.Lock()
		defer display.mu.Unlock()
		if hidden := display.hidden[cloudEnrollmentHomeLabel]; hidden != (text == "") {
			t.Fatalf("the line is hidden: %v", hidden)
		}
		if hidden := display.hidden["home_info_mac_addr"]; hidden == macShown {
			t.Fatalf("the MAC address is hidden: %v", hidden)
		}
		if slices.ContainsFunc(display.logged, func(s string) bool { return strings.Contains(s, "BCDF") }) {
			t.Fatal("the code went through a call that logs its text")
		}
	}

	t.Run("while it is pending", func(t *testing.T) {
		_, display := setupCloudEnrollmentDisplayTest(t)
		updateCloudEnrollmentDisplay()
		expect(t, display, "", true)
		startEnrollmentOnDisplay(t)
		display.expect(t, cloudEnrollmentPage, "BCDF-GHJK")
		expect(t, display, home, true)
		display.setScreen("home_screen")
		updateCloudEnrollmentDisplay()
		display.expect(t, "home_screen", "BCDF-GHJK")
		expect(t, display, home, true)
		homeInfoShowsIPv6 = func() bool { return true }
		updateCloudEnrollmentDisplay()
		expect(t, display, home, false)
		cloudEnrollment.cancel()
		updateCloudEnrollmentDisplay()
		expect(t, display, "", true)
	})
	t.Run("the page does not stay", func(t *testing.T) {
		_, display := setupLiveCloudEnrollmentDisplayTest(t)
		homeInfoShowsIPv6 = func() bool { return false }
		cloudEnrollmentNewPeriod = time.Second
		if _, err := rpcStartCloudEnrollment(nil); err != nil {
			t.Fatal(err)
		}
		display.expectSoon(t, cloudEnrollmentPage, "BCDF-GHJK")
		display.expectSoon(t, "no_network_screen", "")
		expect(t, display, home, true)
		if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentPending {
			t.Fatalf("the state is %+v", state)
		}
	})
	t.Run("after a restart", func(t *testing.T) {
		_, display := setupCloudEnrollmentDisplayTest(t)
		startStoredEnrollment(t)
		restartEnrollmentApp()
		updateCloudEnrollmentDisplay()
		display.expect(t, "no_network_screen", "")
		expect(t, display, home, true)
	})
	t.Run("not for a pairing", func(t *testing.T) {
		h, display := setupPairingDisplayTest(t, "noPassword")
		h.expectPaired(h.complete(h.startProof()))
		updateCloudEnrollmentDisplay()
		expect(t, display, "", true)
	})
}

// A cloud that is not there does not hold a cancel after a restart.
func TestCloudEnrollmentCancelAfterARestart(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	startStoredEnrollment(t)
	restartEnrollmentApp()
	other := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(other.Close)
	if err := rpcSetCloudUrl(other.URL, ""); err != nil {
		t.Fatal(err)
	}
	expectNoStoredEnrollment(t)
	expectOneWithdrawal(t, f)
}

func TestCloudEnrollmentStartWaitsAsLongAsTheCloudSays(t *testing.T) {
	f := setupCloudEnrollmentTest(t)
	cloudEnrollmentIntervalUnit = time.Millisecond
	f.startStatus, f.retryAfter = http.StatusTooManyRequests, "500"
	starts := func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.starts)
	}
	for range 3 {
		if _, err := rpcStartCloudEnrollment(nil); err == nil || !strings.Contains(err.Error(), "status 429, try again in 1 min") {
			t.Fatalf("the refused start gave %v", err)
		}
	}
	if got := starts(); got != 1 {
		t.Fatalf("the cloud was asked %d times", got)
	}

	f.mu.Lock()
	f.startStatus = http.StatusCreated
	f.mu.Unlock()
	// Another cloud has not refused anything.
	config.CloudURL = f.server.URL + "/."
	if _, err := rpcStartCloudEnrollment(nil); err == nil || strings.Contains(err.Error(), "429") {
		t.Fatalf("another cloud gave %v", err)
	}
	config.CloudURL = f.server.URL
	time.Sleep(550 * time.Millisecond)
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatalf("the start after the wait gave %v", err)
	}
}

func TestCloudEnrollmentRetryAfter(t *testing.T) {
	for header, want := range map[string]int64{
		"": 0, "junk": 0, "-5": 0, "0": 0, "90": 90, "7200": 7200, "604800": 604800, "99999999999999999999": 0,
		"9999999999": cloudEnrollmentMaxRetryAfter, "Fri, 02 Jan 2026 05:04:05 GMT": 7200, "Fri, 02 Jan 2026 01:04:05 GMT": 0,
	} {
		resp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{
			// The clock of the cloud, not the one of the device.
			"Retry-After": {header}, "Date": {"Fri, 02 Jan 2026 03:04:05 GMT"},
		}}
		if got := cloudEnrollmentRetryAfter(resp); got != time.Duration(want)*cloudEnrollmentIntervalUnit {
			t.Errorf("%q is %s", header, got)
		}
		resp.StatusCode = http.StatusOK
		if got := cloudEnrollmentRetryAfter(resp); got != 0 {
			t.Errorf("%q without a refusal is %s", header, got)
		}
	}
}

// blockRemoval makes storage refuse to unlink the record and, unless it can be overwritten, to
// change it. It returns what undoes that.
func blockRemoval(t *testing.T, overwritable bool) func() {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root is not refused anything")
	}
	dir := filepath.Dir(cloudEnrollmentPath)
	chmod := func(path string, mode os.FileMode) {
		if err := os.Chmod(path, mode); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	}
	if !overwritable {
		chmod(cloudEnrollmentPath, 0o400)
	}
	chmod(dir, 0o500)
	undo := func() {
		chmod(dir, 0o700)
		chmod(cloudEnrollmentPath, 0o600)
	}
	t.Cleanup(undo)
	return undo
}

func TestCloudEnrollmentThatEndedDoesNotComeBack(t *testing.T) {
	ends := map[string]func(t *testing.T, f *fakeEnrollmentCloud) error{
		"cancel": func(*testing.T, *fakeEnrollmentCloud) error { return rpcCancelCloudEnrollment() },
		"cloud URL change": func(*testing.T, *fakeEnrollmentCloud) error {
			return rpcSetCloudUrl("https://other.example.test", "")
		},
		"rejected": func(t *testing.T, f *fakeEnrollmentCloud) error {
			f.setAnswers([]fakeEnrollmentAnswer{{http.StatusOK, map[string]any{"status": "rejected"}}})
			waitForEnrollmentStatus(t, CloudEnrollmentRejected)
			return cloudEnrollment.leftoverError()
		},
		"approved": func(t *testing.T, f *fakeEnrollmentCloud) error {
			f.setAnswers(approvedAnswer("token", "a:b"))
			waitForEnrollmentStatus(t, CloudEnrollmentApproved)
			return cloudEnrollment.leftoverError()
		},
		"gone at the cloud": func(t *testing.T, f *fakeEnrollmentCloud) error {
			f.setAnswers([]fakeEnrollmentAnswer{{http.StatusNotFound, nil}})
			waitForEnrollmentStatus(t, CloudEnrollmentFailed)
			return cloudEnrollment.leftoverError()
		},
		"expired": func(t *testing.T, f *fakeEnrollmentCloud) error {
			waitForEnrollmentStatus(t, CloudEnrollmentExpired)
			return cloudEnrollment.leftoverError()
		},
		"reset": func(t *testing.T, f *fakeEnrollmentCloud) error {
			if err := resetConfig(); err != nil {
				t.Error(err)
			}
			return cloudEnrollment.leftoverError()
		},
	}
	// The settings of the first enrollment, so that nothing but the record keeps it away.
	restart := func(cloud string) {
		stopEnrollmentApp()
		config = &Config{CloudURL: cloud}
		cloudEnrollment.resume()
	}
	start := func(t *testing.T, name string) *fakeEnrollmentCloud {
		f := setupCloudEnrollmentTest(t)
		f.dropCancels = true
		if name == "expired" {
			f.lifetime = 300 * time.Millisecond
		}
		startStoredEnrollment(t)
		return f
	}
	for name, end := range ends {
		t.Run(name+", overwritten", func(t *testing.T) {
			f := start(t, name)
			undo := blockRemoval(t, true)
			if err := end(t, f); err != nil {
				t.Fatalf("the record was overwritten, but the end gave %v", err)
			}
			data, err := os.ReadFile(cloudEnrollmentPath)
			if err != nil || string(data) != `{"ended":true}` {
				t.Fatalf("the record is %q, %v", data, err)
			}
			undo()
			restart(f.server.URL)
			if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
				t.Fatalf("after a restart the state is %+v", state)
			}
			expectNoStoredEnrollment(t)
		})
		t.Run(name+", tried again", func(t *testing.T) {
			f := start(t, name)
			cloudEnrollmentRemovalRetry = 20 * time.Millisecond
			undo := blockRemoval(t, false)
			if err := end(t, f); !errors.Is(err, errCloudEnrollmentLeftover) {
				t.Fatalf("the end gave %v", err)
			}
			time.Sleep(50 * time.Millisecond)
			undo()
			deadline := time.Now().Add(5 * time.Second)
			for cloudEnrollment.leftoverError() != nil && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			expectNoStoredEnrollment(t)
			restart(f.server.URL)
			if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
				t.Fatalf("after a restart the state is %+v", state)
			}
		})
	}
	t.Run("a new enrollment is not removed", func(t *testing.T) {
		start(t, "")
		cloudEnrollmentRemovalRetry = 50 * time.Millisecond
		undo := blockRemoval(t, false)
		if err := rpcCancelCloudEnrollment(); !errors.Is(err, errCloudEnrollmentLeftover) {
			t.Fatalf("the cancel gave %v", err)
		}
		undo()
		stored := startStoredEnrollment(t)
		time.Sleep(100 * time.Millisecond)
		if now, ok := loadStoredCloudEnrollment(); !ok || now.Secret != stored.Secret {
			t.Fatal("the retry removed the new enrollment")
		}
	})
	t.Run("a removal that is not flushed", func(t *testing.T) {
		start(t, "")
		dir := filepath.Dir(cloudEnrollmentPath)
		failFlushes(t, func(flushed string) bool { return flushed == dir })
		// The mark is in the file, whether or not its name goes.
		if err := rpcCancelCloudEnrollment(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCloudEnrollmentThatTheDeviceRefusesIsWithdrawn(t *testing.T) {
	t.Run("too long", func(t *testing.T) {
		f := setupCloudEnrollmentTest(t)
		f.lifetime = 8 * 24 * time.Hour
		if _, err := rpcStartCloudEnrollment(nil); err == nil {
			t.Fatal("the device took it")
		}
		waitForWithdrawal(t, f)
	})
	t.Run("not readable", func(t *testing.T) {
		f := setupCloudEnrollmentTest(t)
		f.startRaw = "{"
		if _, err := rpcStartCloudEnrollment(nil); err == nil {
			t.Fatal("the device took it")
		}
		waitForWithdrawal(t, f)
	})
	t.Run("too long for a pairing", func(t *testing.T) {
		h := setupPairingTest(t, "noPassword")
		h.cloud.lifetime = 48 * time.Hour
		if rec := h.complete(h.startProof()); rec.Code != http.StatusBadGateway {
			t.Fatalf("the pairing answered %d", rec.Code)
		}
		waitForWithdrawal(t, h.cloud)
	})
	t.Run("15 minutes for a pairing", func(t *testing.T) {
		h := setupPairingTest(t, "noPassword")
		h.cloud.lifetime = 15 * time.Minute
		h.expectPaired(h.complete(h.startProof()))
		expectNoWithdrawal(t, h.cloud)
	})
}

func TestCloudEnrollmentLifetimeBoundary(t *testing.T) {
	const limit = 7*24*time.Hour + time.Hour
	for name, over := range map[string]time.Duration{"below": -time.Minute, "above": time.Minute} {
		t.Run(name, func(t *testing.T) {
			f := setupCloudEnrollmentTest(t)
			f.expiresAt = time.Now().Add(limit + over)
			if _, err := rpcStartCloudEnrollment(nil); (err != nil) != (over > 0) {
				t.Fatalf("the start gave %v", err)
			}
		})
		t.Run(name+", from storage", func(t *testing.T) {
			f := setupCloudEnrollmentTest(t)
			stored := startStoredEnrollment(t)
			stopEnrollmentApp()
			stored.ExpiresAt = time.Now().Add(limit + over)
			if err := stored.write(); err != nil {
				t.Fatal(err)
			}
			// A clock that is not set cannot tell.
			clockSet := make(chan struct{})
			cloudEnrollmentClockSet = func() bool {
				select {
				case <-clockSet:
					return true
				default:
					return false
				}
			}
			cloudEnrollmentIntervalUnit = time.Millisecond
			cloudEnrollment.resume()
			time.Sleep(50 * time.Millisecond)
			if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentPending {
				t.Fatalf("without a clock the state is %+v", state)
			}
			close(clockSet)
			if over < 0 {
				time.Sleep(150 * time.Millisecond)
				waitForEnrollmentStatus(t, CloudEnrollmentPending)
				return
			}
			waitForEnrollmentStatus(t, CloudEnrollmentFailed)
			expectNoStoredEnrollment(t)
			waitForWithdrawal(t, f)
		})
	}
}

func TestCloudEnrollmentRefusedDuringAReset(t *testing.T) {
	reboot := func(t *testing.T, during func()) {
		previousNative, previousCommand := nativeInstance, rebootCommand
		t.Cleanup(func() { nativeInstance, rebootCommand = previousNative, previousCommand })
		nativeInstance = &native.EmptyNativeInterface{}
		rebootCommand = func(...string) error { during(); return errors.New("this test does not reboot") }
		if err := hwReboot(true, nil, 0); err == nil {
			t.Fatal("the test rebooted the machine")
		}
	}
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	if err := resetConfig(); err != nil {
		t.Fatal(err)
	}
	h.config("noPassword")
	refused := func() {
		if _, err := rpcStartCloudEnrollment(nil); !errors.Is(err, errCloudEnrollmentResetting) {
			t.Errorf("a start during the reset gave %v", err)
		}
		expectRefusal(t, h.send(http.MethodPost, "/cloud/pairing/start", "{}"), http.StatusConflict, "pending")
		expectRefusal(t, h.complete(proof), http.StatusConflict, "pending")
		if _, err := os.Stat(cloudEnrollmentPath); !errors.Is(err, os.ErrNotExist) {
			t.Error("an enrollment is stored")
		}
	}
	refused()
	reboot(t, refused)

	// The reboot failed: the device goes on.
	config.CloudURL = h.cloud.server.URL
	startStoredEnrollment(t)
}

func TestCloudEnrollmentTakesNewOnesAfterAFailedReset(t *testing.T) {
	setupCloudEnrollmentTest(t)
	working := configPath
	configPath = filepath.Join(t.TempDir(), "gone", "kvm_config.json")
	before := config
	if err := resetConfig(); err == nil {
		t.Fatal("the reset worked")
	}
	config, configPath = before, working
	startStoredEnrollment(t)
}

func TestCloudEnrollmentWaitOutlivesARestart(t *testing.T) {
	// The wait is 400 units, the usual one after a restart at most 65.
	setup := func(t *testing.T) (*fakeEnrollmentCloud, time.Time) {
		f := setupCloudEnrollmentTest(t)
		cloudEnrollmentIntervalUnit = 2 * time.Millisecond
		f.retryAfter = "400"
		f.answers = []fakeEnrollmentAnswer{{http.StatusTooManyRequests, nil}, {http.StatusOK, map[string]any{"status": "pending"}}}
		startStoredEnrollment(t)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if stored, _ := loadStoredCloudEnrollment(); stored.WaitMS > 0 {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f, f.pollTimes[0]
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("the wait is not stored")
		return nil, time.Time{}
	}
	expectWait := func(t *testing.T, f *fakeEnrollmentCloud, from time.Time) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for f.pollCount() < 2 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.pollTimes) < 2 {
			t.Fatal("the device does not poll any more")
		}
		if gap := f.pollTimes[1].Sub(from); gap < 795*time.Millisecond {
			t.Fatalf("the next poll came after %s", gap)
		}
	}
	t.Run("by the clock", func(t *testing.T) {
		f, refusedAt := setup(t)
		restartEnrollmentApp()
		expectWait(t, f, refusedAt)
		// It is over, so the next restart does not wait again.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if stored, _ := loadStoredCloudEnrollment(); stored.WaitMS == 0 {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("the wait stays in storage")
	})
	t.Run("without a clock", func(t *testing.T) {
		f, _ := setup(t)
		cloudEnrollmentClockSet = func() bool { return false }
		restarted := time.Now()
		restartEnrollmentApp()
		expectWait(t, f, restarted)
	})
}

func TestCloudEnrollmentErrorsHaveNoTextOfTheRedirect(t *testing.T) {
	var logged lockedBuffer
	previousLogger := cloudLogger
	logger := zerolog.New(&logged).Level(zerolog.TraceLevel)
	cloudLogger = &logger
	t.Cleanup(func() { cloudLogger = previousLogger })

	f := setupCloudEnrollmentTest(t)
	redirect := func(to string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.redirectTo = to
	}
	redirect("https://leak-marker.example.test/leak-marker?leak-marker")
	_, err := rpcStartCloudEnrollment(nil)
	if err == nil || strings.Contains(err.Error(), "leak-marker") || !strings.HasPrefix(err.Error(), "failed to reach the cloud") {
		t.Fatalf("the start gave %v", err)
	}
	redirect("")
	startStoredEnrollment(t)
	redirect("https://leak-marker.example.test/")
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logged.String(), "poll failed") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cloudEnrollment.cancel()
	cloudEnrollment.withdrawals.Wait()
	cloudEnrollment.wg.Wait()
	if text := logged.String(); !strings.Contains(text, "poll failed") || strings.Contains(text, "leak-marker") {
		t.Fatalf("the log is %s", text)
	}
}

func TestCloudEnrollmentResumedPollsAreSpread(t *testing.T) {
	for _, seconds := range []time.Duration{5, 60, 120, 300} {
		interval := seconds * time.Second
		first, last := time.Duration(1<<62), time.Duration(0)
		for range 500 {
			delay := resumedPollDelay(interval)
			first, last = min(first, delay), max(last, delay)
		}
		if first < interval || last-first < interval*8/10 {
			t.Errorf("at %s the first polls come from %s to %s", interval, first, last)
		}
	}
}

func TestCloudEnrollmentOfAPairingHasNoCodeInTheState(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	h.expectPaired(h.complete(h.startProof()))
	data, err := json.Marshal(rpcGetCloudEnrollmentState())
	if err != nil || !strings.Contains(string(data), `"byPairing":true`) || strings.Contains(string(data), "userCode") {
		t.Fatalf("the state is %s, %v", data, err)
	}
}

func TestCloudEnrollmentHomeLineOnAnUprightDisplay(t *testing.T) {
	_, display := setupLiveCloudEnrollmentDisplayTest(t)
	config.DisplayRotation = "270"
	startStoredEnrollment(t)
	expect := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for display.label(cloudEnrollmentHomeLabel) != want && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if got := display.label(cloudEnrollmentHomeLabel); got != want {
			t.Fatalf("the home screen has %q, want %q", got, want)
		}
	}
	expect("Cloud code: BCDF-GHJK")
	for rotation, want := range map[string]string{"0": "Code BCDF-GHJK", "90": "Cloud code: BCDF-GHJK", "180": "Code BCDF-GHJK"} {
		if err := rpcSetDisplayRotation(DisplayRotationSettings{Rotation: rotation}); err != nil {
			t.Fatal(err)
		}
		expect(want)
	}
}
