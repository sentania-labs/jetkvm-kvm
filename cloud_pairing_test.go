package kvm

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jetkvm/kvm/internal/native"
	"github.com/rs/zerolog"
	"golang.org/x/crypto/bcrypt"
)

const (
	pairingTestPassword = "correct horse"
	pairingOldAPI       = "https://old-api.example"
	pairingOldApp       = "https://old-app.example"
	pairingNewApp       = "https://app.example.com"
	pairingTestNonce    = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
)

// pairingTest is a device that a cloud pairs. The cloud serves TLS with a CA of its own.
type pairingTest struct {
	t       *testing.T
	cloud   *fakeEnrollmentCloud
	server  *httptest.Server
	ca      *testCert
	handler http.Handler
	ahead   atomic.Int64
}

func setupPairingTest(t *testing.T, authMode string) *pairingTest {
	t.Helper()
	h := &pairingTest{t: t, cloud: setupCloudEnrollmentTest(t)}

	h.ca = newTestCert(t, "pairing test CA", true, nil)
	h.server = httptest.NewUnstartedServer(h.cloud.server.Config.Handler)
	h.serve(newTestCert(t, "cloud", false, h.ca))

	h.config(authMode)
	previousCA, previousLimiter, previousNow := extraCAPath, passwordRateLimiter, cloudPairingNow
	previousLifetime := cloudPairingLifetime
	previousStarts := cloudPairingStartsPath
	extraCAPath = filepath.Join(t.TempDir(), "extra-ca.pem")
	cloudPairingStartsPath = filepath.Join(t.TempDir(), "starts.json")
	passwordRateLimiter = NewRateLimiter()
	cloudPairingNow = func() time.Time { return time.Now().Add(time.Duration(h.ahead.Load())) }
	resetPairing()
	t.Cleanup(func() {
		cloudPairing.cancel()
		cloudEnrollment.cancel()
		cloudEnrollment.wg.Wait()
		cloudEnrollment.withdrawals.Wait()
		h.server.Close()
		resetPairing()
		pairedCloudTransport.Store(nil)
		passwordRateLimiter.Stop()
		extraCAPath, passwordRateLimiter, cloudPairingNow = previousCA, previousLimiter, previousNow
		cloudPairingLifetime, cloudPairingStartsPath = previousLifetime, previousStarts
	})
	h.handler = setupRouter()
	return h
}

func resetPairing() {
	cloudPairing.cancel()
	cloudPairing.mu.Lock()
	defer cloudPairing.mu.Unlock()
	cloudPairing.session, cloudPairing.operation = nil, nil
	cloudPairing.starts, cloudPairing.startsLoaded = nil, false
}

func (h *pairingTest) serve(cert *testCert) {
	h.server.TLS = serverTLS(cert)
	h.server.Config.ErrorLog = quietLog()
	h.server.StartTLS()
}

func (h *pairingTest) config(authMode string) {
	config.LocalAuthMode = authMode
	config.CloudURL, config.CloudAppURL = pairingOldAPI, pairingOldApp
	config.ExtraHostnames = []string{"example.com"}
	if authMode == "password" {
		hash, err := bcrypt.GenerateFromPassword([]byte(pairingTestPassword), bcrypt.MinCost)
		if err != nil {
			h.t.Fatal(err)
		}
		config.HashedPassword = string(hash)
	}
	if err := SaveConfig(); err != nil {
		h.t.Fatal(err)
	}
}

func (h *pairingTest) send(method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, req)
	return rec
}

func (h *pairingTest) info() string {
	h.t.Helper()
	rec := h.send(http.MethodGet, "/cloud/pairing", "")
	if rec.Code != http.StatusOK {
		h.t.Fatalf("GET /cloud/pairing answered %d", rec.Code)
	}
	return rec.Body.String()
}

func (h *pairingTest) start() CloudPairingStart {
	h.t.Helper()
	rec := h.send(http.MethodPost, "/cloud/pairing/start", "{}")
	if rec.Code != http.StatusCreated {
		h.t.Fatalf("start answered %d %s", rec.Code, rec.Body)
	}
	var started CloudPairingStart
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		h.t.Fatal(err)
	}
	return started
}

// body is a complete request with everything right. change is applied to it, nil removes.
func (h *pairingTest) body(change map[string]any) string {
	fields := map[string]any{
		"cloudApiUrl":  h.server.URL,
		"cloudAppUrl":  pairingNewApp,
		"pairingNonce": pairingTestNonce,
		"extraCaPem":   string(h.ca.pem),
	}
	for key, value := range change {
		fields[key] = value
		if value == nil {
			delete(fields, key)
		}
	}
	data, err := json.Marshal(fields)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(data)
}

func (h *pairingTest) complete(change map[string]any) *httptest.ResponseRecorder {
	return h.send(http.MethodPost, "/cloud/pairing/complete", h.body(change))
}

// startProof starts a pairing and returns the fields that prove it.
func (h *pairingTest) startProof() map[string]any {
	started := h.start()
	return map[string]any{"pairingId": started.PairingID, "code": rpcGetCloudPairingState().Code}
}

func with(fields map[string]any, more map[string]any) map[string]any {
	all := map[string]any{}
	for key, value := range fields {
		all[key] = value
	}
	for key, value := range more {
		all[key] = value
	}
	return all
}

func expectRefusal(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var body struct{ Error string }
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != status || body.Error != code {
		t.Fatalf("answered %d %s, want %d %s", rec.Code, rec.Body, status, code)
	}
	for _, secret := range []string{GetDeviceID(), rpcGetCloudPairingState().Code} {
		if secret != "" && strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("a refusal tells %q: %s", secret, rec.Body)
		}
	}
}

// deviceFiles is what a pairing stores: the config file, the extra CA file, and whatever is
// next to them.
func deviceFiles(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, dir := range []string{filepath.Dir(configPath), filepath.Dir(extraCAPath)} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			data, _ := os.ReadFile(filepath.Join(dir, entry.Name()))
			files[entry.Name()] = string(data)
		}
	}
	return files
}

// expectUntouched runs act and fails when the config or a file is different after it.
func (h *pairingTest) expectUntouched(act func()) {
	h.t.Helper()
	files, before := deviceFiles(h.t), *config
	act()
	if after := *config; !reflect.DeepEqual(before, after) {
		h.t.Fatalf("the config changed from %+v to %+v", before, after)
	}
	if after := deviceFiles(h.t); !reflect.DeepEqual(files, after) {
		h.t.Fatalf("the files changed from %v to %v", files, after)
	}
	if pairedCloudTransport.Load() != nil {
		h.t.Fatal("the pushed CA is trusted")
	}
}

func (h *pairingTest) expectPaired(rec *httptest.ResponseRecorder) {
	h.t.Helper()
	if rec.Code != http.StatusOK {
		h.t.Fatalf("complete answered %d %s", rec.Code, rec.Body)
	}
	var result map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		h.t.Fatal(err)
	}
	if len(result) != 3 || result["deviceId"] != GetDeviceID() || result["userCode"] != "BCDF-GHJK" || result["expiresAt"] == "" {
		h.t.Fatalf("complete answered %v", result)
	}
	saved := savedEnrollmentConfig(h.t)
	if saved.CloudURL != h.server.URL || saved.CloudAppURL != pairingNewApp || config.CloudURL != h.server.URL {
		h.t.Fatalf("the cloud %q %q is stored", saved.CloudURL, saved.CloudAppURL)
	}
}

func TestCloudPairingInfo(t *testing.T) {
	for mode, want := range map[string]string{
		"noPassword": `{"supported":true,"authMode":"noPassword","adopted":false,"pending":false}`,
		"password":   `{"supported":true,"authMode":"password","adopted":false,"pending":false}`,
		"":           `{"supported":true,"authMode":"","adopted":false,"pending":false}`,
	} {
		t.Run("mode "+mode, func(t *testing.T) {
			if got := setupPairingTest(t, mode).info(); got != want {
				t.Errorf("%s, want %s", got, want)
			}
		})
	}
	h := setupPairingTest(t, "noPassword")
	h.start()
	if got := h.info(); !strings.Contains(got, `"pending":true`) {
		t.Errorf("with a pairing: %s", got)
	}
	config.CloudToken = "token"
	if got := h.info(); !strings.Contains(got, `"adopted":true`) {
		t.Errorf("adopted: %s", got)
	}
}

func TestCloudPairingInfoReportsAPendingEnrollment(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	config.CloudURL = h.cloud.server.URL
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	if got := h.info(); !strings.Contains(got, `"pending":true`) {
		t.Fatalf("info is %s", got)
	}
	expectRefusal(t, h.send(http.MethodPost, "/cloud/pairing/start", "{}"), 409, "pending")
	expectRefusal(t, h.complete(map[string]any{"pairingId": "x", "code": "y"}), 409, "pending")
}

func TestCloudPairingStartKeepsTheCodeOnTheDevice(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	h.expectUntouched(func() {
		rec := h.send(http.MethodPost, "/cloud/pairing/start", "{}")
		var answer map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &answer)
		if rec.Code != http.StatusCreated || len(answer) != 2 || answer["pairingId"] == "" {
			t.Fatalf("start answered %d %s", rec.Code, rec.Body)
		}
		state := rpcGetCloudPairingState()
		if !regexp.MustCompile(`^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$`).MatchString(state.Code) {
			t.Fatalf("the code is %q", state.Code)
		}
		if strings.Contains(rec.Body.String(), state.Code) || strings.Contains(h.info(), state.Code) {
			t.Fatal("a route tells the code")
		}
		if state.Status != "pending" || state.AskedBy != "192.0.2.1" {
			t.Fatalf("the state is %+v", state)
		}
		if left := time.Until(*state.ExpiresAt); left < 9*time.Minute || left > 10*time.Minute {
			t.Fatalf("the code lives %s", left)
		}
	})
}

func TestCloudPairingCodesDiffer(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		code, err := newCloudPairingCode()
		if err != nil || !cloudEnrollmentUserCode.MatchString(code) || seen[code] {
			t.Fatalf("code %q, error %v, seen before %v", code, err, seen[code])
		}
		seen[code] = true
	}
}

func TestCloudPairingCompleteWithTheCode(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	h.expectPaired(h.complete(h.startProof()))
	if data, _ := os.ReadFile(extraCAPath); string(data) != string(h.ca.pem) {
		t.Fatalf("the extra CA file has %q", data)
	}
	if rpcGetCloudPairingState().Status != "idle" || len(deviceFiles(t)) != 2 {
		t.Fatalf("left behind: %+v, %v", rpcGetCloudPairingState(), deviceFiles(t))
	}

	// The enrollment goes on over TLS with the new CA, and ends as any other.
	h.cloud.mu.Lock()
	h.cloud.answers = approvedAnswer("issued-token", "client:subject")
	h.cloud.mu.Unlock()
	waitForEnrollmentStatus(t, CloudEnrollmentApproved)
	if config.CloudToken != "issued-token" {
		t.Fatalf("the token is %q", config.CloudToken)
	}
	expectRefusal(t, h.send(http.MethodPost, "/cloud/pairing/start", "{}"), 409, "adopted")
	expectRefusal(t, h.complete(nil), 409, "adopted")
}

func TestCloudPairingTakesTheCodeAsTyped(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	proof["code"] = " " + strings.ToLower(strings.ReplaceAll(proof["code"].(string), "-", " "))
	h.expectPaired(h.complete(proof))
}

func TestCloudPairingCompleteWithoutACA(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	h.expectUntouched(func() {
		expectRefusal(t, h.complete(with(proof, map[string]any{"extraCaPem": nil})), 502, "cloud_tls")
	})

	// The app trusts the cloud already: nothing but the URLs is stored.
	previous := http.DefaultTransport
	pool := h.ca.cert
	transport := previous.(*http.Transport).Clone()
	http.DefaultTransport = transport
	t.Cleanup(func() {
		cloudEnrollment.cancel()
		cloudEnrollment.wg.Wait()
		cloudEnrollment.withdrawals.Wait()
		http.DefaultTransport = previous
	})
	useRootPoolForDefaultTransport(certPool(pool))
	h.expectPaired(h.complete(with(proof, map[string]any{"extraCaPem": nil})))
	if _, err := os.Stat(extraCAPath); !errors.Is(err, os.ErrNotExist) || pairedCloudTransport.Load() != nil {
		t.Fatalf("a CA was stored: %v", err)
	}
}

func TestCloudPairingCompleteWithThePassword(t *testing.T) {
	h := setupPairingTest(t, "password")
	h.expectUntouched(func() {
		expectRefusal(t, h.complete(map[string]any{"password": pairingTestPassword, "setLocalPassword": "another password"}), 422, "already_set_up")
	})
	h.expectPaired(h.complete(map[string]any{"password": pairingTestPassword}))
	if config.LocalAuthMode != "password" || bcrypt.CompareHashAndPassword([]byte(config.HashedPassword), []byte(pairingTestPassword)) != nil {
		t.Fatal("the pairing changed the local password")
	}
}

func TestCloudPairingWithAPasswordGivesNothingWithoutIt(t *testing.T) {
	h := setupPairingTest(t, "password")
	h.expectUntouched(func() {
		expectRefusal(t, h.send(http.MethodPost, "/cloud/pairing/start", "{}"), 403, "password_required")
		if state := rpcGetCloudPairingState(); state.Status != "idle" {
			t.Fatalf("a code is up: %+v", state)
		}
		expectRefusal(t, h.complete(map[string]any{"cloudApiUrl": "http://not-checked"}), 403, "wrong_proof")
		expectRefusal(t, h.complete(map[string]any{"password": "wrong", "extraCaPem": "junk"}), 403, "wrong_proof")
		if len(h.cloud.starts) != 0 {
			t.Fatal("the cloud was asked")
		}
	})
}

// The login and the pairing share one count, in both directions.
func TestCloudPairingPasswordSharesTheLoginLimit(t *testing.T) {
	login := func(h *pairingTest, password string) int {
		return h.send(http.MethodPost, "/auth/login-local", `{"password":"`+password+`"}`).Code
	}
	h := setupPairingTest(t, "password")
	for range 3 {
		expectRefusal(t, h.complete(map[string]any{"password": "wrong"}), 403, "wrong_proof")
	}
	for range 2 {
		if code := login(h, "wrong"); code != http.StatusUnauthorized {
			t.Fatalf("login answered %d", code)
		}
	}
	rec := h.complete(map[string]any{"password": pairingTestPassword})
	expectRefusal(t, rec, 429, "rate_limited")
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}
	if code := login(h, pairingTestPassword); code != http.StatusTooManyRequests {
		t.Fatalf("login answered %d", code)
	}
}

func TestCloudPairingPasswordLimitHoldsForSimultaneousGuesses(t *testing.T) {
	h := setupPairingTest(t, "password")
	var guesses, wrong atomic.Int32
	together(20, func(int) {
		guesses.Add(1)
		if h.complete(map[string]any{"password": "wrong"}).Code == http.StatusForbidden {
			wrong.Add(1)
		}
	})
	if wrong.Load() != maxAttempts {
		t.Fatalf("%d of %d guesses were checked, want %d", wrong.Load(), guesses.Load(), maxAttempts)
	}
}

func TestCloudPairingEndsAfterFiveWrongCodes(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	h.expectUntouched(func() {
		right := proof["code"].(string)
		first := byte('B')
		if right[0] == 'B' {
			first = 'C'
		}
		almost := string(first) + right[1:]
		answers := map[string]bool{}
		for _, wrong := range []any{almost, "", "ZZZZ-ZZZZ", nil, right + "B"} {
			rec := h.complete(with(proof, map[string]any{"code": wrong}))
			expectRefusal(t, rec, 403, "wrong_proof")
			answers[rec.Body.String()] = true
		}
		expectRefusal(t, h.complete(proof), 403, "wrong_proof")
		if len(answers) != 1 {
			t.Fatalf("wrong codes got different answers: %v", answers)
		}
		// Ending it gave no new attempts: a new pairing has to wait.
		expectRefusal(t, h.send(http.MethodPost, "/cloud/pairing/start", "{}"), 429, "rate_limited")
	})
}

// Whoever does not know the id learns nothing and cannot use up the attempts. Whoever knows
// it still needs the code.
func TestCloudPairingIDAndCodeAreBothNeeded(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	for range 20 {
		expectRefusal(t, h.complete(with(proof, map[string]any{"pairingId": "0123456789abcdef0123456789abcdef"})), 403, "wrong_proof")
	}
	expectRefusal(t, h.complete(with(proof, map[string]any{"pairingId": nil})), 403, "wrong_proof")
	expectRefusal(t, h.complete(with(proof, map[string]any{"code": nil})), 403, "wrong_proof")
	expectRefusal(t, h.complete(with(proof, map[string]any{"code": nil, "password": "x"})), 403, "wrong_proof")
	h.expectPaired(h.complete(proof))
}

func TestCloudPairingExpires(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	h.ahead.Store(int64(10*time.Minute + time.Second))
	expectRefusal(t, h.complete(proof), 403, "wrong_proof")
	if got := h.info(); !strings.Contains(got, `"pending":false`) {
		t.Fatalf("info is %s", got)
	}
}

func TestCloudPairingStartLimits(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	start := func() *httptest.ResponseRecorder { return h.send(http.MethodPost, "/cloud/pairing/start", "{}") }
	h.start()
	expectRefusal(t, start(), 409, "pending")
	for i := 1; i < 10; i++ {
		// Neither the owner's cancel nor another address gives another start.
		_ = rpcCancelCloudPairing()
		expectRefusal(t, start(), 429, "rate_limited")
		h.ahead.Add(int64(31 * time.Second))
		h.start()
	}
	_ = rpcCancelCloudPairing()
	h.ahead.Add(int64(31 * time.Second))
	rec := start()
	expectRefusal(t, rec, 429, "rate_limited")
	h.ahead.Add(int64(56 * time.Minute))
	h.start()
}

// A restart of the app gives no new starts, whatever the clock says after it.
func TestCloudPairingStartLimitsOutliveARestart(t *testing.T) {
	restart := func() {
		cloudPairing.cancel()
		cloudPairing.mu.Lock()
		defer cloudPairing.mu.Unlock()
		cloudPairing.starts, cloudPairing.startsLoaded = nil, false
	}
	h := setupPairingTest(t, "noPassword")
	start := func() *httptest.ResponseRecorder { return h.send(http.MethodPost, "/cloud/pairing/start", "{}") }
	for range 10 {
		h.start()
		restart()
		expectRefusal(t, start(), 429, "rate_limited")
		h.ahead.Add(int64(31 * time.Second))
		restart()
	}
	expectRefusal(t, start(), 429, "rate_limited")

	// The clock is not set yet: the starts lie in the future, and count from now on.
	h.ahead.Add(int64(-240 * time.Hour))
	restart()
	expectRefusal(t, start(), 429, "rate_limited")
	h.ahead.Add(int64(61 * time.Minute))
	h.start()

	if err := os.WriteFile(cloudPairingStartsPath, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	restart()
	h.start()
}

func TestCloudPairingBodies(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	h.expectUntouched(func() {
		for _, path := range []string{"/cloud/pairing/start", "/cloud/pairing/complete"} {
			for _, body := range []string{"[]", "null", "{", `{} {}`, "1"} {
				expectRefusal(t, h.send(http.MethodPost, path, body), 400, "invalid_request")
			}
			big := `{"x":"` + strings.Repeat("a", cloudPairingMaxCompleteBody) + `"}`
			expectRefusal(t, h.send(http.MethodPost, path, big), 400, "invalid_request")
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			req.Header.Set("Content-Type", "text/plain")
			rec := httptest.NewRecorder()
			h.handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnsupportedMediaType {
				t.Fatalf("%s as text answered %d", path, rec.Code)
			}
			req = httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "https://evil.example")
			rec = httptest.NewRecorder()
			h.handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s from another origin answered %d", path, rec.Code)
			}
		}
		expectRefusal(t, h.complete(with(proof, map[string]any{"code": 5})), 400, "invalid_request")
	})
}

func TestCloudPairingRefusesAnUnusableURL(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	h.expectUntouched(func() {
		for _, bad := range []string{
			"", "http://api.example.com", "api.example.com", "//api.example.com", "https://", "https://:443",
			"https://user@api.example.com", "https://user:pass@api.example.com", "https://@api.example.com",
			"https://api.example.com?x=1", "https://api.example.com?", "https://api.example.com#x",
			"https://api.example.com:0", "https://api.example.com:99999", "https://api.example.com:",
			"https:api.example.com", "javascript:alert(1)", "https://api.example.com\\@evil.example",
			"https://api.example.com/\n", " https://api.example.com", "https://api.example.com/" + strings.Repeat("a", 600),
		} {
			for _, field := range []string{"cloudApiUrl", "cloudAppUrl"} {
				expectRefusal(t, h.complete(with(proof, map[string]any{field: bad})), 400, "invalid_url")
			}
		}
	})
	if len(h.cloud.starts) != 0 {
		t.Fatal("the cloud was asked")
	}
	for raw, want := range map[string]string{
		"https://api.example.com/":        "https://api.example.com",
		"HTTPS://api.example.com:8443/v1": "https://api.example.com:8443/v1",
		"https://[2001:db8::1]:8443":      "https://[2001:db8::1]:8443",
	} {
		if got, ok := cloudPairingURL(raw); !ok || got != want {
			t.Errorf("%s gave %q %v, want %q", raw, got, ok, want)
		}
	}
}

func TestCloudPairingRefusesAnUnusableCA(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	leaf := newTestCert(t, "leaf", false, h.ca)
	h.expectUntouched(func() {
		for detail, bad := range map[string]string{
			"invalid":     "junk",
			"empty":       "  ",
			"not_ca":      string(leaf.pem),
			"duplicate":   string(h.ca.pem) + string(h.ca.pem),
			"other_block": string(h.ca.pem) + "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n",
			"too_large":   strings.Repeat("a", extraCAMaxInput+1),
		} {
			rec := h.complete(with(proof, map[string]any{"extraCaPem": bad}))
			expectRefusal(t, rec, 400, "invalid_ca")
			if !strings.Contains(rec.Body.String(), detail) {
				t.Errorf("%s answered %s", detail, rec.Body)
			}
		}
	})
	// The caller proved itself and can correct its request.
	h.expectPaired(h.complete(proof))
}

func TestCloudPairingCloudFailuresLeaveNoTrace(t *testing.T) {
	other := newTestCert(t, "another CA", true, nil)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	hour := time.Now().Add(-2 * time.Hour)
	expired := httptest.NewUnstartedServer(http.NotFoundHandler())
	expired.TLS = serverTLS(newTestCertValid(t, "expired", false, other, hour, hour.Add(time.Hour)))
	expired.Config.ErrorLog = quietLog()
	expired.StartTLS()
	defer expired.Close()

	for _, authMode := range []string{"noPassword", "password", ""} {
		t.Run("mode "+authMode, func(t *testing.T) {
			h := setupPairingTest(t, authMode)
			// There is an extra CA already: it must be the one that is left.
			if err := os.WriteFile(extraCAPath, newTestCert(t, "old CA", true, nil).pem, 0o600); err != nil {
				t.Fatal(err)
			}
			proof := map[string]any{"password": pairingTestPassword}
			if authMode != "password" {
				proof = h.startProof()
			}
			if authMode == "" {
				proof["setLocalPassword"] = "a new password"
			}
			fail := func(what string, change map[string]any, code string) {
				t.Helper()
				h.expectUntouched(func() {
					rec := h.complete(with(proof, change))
					expectRefusal(t, rec, 502, code)
					if !strings.Contains(rec.Body.String(), `"detail":"`) {
						t.Errorf("%s has no detail: %s", what, rec.Body)
					}
				})
			}
			fail("unreachable", map[string]any{"cloudApiUrl": strings.Replace(gone.URL, "http:", "https:", 1)}, "cloud_unreachable")
			fail("wrong CA", map[string]any{"extraCaPem": string(newTestCert(t, "wrong", true, nil).pem)}, "cloud_tls")
			fail("expired", map[string]any{"cloudApiUrl": expired.URL, "extraCaPem": string(other.pem)}, "cloud_tls")
			fail("no TLS", map[string]any{"cloudApiUrl": strings.Replace(plain.URL, "http:", "https:", 1)}, "cloud_tls")
			h.cloud.mu.Lock()
			h.cloud.startStatus = http.StatusServiceUnavailable
			h.cloud.mu.Unlock()
			fail("refused", nil, "cloud_unreachable")
			h.cloud.mu.Lock()
			h.cloud.startStatus, h.cloud.redirectTo = http.StatusCreated, "https://elsewhere.example/secret-text"
			h.cloud.mu.Unlock()
			fail("redirect", nil, "cloud_unreachable")
			if rec := h.complete(proof); strings.Contains(rec.Body.String(), "elsewhere") {
				t.Fatalf("the answer has the cloud's text: %s", rec.Body)
			}
			h.cloud.mu.Lock()
			h.cloud.redirectTo = ""
			h.cloud.mu.Unlock()
			if state := rpcGetCloudEnrollmentState(); state.Status != CloudEnrollmentIdle {
				t.Fatalf("the enrollment is %+v", state)
			}
			h.expectPaired(h.complete(proof))
		})
	}
}

func TestCloudPairingSetsUpANewDeviceWithAPassword(t *testing.T) {
	h := setupPairingTest(t, "")
	proof := h.startProof()
	h.expectUntouched(func() {
		for _, bad := range []string{"", "short", strings.Repeat("a", 73)} {
			expectRefusal(t, h.complete(with(proof, map[string]any{"setLocalPassword": bad})), 400, "invalid_password")
		}
	})
	h.expectPaired(h.complete(with(proof, map[string]any{"setLocalPassword": "a new password"})))
	saved := savedEnrollmentConfig(t)
	if saved.LocalAuthMode != "password" || bcrypt.CompareHashAndPassword([]byte(saved.HashedPassword), []byte("a new password")) != nil || saved.LocalAuthToken != "" {
		t.Fatalf("local access is %q", saved.LocalAuthMode)
	}
}

func TestCloudPairingSetsUpANewDeviceWithoutAPassword(t *testing.T) {
	h := setupPairingTest(t, "")
	h.expectPaired(h.complete(h.startProof()))
	if saved := savedEnrollmentConfig(t); saved.LocalAuthMode != "noPassword" || saved.HashedPassword != "" {
		t.Fatalf("local access is %q", saved.LocalAuthMode)
	}
}

func TestCloudPairingNeverSetsAPasswordOnADeviceThatIsSetUp(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	h.expectUntouched(func() {
		expectRefusal(t, h.complete(with(proof, map[string]any{"setLocalPassword": "a new password"})), 422, "already_set_up")
	})
	h.expectPaired(h.complete(proof))
	if config.LocalAuthMode != "noPassword" || config.HashedPassword != "" {
		t.Fatalf("local access is %q", config.LocalAuthMode)
	}
}

// The setup page is used while the code is up: the code is worth nothing after that.
func TestCloudPairingEndsWithTheSetup(t *testing.T) {
	h := setupPairingTest(t, "")
	proof := h.startProof()
	if rec := h.send(http.MethodPost, "/device/setup", `{"localAuthMode":"noPassword"}`); rec.Code != http.StatusOK {
		t.Fatalf("setup answered %d", rec.Code)
	}
	h.expectUntouched(func() {
		expectRefusal(t, h.complete(with(proof, map[string]any{"setLocalPassword": "a new password"})), 403, "wrong_proof")
	})
}

func TestDeviceSetupWithABadPasswordChangesNothing(t *testing.T) {
	h := setupPairingTest(t, "")
	h.expectUntouched(func() {
		if rec := h.send(http.MethodPost, "/device/setup", `{"localAuthMode":"password","password":"short"}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("setup answered %d", rec.Code)
		}
	})
}

func TestCloudPairingEndsWhenAPasswordIsSet(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	if rec := h.send(http.MethodPost, "/auth/password-local", `{"password":"a new password"}`); rec.Code != http.StatusCreated {
		t.Fatalf("setting the password answered %d", rec.Code)
	}
	if state := rpcGetCloudPairingState(); state.Status != "idle" {
		t.Fatalf("the code is still up: %+v", state)
	}
	expectRefusal(t, h.complete(proof), 403, "wrong_proof")
}

// Nobody has proven the pairing: it does not keep the owner from door 2.
func TestCloudPairingGivesWayToDoor2(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	config.CloudURL = h.cloud.server.URL
	proof := h.startProof()
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	if state := rpcGetCloudPairingState(); state.Status != "idle" || state.Code != "" {
		t.Fatalf("the pairing is %+v", state)
	}
	expectRefusal(t, h.complete(proof), 409, "pending")
	_ = rpcCancelCloudEnrollment()
	expectRefusal(t, h.complete(proof), 403, "wrong_proof")
}

// The owner's own start fails before it asks a cloud: the pairing is still there.
func TestCloudPairingStaysWhenDoor2CannotStart(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	config.CloudURL = ""
	proof := h.startProof()
	if _, err := rpcStartCloudEnrollment(nil); err == nil {
		t.Fatal("an enrollment without a cloud started")
	}
	h.expectPaired(h.complete(proof))
}

// The code of a pairing's enrollment is of no use to a person. It is marked, and door 2 does
// not hand it out.
func TestCloudPairingMarksItsEnrollment(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	state := func() string {
		data, _ := json.Marshal(rpcGetCloudEnrollmentState())
		return string(data)
	}
	h.expectPaired(h.complete(h.startProof()))
	if got := state(); !strings.Contains(got, `"status":"pending"`) || !strings.Contains(got, `"byPairing":true`) {
		t.Fatalf("the state is %s", got)
	}
	if started, err := rpcStartCloudEnrollment(nil); !errors.Is(err, errCloudEnrollmentPairing) {
		t.Fatalf("door 2 gave %+v, %v", started, err)
	}
	h.cloud.mu.Lock()
	h.cloud.answers = []fakeEnrollmentAnswer{{http.StatusOK, map[string]any{"status": "rejected"}}}
	h.cloud.mu.Unlock()
	waitForEnrollmentStatus(t, CloudEnrollmentRejected)
	if got := state(); !strings.Contains(got, `"byPairing":true`) {
		t.Fatalf("the state is %s", got)
	}

	h.cloud.mu.Lock()
	h.cloud.answers = []fakeEnrollmentAnswer{{http.StatusOK, map[string]any{"status": "pending"}}}
	h.cloud.mu.Unlock()
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	if got := state(); strings.Contains(got, "byPairing") {
		t.Fatalf("the state of door 2 is %s", got)
	}
}

func TestCloudPairingAdoptionAndResetEndIt(t *testing.T) {
	for name, end := range map[string]func(){
		"adoption": func() { _ = adoptCloudRegistration("token", "a:b", "") },
		"reset":    func() { beginConfigDiscard()() },
	} {
		t.Run(name, func(t *testing.T) {
			h := setupPairingTest(t, "noPassword")
			h.start()
			end()
			if state := rpcGetCloudPairingState(); state.Status != "idle" {
				t.Error("the code is still up")
			}
		})
	}
}

// holdCloud makes the cloud wait with its answer to the start, and returns the release.
func (h *pairingTest) holdCloud() func() {
	block := make(chan struct{})
	h.cloud.mu.Lock()
	h.cloud.startsBlock = block
	h.cloud.mu.Unlock()
	var once sync.Once
	release := func() { once.Do(func() { close(block) }) }
	h.t.Cleanup(release)
	return release
}

func (h *pairingTest) waitForStart() {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.cloud.mu.Lock()
		starts := len(h.cloud.starts)
		h.cloud.mu.Unlock()
		if starts > 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	h.t.Fatal("the cloud was not asked")
}

// While the cloud is asked nothing is stored and nothing else can start. Whatever retires
// the pairing meanwhile leaves the device as it made it.
func TestCloudPairingRetiredWhileTheCloudIsAsked(t *testing.T) {
	for name, retire := range map[string]func(){
		"cancel":            func() { _ = rpcCancelCloudPairing() },
		"enrollment cancel": func() { _ = rpcCancelCloudEnrollment() },
		"reset":             func() { beginConfigDiscard()() },
	} {
		t.Run(name, func(t *testing.T) {
			h := setupPairingTest(t, "noPassword")
			proof := h.startProof()
			release := h.holdCloud()
			h.expectUntouched(func() {
				answer := make(chan *httptest.ResponseRecorder, 1)
				go func() { answer <- h.complete(proof) }()
				h.waitForStart()
				expectRefusal(t, h.complete(proof), 409, "pending")
				expectRefusal(t, h.send(http.MethodPost, "/cloud/pairing/start", "{}"), 409, "pending")
				if _, err := rpcStartCloudEnrollment(nil); !errors.Is(err, errCloudEnrollmentPairing) {
					t.Errorf("the enrollment gave %v", err)
				}
				retire()
				release()
				expectRefusal(t, <-answer, 403, "cancelled")
			})
		})
	}
}

func TestCloudPairingGivesUpWhenTheCallerHangsUp(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	release := h.holdCloud()
	device := httptest.NewServer(h.handler)
	defer device.Close()
	h.expectUntouched(func() {
		ctx, hangUp := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, device.URL+"/cloud/pairing/complete", strings.NewReader(h.body(proof)))
		req.Header.Set("Content-Type", "application/json")
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}()
		h.waitForStart()
		hangUp()
		<-ended
		deadline := time.Now().Add(5 * time.Second)
		for cloudEnrollment.busy() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		release()
		device.Close()
	})
	if cloudEnrollment.busy() {
		t.Fatal("the enrollment goes on")
	}
}

func TestCloudPairingFailedSaveLeavesNoTrace(t *testing.T) {
	h := setupPairingTest(t, "")
	other := newTestCert(t, "another CA", true, nil)
	if err := os.WriteFile(extraCAPath, other.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	proof := with(h.startProof(), map[string]any{"setLocalPassword": "a new password"})
	good := configPath
	configPath = t.TempDir() // a directory cannot be replaced
	h.expectUntouched(func() {
		expectRefusal(t, h.complete(proof), 500, "save_failed")
	})
	configPath = good
	// The cloud is told that nobody waits for this enrollment.
	cloudEnrollment.withdrawals.Wait()
	if len(h.cloud.cancelRequests()) != 1 {
		t.Fatal("the enrollment was not withdrawn")
	}
	h.expectPaired(h.complete(proof))
}

// A restart can cut the pairing off after each of its writes.
func TestCloudPairingRecoversFromARestart(t *testing.T) {
	const oldConfig, newConfig = "old config", "new config"
	for name, c := range map[string]struct {
		hadCA             bool
		ca, config        string
		wantCA            string
		withUnfinishedTmp bool
	}{
		"before the CA":         {hadCA: true, ca: "old", config: oldConfig, wantCA: "old"},
		"after the CA":          {hadCA: true, ca: "new", config: oldConfig, wantCA: "old", withUnfinishedTmp: true},
		"after the first CA":    {hadCA: false, ca: "new", config: oldConfig, wantCA: ""},
		"after the config":      {hadCA: true, ca: "new", config: newConfig, wantCA: "new"},
		"no config file at all": {hadCA: false, ca: "new", config: "", wantCA: ""},
	} {
		t.Run(name, func(t *testing.T) {
			setupPairingTest(t, "noPassword")
			write := func(path, text string) {
				if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			undo := cloudPairingUndo{PreviousConfigSHA256: hashConfigFile([]byte(oldConfig)), HadCA: c.hadCA}
			if c.config == "" {
				undo.PreviousConfigSHA256 = ""
			}
			if c.hadCA {
				undo.PreviousCA = []byte("old")
			}
			record, _ := json.Marshal(undo)
			write(cloudPairingUndoPath(), string(record))
			write(extraCAPath, c.ca)
			write(configPath, c.config)
			if c.config == "" {
				_ = os.Remove(configPath)
			}
			if c.withUnfinishedTmp {
				write(filepath.Join(filepath.Dir(configPath), ".kvm_config.json.123"), "secret")
			}
			recoverCloudPairing()

			want := map[string]string{}
			if c.config != "" {
				want["kvm_config.json"] = c.config
			}
			if c.wantCA != "" {
				want["extra-ca.pem"] = c.wantCA
			}
			if got := deviceFiles(t); !reflect.DeepEqual(got, want) {
				t.Fatalf("the files are %v, want %v", got, want)
			}
			recoverCloudPairing()
		})
	}
}

func TestCloudPairingStillIsOptional(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	calls := atomic.Int32{}
	cloudEnrollmentCapture = func(time.Duration) (*native.Snapshot, error) {
		calls.Add(1)
		return nil, errors.New("none")
	}
	h.expectPaired(h.complete(with(h.startProof(), map[string]any{"sendScreen": false})))
	if calls.Load() != 0 {
		t.Fatal("a still was taken")
	}
}

func TestCloudPairingHandlersAreWebUIOnly(t *testing.T) {
	for _, method := range []string{"getCloudPairingState", "cancelCloudPairing"} {
		if role := rpcHandlers[method].role(); role != APIRoleWebUI {
			t.Errorf("%s has the role %q", method, role)
		}
	}
}

func together(n int, act func(i int)) {
	var wg sync.WaitGroup
	begin := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-begin
			act(i)
		}()
	}
	close(begin)
	wg.Wait()
}

func TestCloudPairingRaceOneStart(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	var started atomic.Int32
	together(10, func(int) {
		if h.send(http.MethodPost, "/cloud/pairing/start", "{}").Code == http.StatusCreated {
			started.Add(1)
		}
		h.info()
	})
	if started.Load() != 1 {
		t.Fatalf("%d pairings started", started.Load())
	}
}

func TestCloudPairingRaceOneComplete(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	var paired atomic.Int32
	together(6, func(int) {
		if h.complete(proof).Code == http.StatusOK {
			paired.Add(1)
		}
	})
	if paired.Load() != 1 || len(h.cloud.starts) != 1 {
		t.Fatalf("%d completes, %d enrollments", paired.Load(), len(h.cloud.starts))
	}
}

// Door 2 and a pairing start together: the owner gets the device.
func TestCloudPairingRaceWithDoor2(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	config.CloudURL = h.cloud.server.URL
	var pairings, enrollments atomic.Int32
	together(8, func(i int) {
		if i%2 == 0 {
			if h.send(http.MethodPost, "/cloud/pairing/start", "{}").Code == http.StatusCreated {
				pairings.Add(1)
			}
		} else if _, err := rpcStartCloudEnrollment(nil); err == nil {
			enrollments.Add(1)
		}
	})
	if pairings.Load() > 1 || enrollments.Load() != 4 || cloudPairing.pending() || len(h.cloud.starts) != 1 {
		t.Fatalf("%d pairings, %d enrollments, pairing %+v", pairings.Load(), enrollments.Load(), rpcGetCloudPairingState())
	}
}

// Door 1 stores its credential while a pairing completes. The credential stays, and no
// enrollment is left that could replace it.
func TestCloudPairingRaceWithDoor1(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	together(2, func(i int) {
		if i == 0 {
			h.complete(proof)
		} else if err := adoptCloudRegistration("door-1-token", "client:subject", ""); err != nil {
			t.Error(err)
		}
	})
	if config.CloudToken != "door-1-token" || cloudEnrollment.busy() || cloudPairing.pending() {
		t.Fatalf("token %q, enrollment %v, pairing %v", config.CloudToken, cloudEnrollment.busy(), cloudPairing.pending())
	}
}

// The setup page and a pairing set the device up at the same time: one of them does, and
// its password is the one that is stored.
func TestCloudPairingRaceWithTheSetup(t *testing.T) {
	h := setupPairingTest(t, "")
	proof := with(h.startProof(), map[string]any{"setLocalPassword": "from the pairing"})
	var setup, paired int
	together(2, func(i int) {
		if i == 0 {
			paired = h.complete(proof).Code
		} else {
			setup = h.send(http.MethodPost, "/device/setup", `{"localAuthMode":"password","password":"from the page"}`).Code
		}
	})
	want, wantURL := "from the page", pairingOldAPI
	if paired == http.StatusOK {
		want, wantURL = "from the pairing", h.server.URL
	}
	if (setup == http.StatusOK) == (paired == http.StatusOK) {
		t.Fatalf("setup answered %d and the pairing %d", setup, paired)
	}
	saved := savedEnrollmentConfig(t)
	if saved.LocalAuthMode != "password" || saved.CloudURL != wantURL || bcrypt.CompareHashAndPassword([]byte(saved.HashedPassword), []byte(want)) != nil {
		t.Fatalf("setup %d, pairing %d, but mode %q and cloud %q are stored", setup, paired, saved.LocalAuthMode, saved.CloudURL)
	}
}

// The cloud reads these exactly: a 409 or a 502 with another error, or an id it does not
// take, is an answer it drops.
func TestCloudPairingAnswersAreWhatTheCloudReads(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	if id := h.start().PairingID; !regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`).MatchString(id) {
		t.Fatalf("the pairing id is %q", id)
	}
	if id := GetDeviceID(); !regexp.MustCompile(`^[ -~]{1,128}$`).MatchString(id) {
		t.Fatalf("the device id is %q", id)
	}
	for _, err := range []error{
		errCloudEnrollmentAdopted, errCloudEnrollmentPending, errCloudEnrollmentCancelled, errCloudRedirected,
		http.ErrSchemeMismatch, x509.HostnameError{}, x509.UnknownAuthorityError{}, errors.New("other"),
	} {
		refused := cloudPairingStartRefusal(err)
		known := map[int][]string{
			409: {"adopted", "pending"},
			502: {"cloud_unreachable", "cloud_tls"},
			403: {refused.code},
		}[refused.status]
		if !slices.Contains(known, refused.code) {
			t.Errorf("%v gives %d %s", err, refused.status, refused.code)
		}
	}
}

func TestCloudPairingAdoptedWhileTheCloudIsAsked(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	release := h.holdCloud()
	answer := make(chan *httptest.ResponseRecorder, 1)
	go func() { answer <- h.complete(proof) }()
	h.waitForStart()
	if err := adoptCloudRegistration("door-1-token", "client:subject", ""); err != nil {
		t.Fatal(err)
	}
	release()
	expectRefusal(t, <-answer, 409, "adopted")
	if config.CloudURL != pairingOldAPI || config.CloudToken != "door-1-token" {
		t.Fatalf("the cloud is %q with token %q", config.CloudURL, config.CloudToken)
	}
}

func TestCloudPairingNeedsAWellFormedNonce(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	proof := h.startProof()
	h.expectUntouched(func() {
		for _, bad := range []any{
			nil, "", pairingTestNonce[1:], pairingTestNonce + "0", strings.ToUpper(pairingTestNonce),
			pairingTestNonce[1:] + "g", pairingTestNonce + "\n", 5,
		} {
			expectRefusal(t, h.complete(with(proof, map[string]any{"pairingNonce": bad})), 400, "invalid_request")
		}
	})
	if len(h.cloud.starts) != 0 {
		t.Fatal("the cloud was asked")
	}
	// Without the proof the nonce is not looked at.
	expectRefusal(t, h.complete(map[string]any{"pairingNonce": nil}), 403, "wrong_proof")
}

func TestCloudPairingPassesTheNonceOnAndForgetsIt(t *testing.T) {
	var logged lockedBuffer
	previousLogger, previousGin := cloudLogger, ginLogger
	logger := zerolog.New(&logged).Level(zerolog.TraceLevel)
	cloudLogger, ginLogger = &logger, &logger
	t.Cleanup(func() { cloudLogger, ginLogger = previousLogger, previousGin })

	h := setupPairingTest(t, "noPassword")
	rec := h.complete(h.startProof())
	h.expectPaired(rec)
	waitForPoll(t, h.cloud)
	cloudEnrollment.cancel()
	cloudEnrollment.wg.Wait()
	cloudEnrollment.withdrawals.Wait()

	h.cloud.mu.Lock()
	defer h.cloud.mu.Unlock()
	if len(h.cloud.starts) != 1 || h.cloud.starts[0]["pairingNonce"] != pairingTestNonce {
		t.Fatalf("the cloud got %v", h.cloud.starts)
	}
	for _, poll := range h.cloud.polls {
		if _, found := poll["pairingNonce"]; found {
			t.Fatal("a poll carries the nonce")
		}
	}
	for _, cancel := range h.cloud.cancels {
		if _, found := cancel.body["pairingNonce"]; found {
			t.Fatal("the withdrawal carries the nonce")
		}
	}
	if logged.String() == "" || strings.Contains(logged.String(), pairingTestNonce) {
		t.Fatalf("the log is %q", logged.String())
	}
	if strings.Contains(rec.Body.String(), pairingTestNonce) {
		t.Fatal("the answer has the nonce")
	}
	for name, content := range deviceFiles(t) {
		if strings.Contains(content, pairingTestNonce) {
			t.Fatalf("%s has the nonce", name)
		}
	}
}

func waitForPoll(t *testing.T, f *fakeEnrollmentCloud) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for f.pollCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the cloud got no poll")
		}
		time.Sleep(time.Millisecond)
	}
}

// The request of door 2 has the bytes it had before there were pairings, also right after one.
func TestCloudPairingLeavesTheDoor2RequestAsItWas(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	h.expectPaired(h.complete(h.startProof()))
	cloudEnrollment.cancel()

	bodies := make(chan string, 1)
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		bodies <- string(data)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer cloud.Close()
	config.CloudURL = cloud.URL
	if _, err := rpcStartCloudEnrollment(nil); err == nil {
		t.Fatal("the cloud refused and the start says nothing")
	}
	want := regexp.MustCompile(`^\{"deviceId":"` + regexp.QuoteMeta(GetDeviceID()) + `","secretHash":"[0-9a-f]{64}"\}$`)
	if got := <-bodies; !want.MatchString(got) {
		t.Fatalf("door 2 sent %s", got)
	}
}
