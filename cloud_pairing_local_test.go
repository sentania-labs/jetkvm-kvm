package kvm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

const (
	pairingLocalPath       = "/cloud/pairing/local"
	pairingLocalCancelPath = "/cloud/pairing/local/cancel"
)

func TestCloudPairingLocalShowsTheCodeBeforeTheSetup(t *testing.T) {
	h := setupPairingTest(t, "")
	read := func() (state map[string]any) {
		rec := h.send(http.MethodGet, pairingLocalPath, "")
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("answered %d %s %v", rec.Code, rec.Body, rec.Header())
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &state)
		return state
	}
	if state := read(); len(state) != 1 || state["status"] != "idle" {
		t.Fatalf("the state is %v", state)
	}
	h.start()
	shown := rpcGetCloudPairingState()
	if state := read(); len(state) != 4 || state["status"] != "pending" || state["code"] != shown.Code || state["askedBy"] != "192.0.2.1" || state["expiresAt"] == "" {
		t.Fatalf("the state is %v", state)
	}

	h.expectUntouched(func() {
		big := `{"x":"` + strings.Repeat("a", cloudPairingMaxStartBody) + `"}`
		for _, body := range []string{"[]", "{", big} {
			expectRefusal(t, h.send(http.MethodPost, pairingLocalCancelPath, body), 400, "invalid_request")
		}
		if read()["status"] != "pending" {
			t.Fatal("a refused cancel ended the pairing")
		}
		if rec := h.send(http.MethodPost, pairingLocalCancelPath, "{}"); rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
			t.Fatalf("cancel answered %d %s", rec.Code, rec.Body)
		}
	})
	if read()["status"] != "idle" {
		t.Fatal("the pairing goes on")
	}
	// A cancel gives no new start.
	expectRefusal(t, h.send(http.MethodPost, "/cloud/pairing/start", "{}"), 429, "rate_limited")
}

func TestCloudPairingLocalIsGoneAfterTheSetup(t *testing.T) {
	for _, mode := range []string{"noPassword", "password"} {
		t.Run(mode, func(t *testing.T) {
			h := setupPairingTest(t, mode)
			if mode == "noPassword" {
				h.start()
			}
			config.LocalAuthToken = "session"
			for _, cookie := range []string{"", "session"} {
				for _, c := range []struct{ method, path, body, media string }{
					{http.MethodGet, pairingLocalPath, "", ""},
					{http.MethodPost, pairingLocalCancelPath, "{}", "application/json"},
					{http.MethodPost, pairingLocalCancelPath, "junk", "text/plain"},
				} {
					req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
					req.Header.Set("Content-Type", c.media)
					if cookie != "" {
						req.AddCookie(&http.Cookie{Name: localAuthCookieName(req), Value: cookie})
					}
					rec := httptest.NewRecorder()
					h.handler.ServeHTTP(rec, req)
					expectRefusal(t, rec, 404, "not_found")
				}
			}
			if mode == "noPassword" && rpcGetCloudPairingState().Status != "pending" {
				t.Fatal("the pairing was cancelled")
			}
		})
	}
}

// The setup gives the device a password while the code is read. No answer that began after
// the setup has it, and the handler itself looks again after the first check.
func TestCloudPairingLocalRaceWithTheSetup(t *testing.T) {
	h := setupPairingTest(t, "")
	h.start()
	code := rpcGetCloudPairingState().Code
	together(6, func(i int) {
		if i == 0 {
			if rec := h.send(http.MethodPost, "/device/setup", `{"localAuthMode":"password","password":"a new password"}`); rec.Code != http.StatusOK {
				t.Errorf("setup answered %d", rec.Code)
			}
			return
		}
		for range 50 {
			set := localAuthMode() != ""
			rec := h.send(http.MethodGet, pairingLocalPath, "")
			if set && (rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), code)) {
				t.Errorf("after the setup it answered %d %s", rec.Code, rec.Body)
			}
		}
	})
	expectRefusal(t, h.send(http.MethodGet, pairingLocalPath, ""), 404, "not_found")
}

// A request that passed the first check waits while the setup finishes.
func TestCloudPairingLocalLooksAgainUnderTheLock(t *testing.T) {
	h := setupPairingTest(t, "")
	h.start()
	for name, handle := range map[string]func(*httptest.ResponseRecorder){
		"read": func(rec *httptest.ResponseRecorder) {
			handleCloudPairingLocal(ginContext(rec, http.MethodGet, ""))
		},
		"cancel": func(rec *httptest.ResponseRecorder) {
			handleCloudPairingLocalCancel(ginContext(rec, http.MethodPost, "{}"))
		},
	} {
		config.LocalAuthMode = ""
		localAccessMu.Lock()
		rec, done := httptest.NewRecorder(), make(chan struct{})
		go func() { defer close(done); handle(rec) }()
		setLocalAuth("password", "hash")
		localAccessMu.Unlock()
		<-done
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), rpcGetCloudPairingState().Code) {
			t.Errorf("%s answered %d %s", name, rec.Code, rec.Body)
		}
	}
	if rpcGetCloudPairingState().Status != "pending" {
		t.Error("the pairing was cancelled")
	}
}

func ginContext(rec *httptest.ResponseRecorder, method, body string) *gin.Context {
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(method, pairingLocalPath, strings.NewReader(body))
	return c
}
