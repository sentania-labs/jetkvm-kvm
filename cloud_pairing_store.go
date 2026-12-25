package kvm

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// A pairing changes two files, the extra CA file and the config, and a restart can come
// between them. A record of how to undo the CA is written first, and the config is written
// last and in one step. The record holds the hash of the config from before: while the
// config is that one, the pairing did not get through and the CA is put back. The record
// goes only when storage has the config that it is about.

type cloudPairingUndo struct {
	// PreviousConfigSHA256 is "" when there was no config file.
	PreviousConfigSHA256 string `json:"previous_config_sha256"`
	// PreviousCA is the content of the extra CA file, nil when there was none.
	PreviousCA []byte `json:"previous_ca"`
	HadCA      bool   `json:"had_ca"`
}

var errExtraCAUnusable = errors.New("the certificates cannot be added to the extra CA file")

func cloudPairingUndoPath() string {
	return filepath.Join(filepath.Dir(extraCAPath), "cloud-pairing-undo.json")
}

// hashConfigFile is the hash of the content of a config file, "" for no file.
func hashConfigFile(data []byte) string {
	if data == nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// readConfigFile returns nil when there is no config file.
func readConfigFile() ([]byte, error) {
	data, err := os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if data == nil && err == nil {
		data = []byte{}
	}
	return data, err
}

func (u cloudPairingUndo) restoreCA() error {
	if u.HadCA {
		return writeFileAtomic(extraCAPath, u.PreviousCA, 0o600)
	}
	return removeFileDurably(extraCAPath)
}

// usableExtraCAs are the certificates of an extra CA file that the app uses.
func usableExtraCAs(data []byte) []*x509.Certificate {
	var usable []*x509.Certificate
	entries, _, _ := parseExtraCAs(data)
	for _, entry := range entries {
		if entry.problem == extraCAUsable {
			usable = append(usable, entry.cert)
		}
	}
	return usable
}

// extraCAFileWith is the content of the extra CA file with the certificates of ca added at
// its end. Nothing that is in the file is changed. added is false when the file gives them
// all already. current is the content now, nil without a file.
func extraCAFileWith(ca []byte) (current, merged []byte, added bool, err error) {
	current, reason := readExtraCAFileReason(extraCAPath)
	if reason != "" && reason != extraCAFileAbsent {
		return nil, nil, false, fmt.Errorf("the extra CA file cannot be read: %s", reason)
	}
	if reason == "" && current == nil {
		current = []byte{}
	}
	known := map[string]bool{}
	before := usableExtraCAs(current)
	for _, cert := range before {
		known[string(cert.Raw)] = true
	}
	merged = bytes.Clone(current)
	missing := 0
	for _, cert := range usableExtraCAs(ca) {
		if known[string(cert.Raw)] {
			continue
		}
		missing++
		if len(merged) > 0 && merged[len(merged)-1] != '\n' {
			merged = append(merged, '\n')
		}
		merged = append(merged, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
	}
	if missing == 0 {
		return current, current, false, nil
	}
	// The file is what counts: it must fit the loader's limit, and a block that was cut off
	// at the end of the old text must not swallow what comes after it.
	if len(merged) > extraCAMaxBytes || len(usableExtraCAs(merged)) != len(before)+missing {
		return nil, nil, false, errExtraCAUnusable
	}
	return current, merged, true, nil
}

// save stores the cloud, the local access and the CA of a pairing, all of them or none. The
// config in memory changes only when storage has the new one. The caller holds localAccessMu.
//
// The line for a caller that hangs up is before the first write: until then nothing is
// changed and the pairing ends, after it the save goes on to its end.
func (change *cloudPairingChange) save() error {
	extraCAMu.Lock()
	defer extraCAMu.Unlock()
	configLock.Lock()
	defer configLock.Unlock()

	if err := settleCloudPairing(); err != nil {
		return fmt.Errorf("the record of an earlier pairing is still there: %w", err)
	}
	previous, err := readConfigFile()
	if err != nil {
		return fmt.Errorf("failed to read the config file: %w", err)
	}
	next := *config
	change.applyTo(&next)
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to encode config: %w", err)
	}
	data = append(data, '\n')
	var currentCA, mergedCA []byte
	addCA := false
	if change.ca != nil {
		if currentCA, mergedCA, addCA, err = extraCAFileWith(change.ca); err != nil {
			return err
		}
	}

	if change.operation.ctx.Err() != nil {
		return errCloudEnrollmentCancelled
	}
	if addCA {
		undo := cloudPairingUndo{
			PreviousConfigSHA256: hashConfigFile(previous), PreviousCA: currentCA, HadCA: currentCA != nil,
		}
		record, err := json.Marshal(undo)
		if err != nil {
			return err
		}
		err = writeFileAtomic(cloudPairingUndoPath(), record, 0o600)
		if err == nil {
			err = writeFileAtomic(extraCAPath, mergedCA, 0o600)
		}
		if err != nil {
			settleFailedCloudPairing()
			return fmt.Errorf("failed to save the extra CA file: %w", err)
		}
	}
	if err := replaceConfigFile(previous, data); err != nil {
		settleFailedCloudPairing()
		return err
	}
	if addCA {
		// The config is another one now, so a record that stays does no harm.
		if err := removeFileDurably(cloudPairingUndoPath()); err != nil {
			logger.Error().Err(err).Msg("failed to remove the record of a cloud pairing")
		}
		logExtraCA("added extra CA certificates of a cloud pairing", buildExtraCA(string(change.ca)).check.Certificates)
	}
	accessConfigMu.Lock()
	change.applyTo(config)
	accessConfigMu.Unlock()
	cloudPairingsStored++
	logger.Info().Str("path", configPath).Msg("config saved")
	return nil
}

// replaceConfigFile writes data as the config file, in one step. When storage may not have
// it the previous content, nil for no file, is put back and the save has failed. The caller
// holds configLock.
func replaceConfigFile(previous, data []byte) error {
	err := writeFileAtomic(configPath, data, 0o644)
	if err == nil {
		return nil
	}
	var notDurable *notDurableError
	if errors.As(err, &notDurable) {
		restore := func() error { return writeFileAtomic(configPath, previous, 0o644) }
		if previous == nil {
			restore = func() error { return removeFileDurably(configPath) }
		}
		if err := restore(); err != nil {
			logger.Error().Err(err).Msg("failed to put the config file back")
		}
	}
	return fmt.Errorf("failed to replace the config file: %w", err)
}

func settleFailedCloudPairing() {
	if err := settleCloudPairing(); err != nil {
		// The next start of the app, or the next pairing, tries again.
		logger.Error().Err(err).Msg("failed to undo a cloud pairing")
	}
}

// settleCloudPairing ends a pairing that did not get to its end, if there is a record of
// one: the CA goes back to what it was, unless the config was replaced. The CA that a
// pairing leaves until then only adds to the old one. The record is removed last.
func settleCloudPairing() error {
	record, err := os.ReadFile(cloudPairingUndoPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var undo cloudPairingUndo
	if err := json.Unmarshal(record, &undo); err != nil {
		logger.Error().Err(err).Msg("the record of a cloud pairing cannot be read")
		return removeFileDurably(cloudPairingUndoPath())
	}
	// What the file shows now can still be lost with the power until its directory is flushed.
	if err := extraCASyncDir(filepath.Dir(configPath)); err != nil {
		return err
	}
	saved, err := readConfigFile()
	if err != nil {
		return err
	}
	if hashConfigFile(saved) == undo.PreviousConfigSHA256 {
		logger.Warn().Msg("a cloud pairing was cut off, putting the extra CA file back")
		if err := undo.restoreCA(); err != nil {
			return err
		}
	}
	return removeFileDurably(cloudPairingUndoPath())
}

// recoverCloudPairing ends a pairing that a restart cut off. It runs before the extra CA
// file is loaded.
func recoverCloudPairing() {
	// A config that was not renamed into place holds secrets.
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(configPath), "."+filepath.Base(configPath)+".*"))
	for _, path := range leftovers {
		_ = os.Remove(path)
	}
	settleFailedCloudPairing()
}

// cloudPairingStartsPath keeps the times of the last starts. On a device without a password
// anyone on its network can restart the app, and that must not give new starts.
var cloudPairingStartsPath = "/userdata/jetkvm/cloud-pairing-starts.json"

// loadCloudPairingStarts returns the starts of the last hour. A time that is not over yet
// comes from another setting of the clock and counts as now.
func loadCloudPairingStarts(now time.Time) []time.Time {
	data, err := os.ReadFile(cloudPairingStartsPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			logger.Warn().Err(err).Msg("failed to read the times of the last cloud pairings")
		}
		return nil
	}
	var saved []time.Time
	if err := json.Unmarshal(data, &saved); err != nil {
		logger.Warn().Err(err).Msg("the times of the last cloud pairings cannot be read")
		return nil
	}
	var starts []time.Time
	for _, start := range saved {
		if ago := max(0, now.Round(0).Sub(start)); ago < time.Hour {
			// Counted back from now, so a clock that is set later does not move them.
			starts = append(starts, now.Add(-ago))
		}
	}
	slices.SortFunc(starts, time.Time.Compare)
	return starts
}

func saveCloudPairingStarts(starts []time.Time) {
	data, err := json.Marshal(starts)
	if err == nil {
		err = writeFileAtomic(cloudPairingStartsPath, data, 0o600)
	}
	if err != nil {
		// The limits still hold until the app restarts.
		logger.Error().Err(err).Msg("failed to save the times of the last cloud pairings")
	}
}
