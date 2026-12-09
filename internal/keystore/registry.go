package keystore

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

// Config holds key store configuration.
type Config struct {
	// Backend selects the KeyStore/CryptoProvider ("software": card_keys
	// unwrapped in process; HSM packages register others).
	Backend string
	// Wrapper selects the master key backend ("software": MasterKey).
	Wrapper string
	// MasterKey is the software master key (32 bytes). Never logged.
	MasterKey []byte `json:"-"`
	// TransportKeys are named transport keys for key imports. Never logged.
	TransportKeys TransportKeys `json:"-"`
}

// ConfigFromEnv reads OTA_KEYSTORE_BACKEND, OTA_KEYSTORE_WRAPPER,
// OTA_KEYSTORE_MASTER_KEY (64 hex digits) or OTA_KEYSTORE_MASTER_KEY_FILE (a
// file holding the hex key), and OTA_KEYSTORE_TRANSPORT_KEYS_FILE (lines
// "name = hex", # comments). A missing master key is not an error here; it
// is when a store is built.
func ConfigFromEnv() (Config, error) {
	cfg := Config{Backend: os.Getenv("OTA_KEYSTORE_BACKEND"), Wrapper: os.Getenv("OTA_KEYSTORE_WRAPPER")}
	hexKey := os.Getenv("OTA_KEYSTORE_MASTER_KEY")
	if f := os.Getenv("OTA_KEYSTORE_MASTER_KEY_FILE"); f != "" {
		if hexKey != "" {
			return cfg, fmt.Errorf("keystore: set OTA_KEYSTORE_MASTER_KEY or OTA_KEYSTORE_MASTER_KEY_FILE, not both")
		}
		b, err := os.ReadFile(f) //nolint:gosec // operator-supplied path
		if err != nil {
			return cfg, fmt.Errorf("keystore: read master key file: %w", err)
		}
		hexKey = string(bytes.TrimSpace(b))
		clear(b)
	}
	if hexKey != "" {
		k, err := hex.DecodeString(strings.TrimSpace(hexKey))
		if err != nil || len(k) != 32 {
			return cfg, fmt.Errorf("keystore: the master key must be 64 hex digits")
		}
		cfg.MasterKey = k
	}
	if f := os.Getenv("OTA_KEYSTORE_TRANSPORT_KEYS_FILE"); f != "" {
		tk, err := readTransportKeys(f)
		if err != nil {
			return cfg, err
		}
		cfg.TransportKeys = tk
	}
	return cfg, nil
}

func readTransportKeys(path string) (TransportKeys, error) {
	f, err := os.Open(path) //nolint:gosec // operator-supplied path
	if err != nil {
		return nil, fmt.Errorf("keystore: transport keys: %w", err)
	}
	defer func() { _ = f.Close() }()
	out := TransportKeys{}
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, val, ok := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		k, err := hex.DecodeString(strings.TrimSpace(val))
		if !ok || name == "" || err != nil || len(k) == 0 {
			return nil, fmt.Errorf("keystore: transport keys line %d: want name = hex", n)
		}
		out[name] = k
	}
	return out, sc.Err()
}

// Factory creates a KeyStore and optional CryptoProvider from configuration.
type Factory func(cfg Config, db *gorm.DB, logger *zap.Logger) (KeyStore, CryptoProvider, error)

var (
	mu        sync.RWMutex
	factories = map[string]Factory{}
)

// Register registers a named backend factory. Enterprise packages call this
// from init() to register HSM backends.
func Register(name string, factory Factory) {
	mu.Lock()
	defer mu.Unlock()
	factories[name] = factory
}

// Open builds the key store: the master key backend and the card_keys store.
func Open(cfg Config, db *gorm.DB) (*Store, error) {
	w, err := BuildWrapper(cfg)
	if err != nil {
		return nil, err
	}
	var tu TransportUnwrapper
	if len(cfg.TransportKeys) > 0 {
		tu = cfg.TransportKeys
	}
	return NewStore(db, w, tu), nil
}

// Build returns the executor's KeyStore (and optional CryptoProvider) for
// the configured backend; "software" (the default) is store.
func Build(cfg Config, store *Store, db *gorm.DB, logger *zap.Logger) (KeyStore, CryptoProvider, error) {
	if cfg.Backend == "" || cfg.Backend == "software" {
		return store, nil, nil
	}
	mu.RLock()
	factory, ok := factories[cfg.Backend]
	mu.RUnlock()
	if !ok {
		return nil, nil, fmt.Errorf("keystore: unknown backend %q", cfg.Backend)
	}
	return factory(cfg, db, logger)
}
