package kvm

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gwatts/rootcerts"
	"github.com/jetkvm/kvm/internal/sync"
	"golang.org/x/crypto/bcrypt"
)

// A cloud can start the enrollment of a device it reaches by address. It sends where it is
// (its URLs and CA) with proof that it may: the code the device shows, or the local password
// when the device has one. The device checks the proof and then asks that cloud for an
// enrollment, as startCloudEnrollment does. No credential goes through these routes.
//
// The routes need no login. Before the proof they change nothing in the config, and they
// tell only what handleCloudPairingInfo answers.
//
// Lock order: localAccessMu, cloudEnrollment.mu, cloudPairing.mu.

const (
	cloudPairingMaxAttempts = 5
	// A code comes onto the display at most this often.
	cloudPairingStartInterval = 30 * time.Second
	cloudPairingStartsPerHour = 10

	cloudPairingCodeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"

	cloudPairingMaxStartBody = 1 << 10
	// The CA text with its escaped line ends, and the other fields.
	cloudPairingMaxCompleteBody = extraCAMaxInput + 32<<10
	cloudPairingMaxURL          = 512

	// The caller waits for the answer, so the still of the screen gets less time than when
	// a person requests the enrollment.
	cloudPairingCaptureWait = 2 * time.Second
)

// Values of the error field of a refusal. The cloud reads the ones of 409 (adopted, pending)
// and 502 (cloud_unreachable, cloud_tls), so these statuses carry no others. It takes 400,
// 403, 422 and 429 by the status.
const (
	cloudPairingErrAdopted          = "adopted"
	cloudPairingErrPending          = "pending"
	cloudPairingErrWrongProof       = "wrong_proof"
	cloudPairingErrPasswordRequired = "password_required"
	cloudPairingErrRateLimited      = "rate_limited"
	cloudPairingErrInvalidRequest   = "invalid_request"
	cloudPairingErrInvalidURL       = "invalid_url"
	cloudPairingErrInvalidCA        = "invalid_ca"
	cloudPairingErrInvalidPassword  = "invalid_password"
	cloudPairingErrAlreadySetUp     = "already_set_up"
	cloudPairingErrUnreachable      = "cloud_unreachable"
	cloudPairingErrTLS              = "cloud_tls"
	cloudPairingErrCancelled        = "cancelled"
	cloudPairingErrSaveFailed       = "save_failed"
)

var cloudPairingNonce = regexp.MustCompile(`^[0-9a-f]{64}$`)

// cloudPairingLifetime is how long a code is good, and on the display. Tests make it shorter.
var cloudPairingLifetime = 10 * time.Minute

// cloudPairingNow is the clock of the pairing. Tests replace it.
var cloudPairingNow = time.Now

type cloudPairingRefusal struct {
	status     int
	code       string
	detail     string
	retryAfter int
}

var (
	refusedAdopted = &cloudPairingRefusal{status: http.StatusConflict, code: cloudPairingErrAdopted}
	refusedPending = &cloudPairingRefusal{status: http.StatusConflict, code: cloudPairingErrPending}
	// The pairing was ended, or the local access changed: the proof counts no more.
	refusedCancelled  = &cloudPairingRefusal{status: http.StatusForbidden, code: cloudPairingErrCancelled}
	refusedWrongProof = &cloudPairingRefusal{status: http.StatusForbidden, code: cloudPairingErrWrongProof}
)

func (r *cloudPairingRefusal) send(c *gin.Context) {
	body := gin.H{"error": r.code}
	if r.detail != "" {
		body["detail"] = r.detail
	}
	if r.retryAfter > 0 {
		c.Header("Retry-After", strconv.Itoa(r.retryAfter))
		body["retry_after"] = r.retryAfter
	}
	c.JSON(r.status, body)
}

type CloudPairingInfo struct {
	Supported bool   `json:"supported"`
	AuthMode  string `json:"authMode"`
	Adopted   bool   `json:"adopted"`
	Pending   bool   `json:"pending"`
}

type CloudPairingStart struct {
	PairingID string    `json:"pairingId"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type CloudPairingCompleteRequest struct {
	PairingID string `json:"pairingId"`
	Code      string `json:"code"`
	Password  string `json:"password"`
	// SetLocalPassword is only for a device that was never set up.
	SetLocalPassword *string `json:"setLocalPassword"`
	// PairingNonce is passed on to the cloud with the enrollment. It is not stored or logged.
	PairingNonce string `json:"pairingNonce"`
	CloudAPIURL  string `json:"cloudApiUrl"`
	CloudAppURL  string `json:"cloudAppUrl"`
	ExtraCAPEM   string `json:"extraCaPem"`
	SendScreen   *bool  `json:"sendScreen"`
}

type CloudPairingResult struct {
	DeviceID  string    `json:"deviceId"`
	UserCode  string    `json:"userCode"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// CloudPairingState is what the web page of the device shows. The code is the proof that
// lets a cloud take the device over, so only the web page gets it, no API token.
type CloudPairingState struct {
	Status    string     `json:"status"` // idle or pending
	Code      string     `json:"code,omitempty"`
	AskedBy   string     `json:"askedBy,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

// cloudPairingSession is a code that waits for its cloud.
type cloudPairingSession struct {
	id        string
	code      string
	askedBy   string
	authMode  string
	expiresAt time.Time
	attempts  int
	expiry    *time.Timer
}

// cloudPairingOperation is a proven request at work.
type cloudPairingOperation struct {
	ctx    context.Context
	cancel context.CancelFunc
	// The proof was good for this local access. The device must still have it at the end.
	authMode       string
	hashedPassword string
}

type cloudPairingManager struct {
	mu        sync.Mutex
	session   *cloudPairingSession
	operation *cloudPairingOperation
	// starts are the times of the pairings of the last hour. Nothing but time removes them:
	// they are kept in a file, so a restart does not either.
	starts       []time.Time
	startsLoaded bool
}

var cloudPairing cloudPairingManager

// cloudPairingsStored counts the pairings that replaced the cloud. localAccessMu guards it.
var cloudPairingsStored uint64

// cloudPairingAuthMode is the local access as the pairing sees it: "" is a device that was
// never set up. Whatever is neither that nor open needs the password. The caller holds
// localAccessMu.
func cloudPairingAuthMode() string {
	switch {
	case localAuthMode() == "noPassword":
		return "noPassword"
	case localAuthMode() == "" && localPasswordHash() == "":
		return ""
	}
	return "password"
}

func cloudPairingAdopted() bool {
	localAccessMu.Lock()
	defer localAccessMu.Unlock()
	return config.CloudToken != ""
}

func newCloudPairingCode() (string, error) {
	code := make([]byte, 0, 9)
	random := make([]byte, 1)
	for len(code) < 9 {
		if len(code) == 4 {
			code = append(code, '-')
			continue
		}
		if _, err := rand.Read(random); err != nil {
			return "", err
		}
		// 240 is a multiple of the 20 letters: above it some would come up more often.
		if random[0] < 240 {
			code = append(code, cloudPairingCodeAlphabet[int(random[0])%len(cloudPairingCodeAlphabet)])
		}
	}
	return string(code), nil
}

// sameSecret compares without telling by its time where the two differ, or their length.
func sameSecret(a, b string) bool {
	hashA, hashB := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(hashA[:], hashB[:]) == 1
}

// typedCloudPairingCode is a code as a person may type it: small letters, no dash, spaces.
func typedCloudPairingCode(code string) string {
	return strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(code))
}

func (p *cloudPairingManager) sessionLocked() *cloudPairingSession {
	if p.session != nil && !cloudPairingNow().Before(p.session.expiresAt) {
		p.endSessionLocked()
	}
	return p.session
}

func (p *cloudPairingManager) endSessionLocked() {
	if p.session == nil {
		return
	}
	p.session.expiry.Stop()
	p.session = nil
	requestDisplayUpdate(false, "cloud_pairing")
}

// pending reports that a code waits for its cloud or that a proven request is at work.
func (p *cloudPairingManager) pending() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.operation != nil || p.sessionLocked() != nil
}

// enrolling reports that a proven request is at work.
func (p *cloudPairingManager) enrolling() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.operation != nil
}

// endUnproven ends the pairing when nobody has proven it yet.
func (p *cloudPairingManager) endUnproven() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.operation == nil {
		p.endSessionLocked()
	}
}

func (p *cloudPairingManager) getState() CloudPairingState {
	p.mu.Lock()
	defer p.mu.Unlock()
	session := p.sessionLocked()
	if session == nil {
		if p.operation != nil {
			return CloudPairingState{Status: "pending"}
		}
		return CloudPairingState{Status: "idle"}
	}
	expiresAt := session.expiresAt
	return CloudPairingState{Status: "pending", Code: session.code, AskedBy: session.askedBy, ExpiresAt: &expiresAt}
}

// cancel ends the pairing. A request that is at work stores nothing after this, unless its
// save has begun: that one goes on to its end.
func (p *cloudPairingManager) cancel() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.operation != nil {
		p.operation.cancel()
	}
	p.endSessionLocked()
}

// refusalLocked is why no pairing can be started or completed now, whatever the proof. The
// caller holds localAccessMu.
func (p *cloudPairingManager) refusalLocked() *cloudPairingRefusal {
	if config.CloudToken != "" {
		return refusedAdopted
	}
	if cloudEnrollment.busy() {
		return refusedPending
	}
	return nil
}

// start makes a code and shows it. askedBy is the address of the caller.
func (p *cloudPairingManager) start(askedBy string) (CloudPairingStart, *cloudPairingRefusal) {
	localAccessMu.Lock()
	defer localAccessMu.Unlock()

	authMode := cloudPairingAuthMode()
	if authMode == "password" {
		return CloudPairingStart{}, &cloudPairingRefusal{status: http.StatusForbidden, code: cloudPairingErrPasswordRequired}
	}
	if refused := p.refusalLocked(); refused != nil {
		return CloudPairingStart{}, refused
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.operation != nil || p.sessionLocked() != nil {
		return CloudPairingStart{}, refusedPending
	}

	now := cloudPairingNow()
	if wait := p.startWaitLocked(now); wait > 0 {
		return CloudPairingStart{}, &cloudPairingRefusal{
			status:     http.StatusTooManyRequests,
			code:       cloudPairingErrRateLimited,
			retryAfter: int(wait/time.Second) + 1,
		}
	}

	id := make([]byte, 16)
	_, err := rand.Read(id)
	code := ""
	if err == nil {
		code, err = newCloudPairingCode()
	}
	if err != nil {
		cloudLogger.Error().Err(err).Msg("failed to create a pairing code")
		return CloudPairingStart{}, &cloudPairingRefusal{status: http.StatusInternalServerError, code: "internal"}
	}

	session := &cloudPairingSession{
		id:        hex.EncodeToString(id),
		code:      code,
		askedBy:   askedBy,
		authMode:  authMode,
		expiresAt: now.Add(cloudPairingLifetime).UTC(),
	}
	session.expiry = time.AfterFunc(cloudPairingLifetime, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.session == session {
			p.endSessionLocked()
		}
	})
	p.starts = append(p.starts, now)
	saveCloudPairingStarts(p.starts)
	p.session = session
	requestDisplayUpdate(false, "cloud_pairing")
	cloudLogger.Info().Str("askedBy", askedBy).Msg("cloud pairing started")
	return CloudPairingStart{PairingID: session.id, ExpiresAt: session.expiresAt}, nil
}

// startWaitLocked is how long the next start has to wait.
func (p *cloudPairingManager) startWaitLocked(now time.Time) time.Duration {
	if !p.startsLoaded {
		p.starts, p.startsLoaded = loadCloudPairingStarts(now), true
	}
	for len(p.starts) > 0 && now.Sub(p.starts[0]) >= time.Hour {
		p.starts = p.starts[1:]
	}
	if len(p.starts) == 0 {
		return 0
	}
	wait := cloudPairingStartInterval - now.Sub(p.starts[len(p.starts)-1])
	if len(p.starts) >= cloudPairingStartsPerHour {
		wait = max(wait, time.Hour-now.Sub(p.starts[0]))
	}
	return wait
}

// proveCode takes the code of the running pairing. Every refusal of a proof is the same: it
// does not tell a wrong id from a wrong code or a pairing that has ended.
func (p *cloudPairingManager) proveCode(ctx context.Context, id, code string) (*cloudPairingOperation, *cloudPairingRefusal) {
	localAccessMu.Lock()
	defer localAccessMu.Unlock()
	authMode := cloudPairingAuthMode()
	if authMode == "password" {
		// The password was set a moment ago.
		return nil, refusedWrongProof
	}
	if refused := p.refusalLocked(); refused != nil {
		return nil, refused
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.operation != nil {
		return nil, refusedPending
	}
	session := p.sessionLocked()
	// A wrong id does not count as an attempt: only the one who started the pairing knows
	// it, and nobody else can use up the attempts.
	if session == nil || session.authMode != authMode || !sameSecret(id, session.id) {
		return nil, refusedWrongProof
	}
	if !sameSecret(typedCloudPairingCode(code), typedCloudPairingCode(session.code)) {
		session.attempts++
		if session.attempts >= cloudPairingMaxAttempts {
			cloudLogger.Warn().Msg("cloud pairing ended after too many wrong codes")
			p.endSessionLocked()
		}
		return nil, refusedWrongProof
	}
	return p.beginLocked(ctx, authMode), nil
}

// provePassword takes the local password. check is the check of the local login, with its
// rate limit.
func (p *cloudPairingManager) provePassword(ctx context.Context, check func() (passwordCheckResult, int)) (*cloudPairingOperation, *cloudPairingRefusal) {
	localAccessMu.Lock()
	hashedPassword := localPasswordHash()
	refused := p.refusalLocked()
	localAccessMu.Unlock()
	if refused != nil {
		return nil, refused
	}
	if p.pending() {
		return nil, refusedPending
	}

	switch result, retryAfter := check(); result {
	case passwordLockedOut:
		return nil, &cloudPairingRefusal{status: http.StatusTooManyRequests, code: cloudPairingErrRateLimited, retryAfter: retryAfter}
	case passwordWrong:
		return nil, refusedWrongProof
	}

	localAccessMu.Lock()
	defer localAccessMu.Unlock()
	if cloudPairingAuthMode() != "password" || localPasswordHash() != hashedPassword {
		return nil, refusedWrongProof
	}
	if refused := p.refusalLocked(); refused != nil {
		return nil, refused
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.operation != nil || p.sessionLocked() != nil {
		return nil, refusedPending
	}
	return p.beginLocked(ctx, "password"), nil
}

func (p *cloudPairingManager) beginLocked(ctx context.Context, authMode string) *cloudPairingOperation {
	operation := &cloudPairingOperation{authMode: authMode, hashedPassword: localPasswordHash()}
	operation.ctx, operation.cancel = context.WithCancel(ctx)
	p.operation = operation
	return operation
}

func (p *cloudPairingManager) finish(operation *cloudPairingOperation, done bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	operation.cancel()
	p.operation = nil
	if done {
		p.endSessionLocked()
	}
}

// complete checks the proof, asks the cloud for an enrollment and stores the cloud. A
// refusal after a right code leaves the pairing as it is, so the caller can try again.
func (p *cloudPairingManager) complete(ctx context.Context, request CloudPairingCompleteRequest, checkPassword func() (passwordCheckResult, int)) (CloudPairingResult, *cloudPairingRefusal) {
	localAccessMu.Lock()
	authMode := cloudPairingAuthMode()
	localAccessMu.Unlock()

	var operation *cloudPairingOperation
	var refused *cloudPairingRefusal
	if authMode == "password" {
		operation, refused = p.provePassword(ctx, checkPassword)
	} else {
		operation, refused = p.proveCode(ctx, request.PairingID, request.Code)
	}
	if refused != nil {
		return CloudPairingResult{}, refused
	}
	done := false
	defer func() { p.finish(operation, done) }()

	change, refused := newCloudPairingChange(operation, request)
	if refused != nil {
		return CloudPairingResult{}, refused
	}
	paired := &pairedCloudEnrollment{
		ctx:      operation.ctx,
		cloudURL: change.apiURL,
		nonce:    request.PairingNonce,
		commit:   change.commit,
	}
	if change.ca != nil {
		transport := transportWithRoots(change.roots)
		defer transport.CloseIdleConnections()
		paired.transport = transport
	}

	started, err := cloudEnrollment.startWith(request.SendScreen == nil || *request.SendScreen, paired)
	if err != nil {
		refused := cloudPairingStartRefusal(err)
		if refused == refusedCancelled && cloudPairingAdopted() {
			// It was the adoption that ended the pairing.
			refused = refusedAdopted
		}
		cloudLogger.Warn().Str("reason", refused.code).Str("detail", refused.detail).Msg("cloud pairing did not start an enrollment")
		return CloudPairingResult{}, refused
	}
	done = true
	if operation.authMode == "" {
		updateMdnsTXT()
	}
	if publicIPState != nil {
		publicIPState.SetCloudflareEndpoint(change.apiURL)
	}
	cloudLogger.Info().Msg("cloud pairing completed")
	return CloudPairingResult{DeviceID: GetDeviceID(), UserCode: started.UserCode, ExpiresAt: started.ExpiresAt}, nil
}

// cloudPairingSaveError says that the device could not store the cloud.
type cloudPairingSaveError struct{ err error }

func (e *cloudPairingSaveError) Error() string { return "failed to store the cloud: " + e.err.Error() }
func (e *cloudPairingSaveError) Unwrap() error { return e.err }

// cloudPairingStartRefusal turns the error of the enrollment into an answer. The details
// are texts of this app: an error of the HTTP client can hold text of the other side.
func cloudPairingStartRefusal(err error) *cloudPairingRefusal {
	unavailable := func(code, detail string) *cloudPairingRefusal {
		return &cloudPairingRefusal{status: http.StatusBadGateway, code: code, detail: detail}
	}
	var (
		saveError      *cloudPairingSaveError
		verification   *tls.CertificateVerificationError
		authority      x509.UnknownAuthorityError
		hostname       x509.HostnameError
		invalid        x509.CertificateInvalidError
		notTLS         tls.RecordHeaderError
		alert          tls.AlertError
		transportError *url.Error
	)
	switch {
	case errors.Is(err, errCloudEnrollmentAdopted):
		return refusedAdopted
	case errors.Is(err, errCloudEnrollmentPending), errors.Is(err, errCloudEnrollmentResetting):
		return refusedPending
	case errors.Is(err, errCloudEnrollmentCancelled):
		return refusedCancelled
	case errors.As(err, &saveError):
		cloudLogger.Error().Err(err).Msg("cloud pairing could not be stored")
		return &cloudPairingRefusal{status: http.StatusInternalServerError, code: cloudPairingErrSaveFailed}
	case errors.Is(err, errCloudRedirected):
		return unavailable(cloudPairingErrUnreachable, errCloudRedirected.Error())
	case errors.As(err, &authority):
		return unavailable(cloudPairingErrTLS, "the certificate of the cloud is not signed by a CA the device trusts")
	case errors.As(err, &hostname):
		return unavailable(cloudPairingErrTLS, "the certificate of the cloud is for another name")
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return unavailable(cloudPairingErrTLS, "the certificate of the cloud is not valid at the time of the device's clock")
	case errors.As(err, &verification), errors.As(err, &invalid):
		return unavailable(cloudPairingErrTLS, "the certificate of the cloud does not verify")
	case errors.As(err, &notTLS), errors.As(err, &alert), errors.Is(err, http.ErrSchemeMismatch):
		return unavailable(cloudPairingErrTLS, "the cloud does not answer with TLS the device can use")
	case errors.As(err, &transportError):
		return unavailable(cloudPairingErrUnreachable, "the device cannot reach the cloud")
	}
	// The cloud answered, but not with an enrollment. These texts are fixed.
	return unavailable(cloudPairingErrUnreachable, err.Error())
}

// cloudPairingURL is the URL of a cloud as it is stored: https, with a host, without
// credentials and without anything that a path cannot be added to.
func cloudPairingURL(raw string) (string, bool) {
	if len(raw) > cloudPairingMaxURL {
		return "", false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.Opaque != "" ||
		parsed.User != nil || strings.ContainsAny(raw, "?#\\") {
		return "", false
	}
	if port := parsed.Port(); port != "" {
		if number, err := strconv.ParseUint(port, 10, 16); err != nil || number == 0 {
			return "", false
		}
	} else if strings.HasSuffix(parsed.Host, ":") {
		return "", false
	}
	return strings.TrimRight(parsed.String(), "/"), true
}

// cloudPairingChange is what a pairing stores.
type cloudPairingChange struct {
	operation *cloudPairingOperation
	apiURL    string
	appURL    string
	ca        []byte // the certificates to add, as canonical PEM, nil when the cloud sent none
	roots     *x509.CertPool
	// newHash is the password that sets the device up, "" for none.
	newHash string
}

func newCloudPairingChange(operation *cloudPairingOperation, request CloudPairingCompleteRequest) (*cloudPairingChange, *cloudPairingRefusal) {
	invalid := func(code, detail string) (*cloudPairingChange, *cloudPairingRefusal) {
		return nil, &cloudPairingRefusal{status: http.StatusBadRequest, code: code, detail: detail}
	}
	if !cloudPairingNonce.MatchString(request.PairingNonce) {
		return invalid(cloudPairingErrInvalidRequest, "pairingNonce must be 64 lower-case hex characters")
	}
	change := &cloudPairingChange{operation: operation}
	var ok bool
	if change.apiURL, ok = cloudPairingURL(request.CloudAPIURL); !ok {
		return invalid(cloudPairingErrInvalidURL, "cloudApiUrl must be an https URL without credentials, query or fragment")
	}
	if change.appURL, ok = cloudPairingURL(request.CloudAppURL); !ok {
		return invalid(cloudPairingErrInvalidURL, "cloudAppUrl must be an https URL without credentials, query or fragment")
	}
	if request.ExtraCAPEM != "" {
		candidate := buildExtraCA(request.ExtraCAPEM)
		if candidate.check.Error != "" {
			return invalid(cloudPairingErrInvalidCA, candidate.check.Error)
		}
		change.ca = candidate.pem
		_, merged, _, err := extraCAFileWith(candidate.pem)
		if errors.Is(err, errExtraCAUnusable) {
			return invalid(cloudPairingErrInvalidCA, extraCAErrTooLarge)
		} else if err != nil {
			cloudLogger.Error().Err(err).Msg("cloud pairing cannot be stored")
			return nil, &cloudPairingRefusal{status: http.StatusInternalServerError, code: cloudPairingErrSaveFailed}
		}
		// The roots the device has once the pairing is stored.
		change.roots = rootcerts.ServerCertPool().Clone()
		for _, cert := range usableExtraCAs(merged) {
			change.roots.AddCert(cert)
		}
	}
	if operation.authMode != "" && request.SetLocalPassword != nil {
		return nil, &cloudPairingRefusal{
			status: http.StatusUnprocessableEntity,
			code:   cloudPairingErrAlreadySetUp,
			detail: "the device is set up already: setLocalPassword cannot be used",
		}
	}
	if request.SetLocalPassword != nil {
		password := *request.SetLocalPassword
		switch {
		case len(password) < MinPasswordLength:
			return invalid(cloudPairingErrInvalidPassword, fmt.Sprintf("the password must be at least %d characters", MinPasswordLength))
		case len(password) > MaxPasswordLength:
			return invalid(cloudPairingErrInvalidPassword, fmt.Sprintf("the password must be at most %d characters", MaxPasswordLength))
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return nil, &cloudPairingRefusal{status: http.StatusInternalServerError, code: "internal"}
		}
		change.newHash = string(hash)
	}
	return change, nil
}

// applyTo puts the change into a config.
func (change *cloudPairingChange) applyTo(c *Config) {
	c.CloudURL, c.CloudAppURL = change.apiURL, change.appURL
	if change.operation.authMode != "" {
		return
	}
	c.LocalAuthMode = "noPassword"
	if change.newHash != "" {
		c.LocalAuthMode, c.HashedPassword = "password", change.newHash
	}
}

// commit stores the change, all of it or nothing. The caller holds localAccessMu.
func (change *cloudPairingChange) commit() error {
	if config.CloudToken != "" {
		return errCloudEnrollmentAdopted
	}
	if cloudPairingAuthMode() != change.operation.authMode || localPasswordHash() != change.operation.hashedPassword {
		// The device was set up, or its password changed, since the proof.
		return errCloudEnrollmentCancelled
	}

	if err := change.save(); err != nil {
		if errors.Is(err, errCloudEnrollmentCancelled) {
			return err
		}
		return &cloudPairingSaveError{err}
	}
	if change.ca != nil {
		pool, _ := rootPoolWithExtraCA(extraCAPath)
		pairedCloudTransport.Store(transportWithRoots(pool))
	}
	return nil
}

func handleCloudPairingInfo(c *gin.Context) {
	localAccessMu.Lock()
	info := CloudPairingInfo{Supported: true, AuthMode: cloudPairingAuthMode(), Adopted: config.CloudToken != ""}
	localAccessMu.Unlock()
	info.Pending = cloudEnrollment.busy() || cloudPairing.pending()
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, info)
}

// readCloudPairingBody reads one JSON object of at most limit bytes.
func readCloudPairingBody(c *gin.Context, limit int64, out any) bool {
	// The whole body is read: the server sees that a caller has gone only after that.
	data, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, limit))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		(&cloudPairingRefusal{status: http.StatusBadRequest, code: cloudPairingErrInvalidRequest, detail: "the body is too large"}).send(c)
		return false
	}
	if err != nil || !strings.HasPrefix(strings.TrimLeft(string(data), " \t\r\n"), "{") || json.Unmarshal(data, out) != nil {
		(&cloudPairingRefusal{status: http.StatusBadRequest, code: cloudPairingErrInvalidRequest, detail: "the body must be one JSON object"}).send(c)
		return false
	}
	return true
}

func handleCloudPairingStart(c *gin.Context) {
	if !readCloudPairingBody(c, cloudPairingMaxStartBody, &struct{}{}) {
		return
	}
	started, refused := cloudPairing.start(c.ClientIP())
	if refused != nil {
		refused.send(c)
		return
	}
	c.JSON(http.StatusCreated, started)
}

func handleCloudPairingComplete(c *gin.Context) {
	var request CloudPairingCompleteRequest
	if !readCloudPairingBody(c, cloudPairingMaxCompleteBody, &request) {
		return
	}
	// When the caller hangs up nobody claims the enrollment, so it is not started.
	result, refused := cloudPairing.complete(c.Request.Context(), request, func() (passwordCheckResult, int) {
		return checkPassword(c, request.Password)
	})
	if refused != nil {
		refused.send(c)
		return
	}
	c.JSON(http.StatusOK, result)
}

// neverSetUpMiddleware lets a request through only while the device was never set up.
func neverSetUpMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		localAccessMu.Lock()
		neverSetUp := cloudPairingAuthMode() == ""
		localAccessMu.Unlock()
		if !neverSetUp {
			refusedLocalPairing(c)
			return
		}
		c.Next()
	}
}

func refusedLocalPairing(c *gin.Context) {
	c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "not_found"})
}

// handleCloudPairingLocal is getCloudPairingState for the setup page. Before the setup there
// is no session, and whoever reaches the device can set it up. After it the code is for a
// session only. The mode and the code are read under the lock of the setup, so no request
// gets a code of a device that has just been set up.
func handleCloudPairingLocal(c *gin.Context) {
	localAccessMu.Lock()
	neverSetUp, state := cloudPairingAuthMode() == "", CloudPairingState{}
	if neverSetUp {
		state = cloudPairing.getState()
	}
	localAccessMu.Unlock()
	if !neverSetUp {
		refusedLocalPairing(c)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, state)
}

func handleCloudPairingLocalCancel(c *gin.Context) {
	if !readCloudPairingBody(c, cloudPairingMaxStartBody, &struct{}{}) {
		return
	}
	localAccessMu.Lock()
	neverSetUp := cloudPairingAuthMode() == ""
	if neverSetUp {
		cloudPairing.cancel()
	}
	localAccessMu.Unlock()
	if !neverSetUp {
		refusedLocalPairing(c)
		return
	}
	c.Status(http.StatusNoContent)
}

func rpcGetCloudPairingState() CloudPairingState {
	return cloudPairing.getState()
}

func rpcCancelCloudPairing() error {
	cloudPairing.cancel()
	return nil
}
