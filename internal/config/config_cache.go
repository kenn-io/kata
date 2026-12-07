package config

import (
	"crypto/sha256"
	"slices"
	"sync"

	"github.com/BurntSushi/toml"
)

const maxCachedDaemonConfigs = 8

type parsedDaemonConfig struct {
	cfg       DaemonConfig
	undecoded []toml.Key
	err       error
}

var (
	daemonConfigCacheMu sync.RWMutex
	daemonConfigCache   = make(map[[sha256.Size]byte]*parsedDaemonConfig, maxCachedDaemonConfigs)
)

// parseDaemonConfigCached decodes <KATA_HOME>/config.toml bytes once per unique
// content hash so repeated CLI lookups (catalog, storage, auth, activation,
// autostart) avoid re-parsing the same TOML file on every call. Callers must
// treat the returned value as read-only and copy any slices or pointers before
// mutating them.
func parseDaemonConfigCached(data []byte) *parsedDaemonConfig {
	key := sha256.Sum256(data)

	daemonConfigCacheMu.RLock()
	cached := daemonConfigCache[key]
	daemonConfigCacheMu.RUnlock()
	if cached != nil {
		return cached
	}

	var cfg DaemonConfig
	meta, err := toml.Decode(string(data), &cfg)
	parsed := &parsedDaemonConfig{
		cfg:       cfg,
		undecoded: meta.Undecoded(),
		err:       err,
	}

	daemonConfigCacheMu.Lock()
	if existing := daemonConfigCache[key]; existing != nil {
		daemonConfigCacheMu.Unlock()
		return existing
	}
	if len(daemonConfigCache) >= maxCachedDaemonConfigs {
		clear(daemonConfigCache)
	}
	daemonConfigCache[key] = parsed
	daemonConfigCacheMu.Unlock()
	return parsed
}

func cloneAuthConfig(src AuthConfig) AuthConfig {
	dst := src
	if src.AutoToken != nil {
		dst.AutoToken = new(*src.AutoToken)
	}
	dst.Proxy.TrustedProxyListeners = slices.Clone(src.Proxy.TrustedProxyListeners)
	return dst
}
