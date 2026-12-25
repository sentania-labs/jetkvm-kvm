package kvm

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jetkvm/kvm/internal/sync"
)

const (
	cloudEnrollmentDefaultInterval = 5
	// An interval above this is not believed. The device never polls faster than the cloud asks.
	cloudEnrollmentMaxInterval = 300
	// The cloud lets an enrollment live for up to a day. A longer lifetime is not believed.
	cloudEnrollmentMaxLifetime = 25 * time.Hour
	cloudEnrollmentMaxResponse = 64 << 10
)

// cloudEnrollmentUserCode is the shape of a user code: 8 characters without vowels or look-alikes, with a dash.
var cloudEnrollmentUserCode = regexp.MustCompile(`^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$`)

// cloudEnrollmentWithdrawTimeout is the longest the device waits for the cloud to take a
// withdrawal. Tests make it shorter.
var cloudEnrollmentWithdrawTimeout = 5 * time.Second

// cloudEnrollmentIntervalUnit is the unit of the poll interval the cloud sends. Tests make it shorter.
var cloudEnrollmentIntervalUnit = time.Second

type CloudEnrollmentStatus string

const (
	CloudEnrollmentIdle     CloudEnrollmentStatus = "idle"
	CloudEnrollmentPending  CloudEnrollmentStatus = "pending"
	CloudEnrollmentApproved CloudEnrollmentStatus = "approved"
	CloudEnrollmentRejected CloudEnrollmentStatus = "rejected"
	CloudEnrollmentExpired  CloudEnrollmentStatus = "expired"
	CloudEnrollmentFailed   CloudEnrollmentStatus = "failed"
)

type CloudEnrollmentState struct {
	Status    CloudEnrollmentStatus `json:"status"`
	UserCode  string                `json:"userCode,omitempty"`
	ExpiresAt *time.Time            `json:"expiresAt,omitempty"`
	Error     string                `json:"error,omitempty"`
	// ScreenSent tells that the cloud got an image of the connected computer's screen with this enrollment.
	ScreenSent bool `json:"screenSent"`
	// ByPairing tells that a cloud started this enrollment by the address of the device. That
	// cloud claims it by itself: the user code is not one that a person can use.
	ByPairing bool `json:"byPairing,omitempty"`
}

type CloudEnrollmentStart struct {
	UserCode  string    `json:"userCode"`
	ExpiresAt time.Time `json:"expiresAt"`
	Interval  int       `json:"interval"`
}

type cloudEnrollmentSession struct {
	cloudURL string
	secret   string
	cancel   context.CancelFunc
	// expiresAt is set when the cloud has answered the start.
	expiresAt time.Time
	// screenSent is set when the cloud took the start that carried an image.
	screenSent bool
	// byPairing is CloudEnrollmentState.ByPairing. The display does not show such a code.
	byPairing bool
}

type cloudEnrollmentManager struct {
	// startMu lets one start at a time reach the cloud.
	startMu sync.Mutex
	mu      sync.Mutex
	state   CloudEnrollmentState
	current *cloudEnrollmentSession
	// started is what the running enrollment answered at start.
	started CloudEnrollmentStart
	wg      sync.WaitGroup
	// withdrawals counts the requests that tell the cloud about a cancelled enrollment.
	withdrawals sync.WaitGroup
}

var cloudEnrollment cloudEnrollmentManager

var (
	errCloudEnrollmentPending   = errors.New("an enrollment is waiting for approval")
	errCloudEnrollmentCancelled = errors.New("enrollment was cancelled")
	errCloudEnrollmentAdopted   = errors.New("device is already adopted by a cloud account")
	errCloudEnrollmentPairing   = errors.New("a pairing started from a cloud is pending")
	errCloudRedirected          = errors.New("the cloud redirected the request")
)

// pairedCloudEnrollment is an enrollment that a pairing starts (see cloud_pairing.go). It
// goes to a cloud that is not the configured one yet.
type pairedCloudEnrollment struct {
	// ctx ends the start, not the enrollment that comes from it.
	ctx      context.Context
	cloudURL string
	// nonce goes back to the cloud in the request, and nowhere else: the cloud finds the
	// enrollment of its own call by it.
	nonce string
	// transport reaches the cloud before its CA is stored. nil is the usual one.
	transport http.RoundTripper
	// commit stores the cloud in the config. It runs once the cloud took the request, with
	// localAccessMu and the lock of the manager held. When it fails nothing is stored.
	commit func() error
}

// cloudEnrollmentPost sends one JSON request to the cloud and decodes a 2xx answer into out.
// It returns the status code. The body of an error answer is not read, and with a nil out no
// body is read at all.
func cloudEnrollmentPost(ctx context.Context, cloudURL string, path string, body any, out any) (int, error) {
	return cloudEnrollmentPostVia(ctx, cloudTransport(), cloudURL, path, body, out)
}

func cloudEnrollmentPostVia(ctx context.Context, transport http.RoundTripper, cloudURL string, path string, body any, out any) (int, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, fmt.Errorf("failed to encode the request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cloudURL+path, bytes.NewReader(payload))
	if err != nil {
		return 0, fmt.Errorf("failed to create the request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{
		Transport: transport,
		Timeout:   CloudAPIRequestTimeout,
		// The request carries the enrollment secret. It goes to the configured cloud only.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errCloudRedirected
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("failed to reach the cloud: %w", err)
	}
	defer resp.Body.Close()

	if out == nil || resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, nil
	}
	// The text of a bad answer is not reported: it could hold anything.
	decoder := json.NewDecoder(io.LimitReader(resp.Body, cloudEnrollmentMaxResponse))
	if err := decoder.Decode(out); err != nil {
		return resp.StatusCode, errors.New("the cloud sent an answer that cannot be read")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return resp.StatusCode, errors.New("the cloud sent data after its answer")
	}
	return resp.StatusCode, nil
}

func (m *cloudEnrollmentManager) snapshot() CloudEnrollmentState {
	state := m.state
	if state.Status == "" {
		state.Status = CloudEnrollmentIdle
	}
	if state.ExpiresAt != nil {
		expiresAt := *state.ExpiresAt
		state.ExpiresAt = &expiresAt
	}
	return state
}

// setState records the state and lets the built-in display follow it. The caller holds mu.
func (m *cloudEnrollmentManager) setState(state CloudEnrollmentState) {
	m.state = state
	requestDisplayUpdate(false, "cloud_enrollment")
}

// start asks the cloud for an enrollment. With sendScreen it adds an image of the connected
// computer's screen, when there is one. It is the owner who asks: a pairing that nobody has
// proven ends for it. One that is proven is refused until it is cancelled.
func (m *cloudEnrollmentManager) start(sendScreen bool) (CloudEnrollmentStart, error) {
	// Refused here as well as below, so it does not wait for the cloud of the pairing.
	if cloudPairing.enrolling() {
		return CloudEnrollmentStart{}, errCloudEnrollmentPairing
	}
	return m.startWith(sendScreen, nil)
}

// startWith is start, for the configured cloud or for the one of a pairing.
func (m *cloudEnrollmentManager) startWith(sendScreen bool, paired *pairedCloudEnrollment) (CloudEnrollmentStart, error) {
	m.startMu.Lock()
	defer m.startMu.Unlock()

	// The registration writers hold localAccessMu, so the checks below see a settled config.
	localAccessMu.Lock()
	m.mu.Lock()
	if m.state.Status == CloudEnrollmentPending {
		// An enrollment is waiting for approval. Asking again must not replace its code.
		started, byPairing := m.started, m.state.ByPairing
		m.mu.Unlock()
		localAccessMu.Unlock()
		switch {
		case paired != nil:
			return CloudEnrollmentStart{}, errCloudEnrollmentPending
		case byPairing:
			return CloudEnrollmentStart{}, errCloudEnrollmentPairing
		}
		return started, nil
	}
	cloudURL, transport := cloudAPIURL(), cloudTransport()
	var refused error
	switch {
	case paired == nil && cloudPairing.enrolling():
		refused = errCloudEnrollmentPairing
	case paired != nil && paired.ctx.Err() != nil:
		refused = errCloudEnrollmentCancelled
	case paired != nil:
		cloudURL = paired.cloudURL
		if paired.transport != nil {
			transport = paired.transport
		}
	}
	if refused != nil {
		m.mu.Unlock()
		localAccessMu.Unlock()
		return CloudEnrollmentStart{}, refused
	}
	if cloudURL == "" {
		m.mu.Unlock()
		localAccessMu.Unlock()
		return CloudEnrollmentStart{}, errors.New("cloud URL is not set")
	}
	if config.CloudToken != "" {
		m.mu.Unlock()
		localAccessMu.Unlock()
		return CloudEnrollmentStart{}, errCloudEnrollmentAdopted
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		m.mu.Unlock()
		localAccessMu.Unlock()
		return CloudEnrollmentStart{}, fmt.Errorf("failed to create enrollment secret: %w", err)
	}
	secret := hex.EncodeToString(raw)
	secretHash := sha256.Sum256([]byte(secret))

	ctx, cancel := context.WithCancel(context.Background())
	session := &cloudEnrollmentSession{cloudURL: cloudURL, secret: secret, cancel: cancel, byPairing: paired != nil}
	// The pairing can end the start. Once the start has its answer it cannot any more.
	detach := func() bool { return true }
	if paired != nil {
		detach = context.AfterFunc(paired.ctx, cancel)
	}
	if paired == nil {
		cloudPairing.endUnproven()
	}
	// Cancel can stop the start while the cloud request is in flight.
	m.current = session
	m.setState(CloudEnrollmentState{Status: CloudEnrollmentIdle})
	m.mu.Unlock()
	localAccessMu.Unlock()

	var created struct {
		UserCode  string    `json:"userCode"`
		ExpiresAt time.Time `json:"expiresAt"`
		Interval  int       `json:"interval"`
	}
	request := map[string]string{
		"deviceId":   GetDeviceID(),
		"secretHash": hex.EncodeToString(secretHash[:]),
	}
	if paired != nil {
		request["pairingNonce"] = paired.nonce
	}
	if sendScreen {
		// The image is taken now, so the user sees what the computer shows at this request.
		// Without an image the enrollment goes on.
		screenCtx, endWait := ctx, context.CancelFunc(func() {})
		if paired != nil {
			screenCtx, endWait = context.WithTimeout(ctx, cloudPairingCaptureWait)
		}
		if screen := cloudEnrollmentScreen(screenCtx); screen != "" {
			request["screen"] = screen
		}
		endWait()
	}
	_, screenSent := request["screen"]
	status, err := cloudEnrollmentPostVia(ctx, transport, cloudURL, "/devices/enrollments", request, &created)

	if err == nil {
		switch {
		case status == http.StatusConflict:
			err = errors.New("the cloud already has this device")
		case status != http.StatusCreated:
			err = fmt.Errorf("the cloud refused the enrollment: status %d", status)
		case !cloudEnrollmentUserCode.MatchString(created.UserCode) || time.Until(created.ExpiresAt) <= 0 ||
			time.Until(created.ExpiresAt) > cloudEnrollmentMaxLifetime ||
			created.Interval < 0 || created.Interval > cloudEnrollmentMaxInterval:
			err = errors.New("the cloud sent an unusable enrollment")
		}
	}

	if paired != nil {
		// Storing the cloud changes the config.
		localAccessMu.Lock()
		defer localAccessMu.Unlock()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	attached := detach()
	if m.current != session || !attached {
		// Cancelled, or the cloud URL changed, while the request was in flight.
		cancel()
		if m.current == session {
			m.current = nil
		}
		if paired != nil {
			// The cloud may have taken the request although its answer did not arrive.
			expiresAt := created.ExpiresAt
			if err != nil {
				expiresAt = time.Now().Add(cloudEnrollmentWithdrawTimeout)
			}
			m.withdraw(transport, session, expiresAt)
		}
		return CloudEnrollmentStart{}, errCloudEnrollmentCancelled
	}
	if err == nil && paired != nil {
		if err = paired.commit(); err != nil {
			m.withdraw(transport, session, created.ExpiresAt)
		}
	}
	if err != nil {
		cancel()
		m.current = nil
		return CloudEnrollmentStart{}, err
	}

	seconds := created.Interval
	if seconds <= 0 {
		seconds = cloudEnrollmentDefaultInterval
	}
	interval := time.Duration(seconds) * cloudEnrollmentIntervalUnit

	expiresAt := created.ExpiresAt
	session.expiresAt = expiresAt
	session.screenSent = screenSent
	m.started = CloudEnrollmentStart{
		UserCode:  created.UserCode,
		ExpiresAt: expiresAt,
		Interval:  seconds,
	}
	m.setState(CloudEnrollmentState{
		Status:     CloudEnrollmentPending,
		UserCode:   created.UserCode,
		ExpiresAt:  &expiresAt,
		ScreenSent: screenSent,
		ByPairing:  session.byPairing,
	})

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.poll(ctx, session, interval, expiresAt)
	}()

	cloudLogger.Info().Time("expiresAt", expiresAt).Bool("screenSent", screenSent).Msg("cloud enrollment started")
	return m.started, nil
}

func (m *cloudEnrollmentManager) getState() CloudEnrollmentState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshot()
}

// cancel stops the poll and goes back to idle. It does not wait for the poll to end. When the
// enrollment was waiting for approval it also tells the cloud, without waiting for that either.
func (m *cloudEnrollmentManager) cancel() {
	m.mu.Lock()
	defer m.mu.Unlock()

	if session := m.current; session != nil {
		session.cancel()
		m.current = nil
		// Only an enrollment that has a code and has not ended is known to the cloud as pending.
		if m.state.Status == CloudEnrollmentPending && time.Now().Before(session.expiresAt) {
			m.withdraw(cloudTransport(), session, session.expiresAt)
		}
	}
	m.setState(CloudEnrollmentState{Status: CloudEnrollmentIdle})
}

// withdraw tells the cloud in the background that the enrollment is given up.
func (m *cloudEnrollmentManager) withdraw(transport http.RoundTripper, session *cloudEnrollmentSession, expiresAt time.Time) {
	m.withdrawals.Add(1)
	go func() {
		defer m.withdrawals.Done()
		withdrawCloudEnrollmentVia(transport, session.cloudURL, session.secret, expiresAt)
	}()
}

// busy reports that an enrollment is waiting for approval or is being asked for.
func (m *cloudEnrollmentManager) busy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.current != nil
}

// displayCode is the user code the built-in display has to show, or "".
func (m *cloudEnrollmentManager) displayCode() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state.Status != CloudEnrollmentPending || m.state.ByPairing {
		return ""
	}
	return m.state.UserCode
}

// withdrawCloudEnrollment tells the cloud that the device has given up a pending enrollment, so
// nobody can approve a device that no longer polls. It asks once, at the cloud the enrollment
// was made with. The enrollment is gone on the device whatever the cloud answers, so a failure
// is only logged, without the cloud's text. An enrollment that has expired by now is gone at
// the cloud too, so nothing is sent for it.
func withdrawCloudEnrollment(cloudURL string, secret string, expiresAt time.Time) {
	withdrawCloudEnrollmentVia(cloudTransport(), cloudURL, secret, expiresAt)
}

func withdrawCloudEnrollmentVia(transport http.RoundTripper, cloudURL string, secret string, expiresAt time.Time) {
	if !time.Now().Before(expiresAt) {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), cloudEnrollmentWithdrawTimeout)
	defer cancel()

	status, err := cloudEnrollmentPostVia(ctx, transport, cloudURL, "/devices/enrollments/cancel", map[string]string{
		"deviceId": GetDeviceID(),
		"secret":   secret,
	}, nil)
	switch {
	case err != nil:
		// The error is not logged: after a redirect it holds the address the cloud sent.
		cloudLogger.Info().Bool("timedOut", ctx.Err() != nil).Msg("cloud enrollment was not withdrawn: the cloud could not be reached")
	case status == http.StatusNoContent:
		cloudLogger.Info().Msg("cloud enrollment withdrawn")
	default:
		// 409: already approved. 404: expired, unknown, or a cloud without this request.
		cloudLogger.Info().Int("status", status).Msg("cloud enrollment was not withdrawn")
	}
}

// finish records how the enrollment ended, unless it was cancelled or replaced.
func (m *cloudEnrollmentManager) finish(session *cloudEnrollmentSession, state CloudEnrollmentState) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.current != session {
		return
	}
	session.cancel()
	m.current = nil
	state.ScreenSent, state.ByPairing = session.screenSent, session.byPairing
	m.setState(state)
}

func (m *cloudEnrollmentManager) fail(session *cloudEnrollmentSession, err error) {
	cloudLogger.Warn().Err(err).Msg("cloud enrollment failed")
	m.finish(session, CloudEnrollmentState{Status: CloudEnrollmentFailed, Error: err.Error()})
}

func (m *cloudEnrollmentManager) poll(ctx context.Context, session *cloudEnrollmentSession, interval time.Duration, expiresAt time.Time) {
	expiry := time.NewTimer(time.Until(expiresAt))
	defer expiry.Stop()
	tick := time.NewTimer(interval)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-expiry.C:
			m.finish(session, CloudEnrollmentState{Status: CloudEnrollmentExpired})
			return
		case <-tick.C:
		}

		if done := m.pollOnce(ctx, session, expiresAt); done {
			return
		}
		tick.Reset(interval)
	}
}

// pollOnce asks the cloud once. It returns true when the enrollment has ended.
func (m *cloudEnrollmentManager) pollOnce(ctx context.Context, session *cloudEnrollmentSession, expiresAt time.Time) bool {
	var answer struct {
		Status         string `json:"status"`
		SecretToken    string `json:"secretToken"`
		GoogleIdentity string `json:"googleIdentity"`
		OIDCIssuer     string `json:"oidcIssuer"`
	}
	// A poll cannot outlive the enrollment.
	pollCtx, cancelPoll := context.WithDeadline(ctx, expiresAt)
	defer cancelPoll()
	status, err := cloudEnrollmentPost(pollCtx, session.cloudURL, "/devices/enrollments/poll", map[string]string{
		"deviceId": GetDeviceID(),
		"secret":   session.secret,
	}, &answer)
	if ctx.Err() != nil {
		return true
	}
	if !time.Now().Before(expiresAt) {
		m.finish(session, CloudEnrollmentState{Status: CloudEnrollmentExpired})
		return true
	}
	if err != nil {
		// The cloud may be unreachable for a while. Try again at the next interval.
		cloudLogger.Warn().Err(err).Msg("cloud enrollment poll failed")
		return false
	}

	switch {
	case status == http.StatusNotFound:
		// Unknown, expired and wrong secret look the same to the cloud.
		if !time.Now().Before(expiresAt) {
			m.finish(session, CloudEnrollmentState{Status: CloudEnrollmentExpired})
		} else {
			m.fail(session, errors.New("the cloud no longer knows this enrollment"))
		}
		return true
	case status != http.StatusOK:
		// Includes rate limits and cloud outages. Try again at the next interval.
		cloudLogger.Warn().Int("status", status).Msg("cloud enrollment poll refused")
		return false
	}

	switch answer.Status {
	case "pending":
		return false
	case "rejected":
		m.finish(session, CloudEnrollmentState{Status: CloudEnrollmentRejected})
	case "approved":
		if err := m.approve(session, answer.SecretToken, answer.GoogleIdentity, answer.OIDCIssuer); err != nil {
			m.fail(session, err)
		}
	default:
		m.fail(session, errors.New("the cloud sent an unknown status"))
	}
	return true
}

// approve stores the credential. The cloud gives it out once, so a failure here cannot be retried.
// oidcIssuer is the provider the cloud signs its users in with; empty means Google, as for adoption.
func (m *cloudEnrollmentManager) approve(session *cloudEnrollmentSession, secretToken string, googleIdentity string, oidcIssuer string) error {
	if secretToken == "" {
		return errors.New("received empty secret token")
	}
	// The identity is "<audience>:<subject>". Without it the device would refuse every cloud session.
	audience, subject, found := strings.Cut(googleIdentity, ":")
	if !found || audience == "" || subject == "" {
		return errors.New("the cloud sent no usable owner identity")
	}
	// The same check as adoption. The text is not reported: it could hold anything.
	if !usableCloudOIDCIssuer(oidcIssuer) {
		return errors.New("the cloud sent an OIDC issuer that is not an http(s) URL")
	}

	localAccessMu.Lock()
	defer localAccessMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.current != session || cloudAPIURL() != session.cloudURL || config.CloudToken != "" {
		return errors.New("enrollment was cancelled before the cloud approved it")
	}
	if !time.Now().Before(session.expiresAt) {
		return errors.New("the enrollment expired before the cloud approved it")
	}

	if err := storeCloudCredential(secretToken, googleIdentity, oidcIssuer); err != nil {
		return fmt.Errorf("failed to save configuration: %w", err)
	}

	session.cancel()
	m.current = nil
	m.setState(CloudEnrollmentState{Status: CloudEnrollmentApproved, ScreenSent: session.screenSent, ByPairing: session.byPairing})
	cloudLogger.Info().Msg("cloud enrollment approved")
	return nil
}

// rpcStartCloudEnrollment sends an image of the connected computer's screen unless sendScreen is false.
func rpcStartCloudEnrollment(sendScreen *bool) (CloudEnrollmentStart, error) {
	return cloudEnrollment.start(sendScreen == nil || *sendScreen)
}

func rpcGetCloudEnrollmentState() CloudEnrollmentState {
	return cloudEnrollment.getState()
}

func rpcCancelCloudEnrollment() error {
	cloudEnrollment.cancel()
	return nil
}
