package kvm

import (
	"crypto/tls"
	"crypto/x509"
	"io"
	"log"
	"strings"
	"testing"
	"time"
)

func serverTLS(cert *testCert) *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{cert.tlsCert()}}
}

func certPool(cert *x509.Certificate) *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return pool
}

func quietLog() *log.Logger { return log.New(io.Discard, "", 0) }

func setupPairingDisplayTest(t *testing.T, authMode string) (*pairingTest, *enrollmentDisplayNative) {
	t.Helper()
	useBacklightTestState(t, false, windowsAroundNow(false, false))
	h := setupPairingTest(t, authMode)
	config.DisplayMaxBrightness = 64
	display := &enrollmentDisplayNative{screen: "no_network_screen", labels: map[string]string{}}
	previousNative := nativeInstance
	nativeInstance = display
	resetCloudEnrollmentDisplay()
	setDisplayInited(true)
	t.Cleanup(func() {
		cloudPairing.cancel()
		cloudEnrollment.cancel()
		setDisplayInited(false)
		displayUpdates.Wait()
		nativeInstance = previousNative
		resetCloudEnrollmentDisplay()
	})
	return h, display
}

func TestCloudPairingDisplayShowsTheCodeAndWhoAsked(t *testing.T) {
	h, display := setupPairingDisplayTest(t, "noPassword")
	proof := h.startProof()
	code := proof["code"].(string)
	display.expectSoon(t, cloudEnrollmentPage, code)
	if line := display.label(cloudEnrollmentHostLabel); line != "192.0.2.1" {
		t.Fatalf("the line under the headline is %q", line)
	}
	if headline := display.label(cloudEnrollmentHeadlineLabel); headline != cloudPairingHeadline {
		t.Fatalf("the headline is %q", headline)
	}
	display.set(func(n *enrollmentDisplayNative) {
		if strings.Contains(strings.Join(n.logged, " "), code) {
			t.Error("the code went through a call that logs it")
		}
	})

	// The cloud claims the enrollment by itself: its code is not shown.
	h.expectPaired(h.complete(proof))
	display.expectSoon(t, "no_network_screen", "")
	displayUpdates.Wait()
	updateCloudEnrollmentDisplay()
	display.expect(t, "no_network_screen", "")
}

func TestCloudPairingDisplayEndsByItself(t *testing.T) {
	h, display := setupPairingDisplayTest(t, "noPassword")
	cloudPairingLifetime = time.Second
	h.start()
	display.setScreen(cloudEnrollmentPage)
	// Nothing asks for the state: the pairing ends on its own timer.
	display.expectSoon(t, "no_network_screen", "")
	cloudPairing.mu.Lock()
	defer cloudPairing.mu.Unlock()
	if cloudPairing.session != nil {
		t.Fatal("the pairing is still pending")
	}
}

func TestCloudPairingDisplayIsNotHeldHostage(t *testing.T) {
	h, display := setupPairingDisplayTest(t, "noPassword")
	config.CloudURL = h.cloud.server.URL
	code := h.startProof()["code"].(string)
	display.expectSoon(t, cloudEnrollmentPage, code)

	// The person at the device leaves the page, and is not brought back.
	display.setScreen("home_screen")
	displayUpdates.Wait()
	updateCloudEnrollmentDisplay()
	updateCloudEnrollmentDisplay()
	display.expect(t, "home_screen", code)
	display.setScreen(consoleScreen)
	updateCloudEnrollmentDisplay()
	display.expect(t, consoleScreen, code)

	// The owner ends it. Door 2 has the display again, with its own texts, and a page
	// that waits for a press is never replaced.
	_ = rpcCancelCloudPairing()
	if _, err := rpcStartCloudEnrollment(nil); err != nil {
		t.Fatal(err)
	}
	display.expectSoon(t, cloudEnrollmentPage, "BCDF-GHJK")
	if headline := display.label(cloudEnrollmentHeadlineLabel); headline != cloudEnrollmentHeadline {
		t.Fatalf("the headline of the enrollment is %q", headline)
	}
}

func TestCloudPairingWithAPasswordShowsNothing(t *testing.T) {
	h, display := setupPairingDisplayTest(t, "password")
	expectRefusal(t, h.send("POST", "/cloud/pairing/start", "{}"), 403, "password_required")
	expectRefusal(t, h.complete(map[string]any{"password": "wrong"}), 403, "wrong_proof")
	h.expectPaired(h.complete(map[string]any{"password": pairingTestPassword}))
	displayUpdates.Wait()
	updateCloudEnrollmentDisplay()
	display.expect(t, "no_network_screen", "")
}
