package kvm

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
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

// cloudEnrollmentMaxStored is far above the size of a record.
const cloudEnrollmentMaxStored = 64 << 10

// cloudEnrollmentRemovalRetry is the time between two tries to remove an enrollment that ended.
// Tests make it shorter.
var cloudEnrollmentRemovalRetry = time.Minute

type storedCloudEnrollment struct {
	CloudURL   string    `json:"cloud_url"`
	Secret     string    `json:"secret"`
	UserCode   string    `json:"user_code"`
	ExpiresAt  time.Time `json:"expires_at"`
	Interval   int       `json:"interval"`
	ScreenSent bool      `json:"screen_sent"`
	// NotBefore is when the next poll may come, after the cloud refused one as one too many.
	// WaitMS is how long that was from then on, for a clock that is not set.
	NotBefore time.Time `json:"not_before,omitzero"`
	WaitMS    int64     `json:"wait_ms,omitempty"`
	// Ended marks an enrollment that is over. Nothing goes on with it.
	Ended bool `json:"ended,omitempty"`
}

var cloudEnrollmentSecret = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s storedCloudEnrollment) usable() bool {
	parsed, err := url.Parse(s.CloudURL)
	return err == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") && parsed.Host != "" &&
		cloudEnrollmentSecret.MatchString(s.Secret) &&
		cloudEnrollmentUserCode.MatchString(s.UserCode) && !s.ExpiresAt.IsZero() &&
		s.Interval > 0 && s.Interval <= cloudEnrollmentMaxInterval &&
		s.WaitMS >= 0 && s.WaitMS <= 2*cloudEnrollmentMaxLifetime.Milliseconds() &&
		s.NotBefore.IsZero() == (s.WaitMS == 0)
}

func (s storedCloudEnrollment) wait() time.Duration {
	return time.Duration(s.WaitMS) * time.Millisecond
}

func (s storedCloudEnrollment) write() error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return writeFileAtomic(cloudEnrollmentPath, data, 0o600)
}

// storeLocked writes a new enrollment. When it fails, no record is left: the enrollment goes
// on, and ends with the app. The caller holds mu.
func (m *cloudEnrollmentManager) storeLocked(record storedCloudEnrollment) bool {
	if err := record.write(); err != nil {
		cloudLogger.Warn().Err(err).Msg("the cloud enrollment is not stored and will not outlive a restart")
		m.unstoreLocked()
		return false
	}
	// It has taken the place of whatever was left there.
	m.leftover = false
	return true
}

// hold sets the wait before the next poll, 0 for the usual one, and keeps it for a restart.
func (m *cloudEnrollmentManager) hold(session *cloudEnrollmentSession, wait time.Duration) {
	session.hold = wait
	if wait == 0 && session.record.WaitMS == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.current != session || !session.stored {
		return
	}
	session.record.NotBefore, session.record.WaitMS = time.Time{}, 0
	if wait > 0 {
		session.record.NotBefore, session.record.WaitMS = time.Now().Add(wait), max(wait.Milliseconds(), 1)
	}
	if err := session.record.write(); err != nil {
		// The enrollment is still stored, with the wait from before.
		cloudLogger.Warn().Err(err).Msg("failed to store the wait of the cloud enrollment")
	}
}

// unstoreLocked removes the stored enrollment. When that fails it is tried again until it
// works. The caller holds mu.
func (m *cloudEnrollmentManager) unstoreLocked() {
	err := endStoredCloudEnrollment(m.leftover)
	if m.removal != nil {
		m.removal.Stop()
		m.removal = nil
	}
	if err == nil {
		m.leftover = false
		return
	}
	if !m.leftover {
		cloudLogger.Error().Err(err).Msg("failed to remove the stored cloud enrollment, it may return after a restart")
	}
	m.leftover = true
	m.removal = time.AfterFunc(cloudEnrollmentRemovalRetry, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		// The record of a new enrollment clears leftover.
		if m.leftover {
			m.unstoreLocked()
		}
	})
}

// leftoverError tells whoever ended the enrollment that storage still has it.
func (m *cloudEnrollmentManager) leftoverError() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leftover {
		return errCloudEnrollmentLeftover
	}
	return nil
}

// endStoredCloudEnrollment sees to it that no restart goes on with the stored enrollment. The
// record is marked as ended before it is removed, so it is enough that one of the two works.
// again is set when an earlier try failed.
func endStoredCloudEnrollment(again bool) error {
	// What a write that was cut off left. Nothing reads these, but they hold the secret.
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(cloudEnrollmentPath), "."+filepath.Base(cloudEnrollmentPath)+".*"))
	for _, path := range leftovers {
		_ = os.Remove(path)
	}

	info, err := os.Lstat(cloudEnrollmentPath)
	if errors.Is(err, os.ErrNotExist) {
		if again {
			// It was removed, but storage may not have that yet.
			return extraCASyncDir(filepath.Dir(cloudEnrollmentPath))
		}
		return nil
	}
	if err != nil {
		return err
	}
	ended := info.Mode().IsRegular() && markStoredCloudEnrollmentEnded() == nil
	if info.IsDir() {
		err = os.RemoveAll(cloudEnrollmentPath)
	} else {
		// Of a link this is the link itself.
		err = os.Remove(cloudEnrollmentPath)
	}
	if err == nil {
		err = extraCASyncDir(filepath.Dir(cloudEnrollmentPath))
	}
	if err != nil && ended {
		cloudLogger.Warn().Err(err).Msg("the stored cloud enrollment is marked as ended, but not removed")
		return nil
	}
	return err
}

// markStoredCloudEnrollmentEnded overwrites the record where it is: that needs no new file.
func markStoredCloudEnrollmentEnded() error {
	file, err := os.OpenFile(cloudEnrollmentPath, os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	// An empty record is one that ended too, so a full disk does not matter.
	_, _ = file.WriteString(`{"ended":true}`)
	return file.Sync()
}

// readStoredCloudEnrollment returns the record. It follows no link and reads no more than a
// record can have.
func readStoredCloudEnrollment() ([]byte, error) {
	file, err := os.OpenFile(cloudEnrollmentPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, cloudEnrollmentMaxStored+1))
	if err == nil && len(data) > cloudEnrollmentMaxStored {
		err = errors.New("too large")
	}
	return data, err
}

// loadStoredCloudEnrollment returns false when there is nothing to go on with. The content of
// the file is never logged.
func loadStoredCloudEnrollment() (storedCloudEnrollment, bool) {
	data, err := readStoredCloudEnrollment()
	if errors.Is(err, os.ErrNotExist) {
		return storedCloudEnrollment{}, false
	}
	if err != nil {
		cloudLogger.Warn().Err(err).Msg("the stored cloud enrollment cannot be read, dropping it")
		return storedCloudEnrollment{}, false
	}
	if len(data) == 0 {
		return storedCloudEnrollment{}, false
	}
	var stored storedCloudEnrollment
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	err = decoder.Decode(&stored)
	if err == nil && stored.Ended {
		return storedCloudEnrollment{}, false
	}
	if err != nil || !errors.Is(decoder.Decode(&struct{}{}), io.EOF) || !stored.usable() {
		cloudLogger.Warn().Msg("the stored cloud enrollment is not usable, dropping it")
		return storedCloudEnrollment{}, false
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
		m.unstoreLocked()
		return
	}

	m.pendLocked(&cloudEnrollmentSession{
		cloudURL:   stored.CloudURL,
		secret:     stored.Secret,
		expiresAt:  stored.ExpiresAt,
		screenSent: stored.ScreenSent,
		resumed:    true,
		stored:     true,
		record:     stored,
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
	} else if m.leftover {
		m.unstoreLocked()
	}
}

// beginReset ends the enrollment and refuses new ones and pairings until the reboot.
func (m *cloudEnrollmentManager) beginReset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resetting = true
	m.cancelLocked()
}

// endReset takes enrollments again, when the reset or the reboot after it failed.
func (m *cloudEnrollmentManager) endReset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resetting = false
}

// resumedPollDelay spreads the first polls of devices that got their power back together, over
// at least one interval.
func resumedPollDelay(interval time.Duration) time.Duration {
	return interval + rand.N(cloudEnrollmentSlow(interval))
}
