package kvm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// A pairing changes two files, the extra CA file and the config, and a restart can come
// between them. A record of how to undo the CA is written first, and the config is written
// last and in one step. The record holds the hash of that config: when the app starts and
// the config is another one, the pairing did not get through and the CA is put back.

type cloudPairingUndo struct {
	ConfigSHA256 string `json:"config_sha256"`
	// PreviousCA is the content of the extra CA file, nil when there was none.
	PreviousCA []byte `json:"previous_ca"`
	HadCA      bool   `json:"had_ca"`
}

func cloudPairingUndoPath() string {
	return filepath.Join(filepath.Dir(extraCAPath), "cloud-pairing-undo.json")
}

func hashConfigFile(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (u cloudPairingUndo) restoreCA() error {
	if u.HadCA {
		return writeFileAtomic(extraCAPath, u.PreviousCA, 0o600)
	}
	return removeFileDurably(extraCAPath)
}

// extraCAFileHas reports that the extra CA file already gives every certificate of pemText.
func extraCAFileHas(pemText []byte) bool {
	usable := map[string]bool{}
	entries, _, _ := parseExtraCAs(readExtraCAFile(extraCAPath))
	for _, entry := range entries {
		if entry.problem == extraCAUsable {
			usable[string(entry.cert.Raw)] = true
		}
	}
	wanted, _, _ := parseExtraCAs(pemText)
	for _, entry := range wanted {
		if entry.cert == nil || !usable[string(entry.cert.Raw)] {
			return false
		}
	}
	return true
}

// saveConfigWithExtraCA saves the config and makes ca the extra CA file, both or neither.
// Without a ca, and with one the file already gives, the file stays as it is.
func saveConfigWithExtraCA(ca []byte) error {
	nothing := func() {}
	if ca == nil {
		return replaceConfigFile(func([]byte) error { return nil }, nothing)
	}
	extraCAMu.Lock()
	defer extraCAMu.Unlock()
	if extraCAFileHas(ca) {
		return replaceConfigFile(func([]byte) error { return nil }, nothing)
	}

	previous, reason := readExtraCAFileReason(extraCAPath)
	if reason != "" && reason != extraCAFileAbsent {
		return fmt.Errorf("the extra CA file cannot be replaced: %s", reason)
	}
	undo := cloudPairingUndo{PreviousCA: previous, HadCA: reason == ""}
	recorded := false
	err := replaceConfigFile(func(data []byte) error {
		undo.ConfigSHA256 = hashConfigFile(data)
		record, err := json.Marshal(undo)
		if err != nil {
			return err
		}
		recorded = true
		if err := writeFileAtomic(cloudPairingUndoPath(), record, 0o600); err != nil {
			return fmt.Errorf("failed to record the extra CA file: %w", err)
		}
		if err := writeFileAtomic(extraCAPath, ca, 0o600); err != nil {
			return fmt.Errorf("failed to save the extra CA file: %w", err)
		}
		return nil
	}, removeCloudPairingUndo)
	if err != nil {
		if recorded {
			undoCloudPairing(undo)
		}
		return err
	}
	logExtraCA("saved extra CA certificates of a cloud pairing", buildExtraCA(string(ca)).check.Certificates)
	return nil
}

// undoCloudPairing puts the CA back. When that fails the record stays, and the next start
// tries again.
func undoCloudPairing(undo cloudPairingUndo) {
	err := undo.restoreCA()
	var notDurable *notDurableError
	if err != nil && !errors.As(err, &notDurable) {
		logger.Error().Err(err).Msg("failed to put the extra CA file back")
		return
	}
	removeCloudPairingUndo()
}

func removeCloudPairingUndo() {
	if err := removeFileDurably(cloudPairingUndoPath()); err != nil {
		logger.Error().Err(err).Msg("failed to remove the record of a cloud pairing")
	}
}

// recoverCloudPairing ends a pairing that a restart cut off. It runs before the extra CA
// file is loaded.
func recoverCloudPairing() {
	// A config that was not renamed into place holds secrets.
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(configPath), "."+filepath.Base(configPath)+".*"))
	for _, path := range leftovers {
		_ = os.Remove(path)
	}

	record, err := os.ReadFile(cloudPairingUndoPath())
	if err != nil {
		return
	}
	var undo cloudPairingUndo
	if err := json.Unmarshal(record, &undo); err != nil {
		logger.Error().Err(err).Msg("the record of a cloud pairing cannot be read")
		removeCloudPairingUndo()
		return
	}
	saved, err := os.ReadFile(configPath)
	if err == nil && hashConfigFile(saved) == undo.ConfigSHA256 {
		removeCloudPairingUndo()
		return
	}
	logger.Warn().Msg("a cloud pairing was cut off by a restart, putting the extra CA file back")
	undoCloudPairing(undo)
}
