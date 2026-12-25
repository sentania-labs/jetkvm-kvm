package kvm

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jetkvm/kvm/internal/sync"
)

const (
	cloudEnrollmentDefaultInterval = 5
	// An interval above this is not believed. The device never polls faster than the cloud asks.
	cloudEnrollmentMaxInterval = 300
	// The cloud lets an enrollment live for up to 7 days by its own clock. The hour on top is
	// meant: a clock of the device that is behind sees more than 7 days. A longer lifetime is
	// not believed, neither from the cloud nor from storage.
	cloudEnrollmentMaxLifetime = 7*24*time.Hour + time.Hour
	// An enrollment that a pairing starts is claimed by its cloud right away.
	cloudPairedEnrollmentMaxLifetime = 25 * time.Hour
	// An enrollment that is not new is polled at this interval, or at the one the cloud asked
	// for when that is longer.
	cloudEnrollmentSlowInterval = 60
	// The device waits as long as a 429 of the cloud says. No limit of the cloud is longer than
	// an enrollment lives.
	cloudEnrollmentMaxRetryAfter = int64(cloudEnrollmentMaxLifetime / time.Second)
	cloudEnrollmentMaxResponse   = 64 << 10
)

// cloudEnrollmentUserCode is the shape of a user code: 8 characters without vowels or look-alikes, with a dash.
var cloudEnrollmentUserCode = regexp.MustCompile(`^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$`)

// cloudEnrollmentWithdrawTimeout is the longest the device waits for the cloud to take a
// withdrawal. Tests make it shorter.
var cloudEnrollmentWithdrawTimeout = 5 * time.Second

// cloudEnrollmentIntervalUnit is the unit of the poll interval the cloud sends. Tests make it shorter.
var cloudEnrollmentIntervalUnit = time.Second

// cloudEnrollmentNewPeriod is how long an enrollment counts as new: the device polls at the
// interval of the cloud, and the built-in display may show the page with the code. Tests make
// it shorter.
var cloudEnrollmentNewPeriod = 15 * time.Minute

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
	// startedAt is when this process got the enrollment from the cloud.
	startedAt time.Time
	// resumed is set when an earlier run of the app started the enrollment.
	resumed bool
	// stored is set when the enrollment outlives a restart.
	stored bool
	// record is what storage has of a stored enrollment. Only the poll uses it, and the two
	// below, once the enrollment is pending.
	record storedCloudEnrollment
	// hold is the wait after the last poll, when the cloud refused it as one too many.
	hold time.Duration
	// failing is set when the last poll got no usable answer.
	failing bool
}

// clockTrusted reports that the clock can tell if the enrollment has expired. When this
// process started it, the lifetime was checked against the clock.
func (s *cloudEnrollmentSession) clockTrusted() bool {
	return !s.resumed || cloudEnrollmentClockSet()
}

// overlong reports that storage gave an expiry that no cloud gives.
func (s *cloudEnrollmentSession) overlong() bool {
	return s.resumed && s.clockTrusted() && time.Until(s.expiresAt) > cloudEnrollmentMaxLifetime
}

func (s *cloudEnrollmentSession) expired() bool {
	return s.clockTrusted() && !time.Now().Before(s.expiresAt)
}

// isNew is cloudEnrollmentNewPeriod.
func (s *cloudEnrollmentSession) isNew() bool {
	return !s.resumed && time.Since(s.startedAt) < cloudEnrollmentNewPeriod
}

func cloudEnrollmentSlow(interval time.Duration) time.Duration {
	return max(interval, cloudEnrollmentSlowInterval*cloudEnrollmentIntervalUnit)
}

type cloudEnrollmentManager struct {
	// startMu lets one start at a time reach the cloud.
	startMu sync.Mutex
	mu      sync.Mutex
	state   CloudEnrollmentState
	current *cloudEnrollmentSession
	// started is what the running enrollment answered at start.
	started CloudEnrollmentStart
	// refusedBy is the cloud that refused a start as one too many, until refusedUntil.
	refusedBy    string
	refusedUntil time.Time
	wg           sync.WaitGroup
	// resetting is set from a reset of the config to the reboot after it. No enrollment starts.
	resetting bool
	// leftover is set while storage has an enrollment that ended and could not be removed.
	// removal is the next try.
	leftover bool
	removal  *time.Timer
	// withdrawals counts the requests that tell the cloud about a cancelled enrollment.
	withdrawals sync.WaitGroup
}

var cloudEnrollment cloudEnrollmentManager

var (
	errCloudEnrollmentPending   = errors.New("an enrollment is waiting for approval")
	errCloudEnrollmentCancelled = errors.New("enrollment was cancelled")
	errCloudEnrollmentAdopted   = errors.New("device is already adopted by a cloud account")
	errCloudEnrollmentPairing   = errors.New("a pairing started from a cloud is pending")
	errCloudEnrollmentResetting = errors.New("the device is being reset")
	errCloudRedirected          = errors.New("the cloud redirected the request")
	// errCloudEnrollmentLeftover is the answer to a request that ended the enrollment.
	errCloudEnrollmentLeftover = errors.New("the enrollment ended, but it could not be removed from storage and may return after a restart")
)

// cloudUnreachableError is a request that got no answer. The error of the HTTP client can hold
// text of the other side, such as the address of a redirect, so only a fixed text is shown.
type cloudUnreachableError struct{ err error }

func (e *cloudUnreachableError) Unwrap() error { return e.err }

func (e *cloudUnreachableError) Error() string {
	const text = "failed to reach the cloud"
	var (
		timeout      net.Error
		name         *net.DNSError
		verification *tls.CertificateVerificationError
		notTLS       tls.RecordHeaderError
		alert        tls.AlertError
	)
	switch {
	case errors.Is(e.err, errCloudRedirected):
		return text + ": it redirected the request"
	case errors.As(e.err, &name):
		return text + ": its name was not found"
	case errors.As(e.err, &verification):
		return text + ": its certificate does not verify"
	case errors.As(e.err, &notTLS), errors.As(e.err, &alert), errors.Is(e.err, http.ErrSchemeMismatch):
		return text + ": it does not answer with TLS the device can use"
	case errors.Is(e.err, syscall.ECONNREFUSED):
		return text + ": it refused the connection"
	case errors.As(e.err, &timeout) && timeout.Timeout():
		return text + ": it did not answer in time"
	}
	return text
}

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

// cloudEnrollmentPostVia sends one JSON request to the cloud and decodes a 2xx answer into out.
// It returns the status code. The body of an error answer is not read, and with a nil out no
// body is read at all.
func cloudEnrollmentPostVia(ctx context.Context, transport http.RoundTripper, cloudURL string, path string, body any, out any) (int, error) {
	status, _, err := cloudEnrollmentRequest(ctx, transport, cloudURL, path, body, out)
	return status, err
}

// cloudEnrollmentRetryAfter is how long a 429 asks to wait, 0 when it does not say. It says so
// in seconds or as a date. The date counts from the clock of the cloud: the one of the device
// may not be set.
func cloudEnrollmentRetryAfter(resp *http.Response) time.Duration {
	if resp.StatusCode != http.StatusTooManyRequests {
		return 0
	}
	header := resp.Header.Get("Retry-After")
	seconds, err := strconv.ParseInt(header, 10, 64)
	if err != nil {
		until, err := http.ParseTime(header)
		if err != nil {
			return 0
		}
		now, err := http.ParseTime(resp.Header.Get("Date"))
		if err != nil {
			now = time.Now()
		}
		seconds = int64(until.Sub(now) / time.Second)
	}
	if seconds <= 0 {
		return 0
	}
	return time.Duration(min(seconds, cloudEnrollmentMaxRetryAfter)) * cloudEnrollmentIntervalUnit
}

// cloudEnrollmentRequest also returns the wait that a 429 asks for.
func cloudEnrollmentRequest(ctx context.Context, transport http.RoundTripper, cloudURL string, path string, body any, out any) (int, time.Duration, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to encode the request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cloudURL+path, bytes.NewReader(payload))
	if err != nil {
		return 0, 0, fmt.Errorf("failed to create the request: %w", err)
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
		return 0, 0, &cloudUnreachableError{err}
	}
	defer resp.Body.Close()

	if out == nil || resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, cloudEnrollmentRetryAfter(resp), nil
	}
	// The text of a bad answer is not reported: it could hold anything.
	decoder := json.NewDecoder(io.LimitReader(resp.Body, cloudEnrollmentMaxResponse))
	if err := decoder.Decode(out); err != nil {
		return resp.StatusCode, 0, errors.New("the cloud sent an answer that cannot be read")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return resp.StatusCode, 0, errors.New("the cloud sent data after its answer")
	}
	return resp.StatusCode, 0, nil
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

// cloudEnrollmentRefusal is the error of a start that the cloud takes only after the wait.
func cloudEnrollmentRefusal(wait time.Duration) error {
	minutes := int64((wait + time.Minute - 1) / time.Minute)
	return fmt.Errorf("the cloud refused the enrollment: status %d, try again in %d min", http.StatusTooManyRequests, minutes)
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
	case m.resetting:
		refused = errCloudEnrollmentResetting
	case paired == nil && cloudPairing.enrolling():
		refused = errCloudEnrollmentPairing
	case paired == nil && config.CloudToken == "" && m.refusedBy == cloudURL && time.Now().Before(m.refusedUntil):
		refused = cloudEnrollmentRefusal(time.Until(m.refusedUntil))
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
	if _, err := cryptorand.Read(raw); err != nil {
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
	status, retryAfter, err := cloudEnrollmentRequest(ctx, transport, cloudURL, "/devices/enrollments", request, &created)

	maxLifetime := cloudEnrollmentMaxLifetime
	if paired != nil {
		maxLifetime = cloudPairedEnrollmentMaxLifetime
	}
	if err == nil {
		switch {
		case status == http.StatusConflict:
			err = errors.New("the cloud already has this device")
		case retryAfter > 0:
			err = cloudEnrollmentRefusal(retryAfter)
		case status != http.StatusCreated:
			err = fmt.Errorf("the cloud refused the enrollment: status %d", status)
		case !cloudEnrollmentUserCode.MatchString(created.UserCode) || time.Until(created.ExpiresAt) <= 0 ||
			time.Until(created.ExpiresAt) > maxLifetime ||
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
	if paired == nil && retryAfter > 0 {
		m.refusedBy, m.refusedUntil = cloudURL, time.Now().Add(retryAfter)
	}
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
		err = paired.commit()
	}
	if err != nil {
		if status >= 200 && status <= 299 {
			// The cloud has an enrollment that the device does not go on with. Its expiry may
			// be what the device does not believe.
			m.withdraw(transport, session, time.Now().Add(cloudEnrollmentWithdrawTimeout))
		}
		cancel()
		m.current = nil
		return CloudEnrollmentStart{}, err
	}

	seconds := created.Interval
	if seconds <= 0 {
		seconds = cloudEnrollmentDefaultInterval
	}
	session.expiresAt = created.ExpiresAt
	session.screenSent = screenSent
	session.startedAt = time.Now()
	if paired == nil {
		session.record = storedCloudEnrollment{
			CloudURL:   cloudURL,
			Secret:     secret,
			UserCode:   created.UserCode,
			ExpiresAt:  created.ExpiresAt,
			Interval:   seconds,
			ScreenSent: screenSent,
		}
		session.stored = m.storeLocked(session.record)
	}
	m.pendLocked(session, CloudEnrollmentStart{UserCode: created.UserCode, ExpiresAt: created.ExpiresAt, Interval: seconds})

	cloudLogger.Info().Time("expiresAt", created.ExpiresAt).Bool("screenSent", screenSent).Msg("cloud enrollment started")
	return m.started, nil
}

// pendLocked makes the session the enrollment that waits for approval, and polls for it. The
// caller holds mu.
func (m *cloudEnrollmentManager) pendLocked(session *cloudEnrollmentSession, started CloudEnrollmentStart) {
	ctx, cancel := context.WithCancel(context.Background())
	if session.cancel != nil {
		// The context of the start has done its work.
		session.cancel()
	}
	session.cancel = cancel
	m.current = session
	m.started = started
	expiresAt := started.ExpiresAt
	userCode := started.UserCode
	if session.byPairing {
		// Its cloud has the code. Nobody types it.
		userCode = ""
	}
	m.setState(CloudEnrollmentState{
		Status:     CloudEnrollmentPending,
		UserCode:   userCode,
		ExpiresAt:  &expiresAt,
		ScreenSent: session.screenSent,
		ByPairing:  session.byPairing,
	})

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.poll(ctx, session, time.Duration(started.Interval)*cloudEnrollmentIntervalUnit)
	}()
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
	m.cancelLocked()
}

func (m *cloudEnrollmentManager) cancelLocked() {
	if session := m.current; session != nil {
		session.cancel()
		m.current = nil
		// Only an enrollment that has a code and has not ended is known to the cloud as pending.
		if m.state.Status == CloudEnrollmentPending && !session.expired() {
			expiresAt := session.expiresAt
			if !session.clockTrusted() {
				expiresAt = time.Now().Add(cloudEnrollmentWithdrawTimeout)
			}
			m.withdraw(cloudTransport(), session, expiresAt)
		}
	}
	// The file goes whatever the cloud answers, also one that no session belongs to.
	m.unstoreLocked()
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

// busy reports that an enrollment is waiting for approval or is being asked for, or that the
// device is being reset.
func (m *cloudEnrollmentManager) busy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.current != nil || m.resetting
}

// displayCode is the user code of the pending enrollment for the built-in display, or "".
// isNew says that the page with the code may take the display.
func (m *cloudEnrollmentManager) displayCode() (code string, isNew bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.current == nil || m.state.Status != CloudEnrollmentPending || m.state.ByPairing {
		return "", false
	}
	return m.state.UserCode, m.current.isNew()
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
	m.unstoreLocked()
	state.ScreenSent, state.ByPairing = session.screenSent, session.byPairing
	m.setState(state)
}

func (m *cloudEnrollmentManager) fail(session *cloudEnrollmentSession, err error) {
	cloudLogger.Warn().Err(err).Msg("cloud enrollment failed")
	m.finish(session, CloudEnrollmentState{Status: CloudEnrollmentFailed, Error: err.Error()})
}

// poll asks the cloud until the enrollment ends: at the interval of the cloud while the
// enrollment is new, then more slowly, because it can wait for days.
func (m *cloudEnrollmentManager) poll(ctx context.Context, session *cloudEnrollmentSession, interval time.Duration) {
	delay := interval
	if session.resumed {
		delay = resumedPollDelay(interval)
	} else {
		// The page with the code leaves the display.
		page := time.AfterFunc(cloudEnrollmentNewPeriod, func() {
			requestDisplayUpdate(false, "cloud_enrollment")
		})
		defer page.Stop()
	}

	started := time.Now()
	next := started.Add(delay)
	// left is how long the next poll has to wait. The first one after a restart also waits as
	// long as the cloud said before it. When that ends is only known by a clock that is set.
	held := session.record.wait()
	left := func() time.Duration {
		if held == 0 {
			return time.Until(next)
		}
		hold := held - time.Since(started)
		if session.clockTrusted() {
			hold = min(hold, time.Until(session.record.NotBefore))
		}
		return max(hold, time.Until(next))
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		// The clock can be set while the enrollment waits, so the expiry is looked at again
		// every time.
		if session.expired() {
			m.finish(session, CloudEnrollmentState{Status: CloudEnrollmentExpired})
			return
		}
		if session.overlong() {
			m.withdraw(cloudTransport(), session, time.Now().Add(cloudEnrollmentWithdrawTimeout))
			m.fail(session, errors.New("the stored enrollment cannot be used"))
			return
		}
		if left() <= 0 {
			if done := m.pollOnce(ctx, session); done {
				return
			}
			held = 0
			delay = max(interval, session.hold)
			if !session.isNew() {
				delay = max(delay, cloudEnrollmentSlow(interval))
			}
			next = time.Now().Add(delay)
		}
		wait := left()
		if session.clockTrusted() {
			wait = min(wait, max(time.Until(session.expiresAt), time.Millisecond))
		} else {
			// The clock can be set any time.
			wait = min(wait, cloudEnrollmentSlow(0))
		}
		timer.Reset(wait)
	}
}

// pollOnce asks the cloud once. It returns true when the enrollment has ended.
func (m *cloudEnrollmentManager) pollOnce(ctx context.Context, session *cloudEnrollmentSession) bool {
	var answer struct {
		Status         string `json:"status"`
		SecretToken    string `json:"secretToken"`
		GoogleIdentity string `json:"googleIdentity"`
		OIDCIssuer     string `json:"oidcIssuer"`
	}
	pollCtx := ctx
	if session.clockTrusted() {
		// A poll cannot outlive the enrollment.
		var cancelPoll context.CancelFunc
		pollCtx, cancelPoll = context.WithDeadline(ctx, session.expiresAt)
		defer cancelPoll()
	}
	status, retryAfter, err := cloudEnrollmentRequest(pollCtx, cloudTransport(), session.cloudURL, "/devices/enrollments/poll", map[string]string{
		"deviceId": GetDeviceID(),
		"secret":   session.secret,
	}, &answer)
	if ctx.Err() != nil {
		return true
	}
	if session.expired() {
		m.finish(session, CloudEnrollmentState{Status: CloudEnrollmentExpired})
		return true
	}
	hold := time.Duration(0)
	if status == http.StatusTooManyRequests {
		// Devices that were refused together do not come back together.
		hold = max(retryAfter, cloudEnrollmentSlow(0)) + rand.N(cloudEnrollmentSlow(0))
	}
	m.hold(session, hold)
	// An outage can last for hours. Only its first poll is a warning.
	failed := cloudLogger.Warn()
	if session.failing {
		failed = cloudLogger.Debug()
	}
	session.failing = err != nil || (status != http.StatusOK && status != http.StatusNotFound)
	if err != nil {
		// The cloud may be unreachable for a while. Try again at the next interval.
		failed.Err(err).Msg("cloud enrollment poll failed")
		return false
	}

	switch {
	case status == http.StatusNotFound:
		// Unknown, expired and wrong secret look the same to the cloud.
		m.fail(session, errors.New("the cloud no longer knows this enrollment"))
		return true
	case status != http.StatusOK:
		// Includes rate limits and cloud outages. Try again at the next interval.
		failed.Int("status", status).Msg("cloud enrollment poll refused")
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
	if session.expired() {
		return errors.New("the enrollment expired before the cloud approved it")
	}

	if err := storeCloudCredential(secretToken, googleIdentity, oidcIssuer); err != nil {
		return fmt.Errorf("failed to save configuration: %w", err)
	}

	session.cancel()
	m.current = nil
	m.unstoreLocked()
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
	return cloudEnrollment.leftoverError()
}
