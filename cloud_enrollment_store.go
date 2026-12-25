package kvm

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"
)

// cloudEnrollmentPath keeps the pending enrollment, so it goes on after a restart of the app
// or a reboot. It holds the secret of the enrollment: only the owner can read it, and it is
// removed when the enrollment ends.
var cloudEnrollmentPath = "/userdata/jetkvm/cloud-enrollment.json"

// cloudEnrollmentClockSet reports that the clock of the device is known to be right. After a
// reboot it is not until the first time sync. Tests replace it.
var cloudEnrollmentClockSet = func() bool {
	return timeSync != nil && timeSync.IsSyncSuccess()
}

type storedCloudEnrollment struct {
	CloudURL   string    `json:"cloud_url"`
	Secret     string    `json:"secret"`
	UserCode   string    `json:"user_code"`
	ExpiresAt  time.Time `json:"expires_at"`
	Interval   int       `json:"interval"`
	ScreenSent bool      `json:"screen_sent"`
}

func (s storedCloudEnrollment) usable() bool {
	secret, err := hex.DecodeString(s.Secret)
	return err == nil && len(secret) == 32 && s.CloudURL != "" && !s.ExpiresAt.IsZero() &&
		cloudEnrollmentUserCode.MatchString(s.UserCode) &&
		s.Interval > 0 && s.Interval <= cloudEnrollmentMaxInterval
}

// save writes the enrollment. When it fails, no file is left: the enrollment goes on, and
// ends with the app.
func (s storedCloudEnrollment) save() bool {
	data, err := json.Marshal(s)
	if err == nil {
		err = writeFileAtomic(cloudEnrollmentPath, data, 0o600)
	}
	if err != nil {
		cloudLogger.Warn().Err(err).Msg("the cloud enrollment is not stored and will not outlive a restart")
		removeStoredCloudEnrollment()
		return false
	}
	return true
}

// removeStoredCloudEnrollment removes the stored enrollment, and what a write that was cut
// off left next to it.
func removeStoredCloudEnrollment() {
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(cloudEnrollmentPath), "."+filepath.Base(cloudEnrollmentPath)+".*"))
	for _, path := range leftovers {
		_ = os.Remove(path)
	}
	if err := removeFileDurably(cloudEnrollmentPath); err != nil {
		cloudLogger.Error().Err(err).Msg("failed to remove the stored cloud enrollment")
	}
}

// loadStoredCloudEnrollment returns false when there is nothing to go on with. The content of
// the file is never logged.
func loadStoredCloudEnrollment() (storedCloudEnrollment, bool) {
	var stored storedCloudEnrollment
	data, err := os.ReadFile(cloudEnrollmentPath)
	if errors.Is(err, os.ErrNotExist) {
		return stored, false
	}
	if err != nil || json.Unmarshal(data, &stored) != nil || !stored.usable() {
		cloudLogger.Warn().Msg("the stored cloud enrollment cannot be read, dropping it")
		return stored, false
	}
	return stored, true
}

// resume goes on with the enrollment that was pending when the app stopped. It runs once, at
// the start of the app. One that has expired is dropped by the poll, which knows about a
// clock that is not set yet.
func (m *cloudEnrollmentManager) resume() {
	localAccessMu.Lock()
	defer localAccessMu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.current != nil {
		return
	}

	stored, ok := loadStoredCloudEnrollment()
	if ok && (stored.CloudURL != cloudAPIURL() || config.CloudToken != "") {
		cloudLogger.Info().Msg("the stored cloud enrollment is not for the present cloud settings, dropping it")
		ok = false
	}
	if !ok {
		removeStoredCloudEnrollment()
		return
	}

	m.pendLocked(&cloudEnrollmentSession{
		cloudURL:   stored.CloudURL,
		secret:     stored.Secret,
		expiresAt:  stored.ExpiresAt,
		screenSent: stored.ScreenSent,
		resumed:    true,
		stored:     true,
	}, CloudEnrollmentStart{UserCode: stored.UserCode, ExpiresAt: stored.ExpiresAt, Interval: stored.Interval})
	cloudLogger.Info().Time("expiresAt", stored.ExpiresAt).Msg("cloud enrollment resumed")
}

// cancelBeforeReboot ends an enrollment that the device cannot go on with after a reboot, so
// nobody approves it then. One that is stored stays.
func (m *cloudEnrollmentManager) cancelBeforeReboot() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.current != nil && !m.current.stored {
		m.cancelLocked()
	}
}

// resumedPollDelay spreads the first polls of devices that got their power back together.
func resumedPollDelay(interval time.Duration) time.Duration {
	if spread := cloudEnrollmentSlow(interval) - interval; spread > 0 {
		return interval + rand.N(spread)
	}
	return interval
}
