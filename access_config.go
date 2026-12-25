package kvm

import "github.com/jetkvm/kvm/internal/sync"

// The fields of the config that a cloud pairing writes: the local access and the URLs of the
// cloud. Routes that need no login read them at any time, also while a pairing or the setup
// writes them, so they have a lock of their own. It is held for the copy only, and nothing
// else is locked under it.
//
// The writers hold configLock too: a save of the config reads the fields under that one.
var accessConfigMu sync.RWMutex

func localAuthMode() string {
	accessConfigMu.RLock()
	defer accessConfigMu.RUnlock()
	return config.LocalAuthMode
}

func localPasswordHash() string {
	accessConfigMu.RLock()
	defer accessConfigMu.RUnlock()
	return config.HashedPassword
}

func setLocalAuth(authMode, passwordHash string) {
	configLock.Lock()
	defer configLock.Unlock()
	accessConfigMu.Lock()
	defer accessConfigMu.Unlock()
	config.LocalAuthMode, config.HashedPassword = authMode, passwordHash
}

func cloudAPIURL() string {
	accessConfigMu.RLock()
	defer accessConfigMu.RUnlock()
	return config.CloudURL
}

func cloudAppURL() string {
	accessConfigMu.RLock()
	defer accessConfigMu.RUnlock()
	return config.CloudAppURL
}

func setCloudURLs(apiURL, appURL string) {
	configLock.Lock()
	defer configLock.Unlock()
	accessConfigMu.Lock()
	defer accessConfigMu.Unlock()
	config.CloudURL, config.CloudAppURL = apiURL, appURL
}
