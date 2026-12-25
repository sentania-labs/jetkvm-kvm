package kvm

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// browserCloud is a cloud with its OIDC issuer, for an adoption from the browser. The token
// exchange waits for release.
type browserCloud struct {
	server  *httptest.Server
	idToken string
	asked   chan struct{}
	release func()
}

func newBrowserCloud(t *testing.T) *browserCloud {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	block := make(chan struct{})
	var once sync.Once
	cloud := &browserCloud{asked: make(chan struct{}), release: func() { once.Do(func() { close(block) }) }}
	mux := http.NewServeMux()
	cloud.server = httptest.NewServer(mux)
	t.Cleanup(cloud.server.Close)
	t.Cleanup(cloud.release)
	answer := func(path string, body any) {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(body)
		})
	}
	answer("/.well-known/openid-configuration", map[string]any{
		"issuer": cloud.server.URL, "jwks_uri": cloud.server.URL + "/keys",
		"id_token_signing_alg_values_supported": []string{"RS256"},
	})
	answer("/keys", map[string]any{"keys": []any{map[string]string{
		"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "key",
		"n": encode(key.N.Bytes()), "e": encode(big.NewInt(int64(key.E)).Bytes()),
	}}})
	mux.HandleFunc("/devices/token", func(w http.ResponseWriter, _ *http.Request) {
		close(cloud.asked)
		<-block
		_ = json.NewEncoder(w).Encode(map[string]string{
			"secretToken": "token of the browser's cloud", "googleClientId": "client", "oidcIssuer": cloud.server.URL,
		})
	})

	claims, _ := json.Marshal(map[string]any{
		"iss": cloud.server.URL, "aud": "client", "sub": "subject", "exp": time.Now().Add(time.Hour).Unix(),
	})
	signed := encode([]byte(`{"alg":"RS256","kid":"key"}`)) + "." + encode(claims)
	sum := sha256.Sum256([]byte(signed))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	cloud.idToken = signed + "." + encode(signature)
	return cloud
}

// adopt starts an adoption from the browser, and returns once the cloud is asked for the token.
func (h *pairingTest) adopt(cloud *browserCloud) <-chan *httptest.ResponseRecorder {
	h.t.Helper()
	state, err := rpcStartCloudAdoption()
	if err != nil {
		h.t.Fatal(err)
	}
	answer := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		answer <- h.send(http.MethodPost, "/cloud/register",
			fmt.Sprintf(`{"token":"temp","oidcGoogle":%q,"state":%q}`, cloud.idToken, state))
	}()
	<-cloud.asked
	return answer
}

func TestCloudPairingAdoptionWithoutAPairingIsStored(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	cloud := newBrowserCloud(t)
	config.CloudURL = cloud.server.URL
	answer := h.adopt(cloud)
	h.start() // a code that nobody has proven does not matter
	cloud.release()
	if rec := <-answer; rec.Code != http.StatusOK {
		t.Fatalf("the adoption answered %d %s", rec.Code, rec.Body)
	}
	if saved := savedEnrollmentConfig(t); saved.CloudToken != "token of the browser's cloud" || saved.CloudURL != cloud.server.URL {
		t.Fatalf("the cloud %q with the token %q is stored", saved.CloudURL, saved.CloudToken)
	}
}

// A pairing replaces the cloud while the old one is asked for the token of an adoption. The
// token of the old cloud does not go to the new one.
func TestCloudPairingAndAnAdoptionNeverMixClouds(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	cloud := newBrowserCloud(t)
	config.CloudURL = cloud.server.URL
	proof := h.startProof()
	answer := h.adopt(cloud)
	h.expectPaired(h.complete(proof))
	cloud.release()
	if rec := <-answer; rec.Code != http.StatusConflict {
		t.Errorf("the adoption answered %d %s", rec.Code, rec.Body)
	}
	if saved := savedEnrollmentConfig(t); saved.CloudURL != h.server.URL || saved.CloudToken != "" || config.CloudToken != "" {
		t.Fatalf("the cloud %q with the token %q is stored", saved.CloudURL, saved.CloudToken)
	}
	// The pairing goes on.
	h.cloud.mu.Lock()
	h.cloud.answers = approvedAnswer("issued-token", "client:subject")
	h.cloud.mu.Unlock()
	waitForEnrollmentStatus(t, CloudEnrollmentApproved)
}

// The two in any order: whatever is stored belongs to one cloud.
func TestCloudPairingRaceWithAnAdoption(t *testing.T) {
	h := setupPairingTest(t, "noPassword")
	cloud := newBrowserCloud(t)
	config.CloudURL = cloud.server.URL
	proof := h.startProof()
	answer := h.adopt(cloud)
	together(2, func(i int) {
		if i == 0 {
			h.complete(proof)
		} else {
			cloud.release()
			<-answer
		}
	})
	saved := savedEnrollmentConfig(t)
	adopted := saved.CloudURL == cloud.server.URL && saved.CloudToken != ""
	paired := saved.CloudURL == h.server.URL && saved.CloudToken == ""
	if !adopted && !paired {
		t.Fatalf("the cloud %q with the token %q is stored", saved.CloudURL, saved.CloudToken)
	}
}

// Routes without a login read the local access and the cloud while they change. The race
// detector is what fails here.
func TestCloudPairingRaceWithTheReaders(t *testing.T) {
	for name, change := range map[string]func(h *pairingTest, proof map[string]any){
		"pairing": func(h *pairingTest, proof map[string]any) { h.expectPaired(h.complete(proof)) },
		"setup": func(h *pairingTest, _ map[string]any) {
			if rec := h.send(http.MethodPost, "/device/setup", `{"localAuthMode":"noPassword"}`); rec.Code != http.StatusOK {
				h.t.Errorf("setup answered %d", rec.Code)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := setupPairingTest(t, "")
			proof := h.startProof()
			var done atomic.Bool
			var wg sync.WaitGroup
			for _, path := range []string{"/device/status", "/cloud/pairing", "/cloud/state", "/device"} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for !done.Load() {
						h.send(http.MethodGet, path, "")
					}
				}()
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !done.Load() {
					cloudEnrollmentDisplayHost()
					rpcGetCloudState()
					h.send(http.MethodPost, "/auth/login-local", `{}`)
				}
			}()
			change(h, proof)
			done.Store(true)
			wg.Wait()
		})
	}
}

// Guesses that come together on every way in count as one after the other would.
func TestCloudPairingPasswordLimitHoldsAcrossTheWaysIn(t *testing.T) {
	h := setupPairingTest(t, "password")
	guess := []func() int{
		func() int { return h.complete(map[string]any{"password": "wrong"}).Code },
		func() int { return h.send(http.MethodPost, "/auth/login-local", `{"password":"wrong"}`).Code },
		func() int {
			req := httptest.NewRequest(http.MethodGet, "/metrics", strings.NewReader(""))
			req.SetBasicAuth("admin", "wrong")
			rec := httptest.NewRecorder()
			h.handler.ServeHTTP(rec, req)
			return rec.Code
		},
	}
	var checked, refused atomic.Int32
	together(24, func(i int) {
		switch code := guess[i%len(guess)](); code {
		case http.StatusForbidden, http.StatusUnauthorized:
			checked.Add(1)
		case http.StatusTooManyRequests:
			refused.Add(1)
		default:
			t.Errorf("a guess answered %d", code)
		}
	})
	if checked.Load() != maxAttempts || refused.Load() != 24-maxAttempts {
		t.Fatalf("%d guesses were checked and %d refused, want %d checked", checked.Load(), refused.Load(), maxAttempts)
	}
	passwordRateLimiter.checksMu.Lock()
	defer passwordRateLimiter.checksMu.Unlock()
	if len(passwordRateLimiter.checks) != 0 {
		t.Fatal("turns are left")
	}
}
