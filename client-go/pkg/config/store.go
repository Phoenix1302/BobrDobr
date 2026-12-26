package config

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"
)

var (
	ErrProfileNotFound = errors.New("profile not found")
	ErrStoreCorrupted  = errors.New("store corrupted and no valid backup available")
)

// StoreState represents the serialized schema saved inside the encrypted vault.
type StoreState struct {
	Bypass   *SubscriptionBypass `json:"subscription_bypass,omitempty"`
	Settings Settings            `json:"settings"`
	Profiles []Profile           `json:"profiles"`
}

// StoreOption defines functional configuration options for Store.
type StoreOption func(*Store)

// WithEncryptor configures a custom encryptor for the store.
func WithEncryptor(e Encryptor) StoreOption {
	return func(s *Store) {
		s.encryptor = e
	}
}

// WithBackupPath configures a custom backup file path.
func WithBackupPath(path string) StoreOption {
	return func(s *Store) {
		s.bakPath = path
	}
}

// Store manages encrypted persistent storage of VPN profiles and user preferences.
type Store struct {
	filePath  string
	bakPath   string
	tmpPath   string
	mu        sync.RWMutex
	encryptor Encryptor
	state     StoreState
}

// NewStore creates a new Store instance and loads existing settings or initializes defaults.
func NewStore(filePath string, opts ...StoreOption) (*Store, error) {
	if filePath == "" {
		return nil, errors.New("store file path cannot be empty")
	}

	cleanPath := filepath.Clean(filePath)
	store := &Store{
		filePath: cleanPath,
		bakPath:  cleanPath + ".bak",
		tmpPath:  cleanPath + ".tmp",
		state: StoreState{
			Settings: DefaultSettings(),
			Profiles: make([]Profile, 0),
		},
	}

	// Default encryptor: Composite (handles AES-GCM and DPAPI)
	var primary Encryptor
	if runtime.GOOS == "windows" {
		primary = NewDPAPIEncryptor()
	}
	store.encryptor = NewCompositeEncryptor(primary, nil)

	for _, opt := range opts {
		opt(store)
	}

	// Ensure directory exists
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create config directory: %w", err)
	}

	// Load existing file or initialize
	if err := store.loadWithFallback(); err != nil {
		return nil, err
	}
	if b, changed := CollectLegacyBypass(store.state.Profiles); changed {
		if store.state.Bypass == nil && b.Available() {
			store.state.Bypass = &b
		}
		if err := store.persistLocked(store.state, true); err != nil {
			return nil, err
		}
	}

	return store, nil
}

// GetSettings returns a copy of current user preferences.
func (s *Store) GetSettings() (Settings, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st := s.state.Settings
	st.BypassMode = NormalizeBypassMode(st.BypassMode)
	return st, nil
}

// SaveSettings updates and atomically persists settings to disk.
func (s *Store) SaveSettings(settings Settings) error {
	return s.saveSettings(settings, nil, nil)
}

// SelectProfile persists only the selection, preserving concurrent settings updates.
func (s *Store) SelectProfile(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.state.Profiles {
		if p.ID == id {
			if s.state.Settings.ActiveProfileID == id {
				return nil
			}
			next := s.state
			next.Settings.ActiveProfileID = id
			return s.commitLocked(next)
		}
	}
	return ErrProfileNotFound
}

func (s *Store) GetSubscriptionBypass() SubscriptionBypass {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.state.Bypass != nil {
		return *s.state.Bypass
	}
	return SubscriptionBypass{}
}

func (s *Store) SaveSubscription(settings Settings, b SubscriptionBypass, profiles []Profile) error {
	return s.saveSettings(settings, &b, profiles)
}

func (s *Store) saveSettings(settings Settings, bypass *SubscriptionBypass, profiles []Profile) error {
	if err := settings.Validate(); err != nil {
		return fmt.Errorf("invalid settings: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.state
	if settings.SubscriptionURL != next.Settings.SubscriptionURL || settings.SubscriptionURL == "" {
		next.Bypass = nil
	}
	if bypass != nil {
		next.Profiles = slices.Clone(next.Profiles)
		for _, p := range profiles {
			if err := next.upsertSubscriptionProfile(p); err != nil {
				return err
			}
		}
		next.Bypass = nil
		if settings.SubscriptionURL != "" && bypass.Available() {
			next.Bypass = bypass
		}
	}
	next.Settings = settings
	return s.commitLocked(next)
}

func (s *Store) DeleteSubscription() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state
	next.Bypass = nil
	st := &next.Settings
	st.SubscriptionURL, st.SubscriptionToken, st.SubscriptionUsername, st.SubscriptionServer, st.SubscriptionStatus = "", "", "", "", ""
	st.SubscriptionExpiresAt, st.LastSyncTime = time.Time{}, time.Time{}
	next.Profiles = slices.DeleteFunc(slices.Clone(next.Profiles), func(p Profile) bool {
		if !p.IsSubscription && p.SubID == "" {
			return false
		}
		if p.ID == st.ActiveProfileID {
			st.ActiveProfileID = ""
		}
		return true
	})
	return s.commitLocked(next)
}

// ListProfiles returns a copy of all configured profiles.
func (s *Store) ListProfiles() ([]Profile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make([]Profile, len(s.state.Profiles))
	for i, p := range s.state.Profiles {
		result[i] = cloneProfile(p)
	}
	return result, nil
}

// GetProfile retrieves a profile by ID.
func (s *Store) GetProfile(id string) (Profile, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, p := range s.state.Profiles {
		if p.ID == id {
			return cloneProfile(p), nil
		}
	}
	return Profile{}, ErrProfileNotFound
}

// SaveProfile creates or updates a profile and atomically persists to disk.
func (s *Store) SaveProfile(profile Profile) error {
	if profile.ID == "" {
		profile.ID = generateUUID()
	}
	if profile.CreatedAt.IsZero() {
		profile.CreatedAt = time.Now().UTC()
	}

	if err := profile.Validate(); err != nil {
		return fmt.Errorf("invalid profile: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.state
	next.Profiles = slices.Clone(next.Profiles)
	profile = cloneProfile(profile)
	found := false
	for i, p := range s.state.Profiles {
		if p.ID == profile.ID {
			next.Profiles[i] = profile
			found = true
			break
		}
	}
	if !found {
		next.Profiles = append(next.Profiles, profile)
	}

	return s.commitLocked(next)
}

// SaveSubscriptionProfile creates or updates a profile fetched from a remote subscription provider.
// If a matching profile already exists in the store, any client-side user routing configurations
// (such as BypassDomains and SplitTunnel) are preserved rather than wiped out by the provider's payload.
func (s *Store) SaveSubscriptionProfile(profile Profile) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state
	next.Profiles = slices.Clone(next.Profiles)
	if err := next.upsertSubscriptionProfile(profile); err != nil {
		return err
	}
	return s.commitLocked(next)
}

func (next *StoreState) upsertSubscriptionProfile(profile Profile) error {
	foundIdx := -1
	for i, p := range next.Profiles {
		if !p.IsSubscription {
			if profile.ID != "" && p.ID == profile.ID {
				return errors.New("subscription profile conflicts with local profile")
			}
			continue
		}
		if p.ID == profile.ID || (profile.SubID != "" && p.SubID == profile.SubID) ||
			(profile.IsSubscription && p.IsSubscription && profile.Name != "" && p.Name == profile.Name) {
			foundIdx = i
			break
		}
	}

	if foundIdx >= 0 {
		existing := next.Profiles[foundIdx]
		// Retain existing client routing configurations if not provided by server
		if len(profile.BypassDomains) == 0 && len(existing.BypassDomains) > 0 {
			profile.BypassDomains = make([]string, len(existing.BypassDomains))
			copy(profile.BypassDomains, existing.BypassDomains)
			profile.SplitTunnel = existing.SplitTunnel
		} else if existing.SplitTunnel {
			profile.SplitTunnel = true
		}
		// Preserve profile ID to avoid duplicate entries with new UUIDs
		if profile.ID == "" || profile.ID != existing.ID {
			profile.ID = existing.ID
		}
		if profile.CreatedAt.IsZero() {
			profile.CreatedAt = existing.CreatedAt
		}
	}

	if profile.ID == "" {
		profile.ID = generateUUID()
	}
	if profile.CreatedAt.IsZero() {
		profile.CreatedAt = time.Now().UTC()
	}

	if err := profile.Validate(); err != nil {
		return fmt.Errorf("invalid profile: %w", err)
	}

	profile = cloneProfile(profile)
	if foundIdx >= 0 {
		next.Profiles[foundIdx] = profile
	} else {
		next.Profiles = append(next.Profiles, profile)
	}

	return nil
}

// DeleteProfile removes a profile by ID and atomically persists to disk.
func (s *Store) DeleteProfile(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	foundIdx := -1
	for i, p := range s.state.Profiles {
		if p.ID == id {
			foundIdx = i
			break
		}
	}

	if foundIdx == -1 {
		return ErrProfileNotFound
	}

	next := s.state
	next.Profiles = slices.Delete(slices.Clone(next.Profiles), foundIdx, foundIdx+1)

	if s.state.Settings.ActiveProfileID == id {
		next.Settings.ActiveProfileID = ""
	}

	return s.commitLocked(next)
}

func cloneProfile(p Profile) Profile {
	p.BypassDomains = slices.Clone(p.BypassDomains)
	if p.OpenConnect != nil {
		cfg := *p.OpenConnect
		cfg.WSBypass, cfg.WSURL, cfg.WSAuthSecret, cfg.WSMode, cfg.WSPingIntervalSec = false, "", "", "", 0
		p.OpenConnect = &cfg
	}
	if p.AmneziaConfig != nil {
		cfg := *p.AmneziaConfig
		p.AmneziaConfig = &cfg
	}
	return p
}

func (s *Store) commitLocked(next StoreState) error {
	if err := s.persistLocked(next, true); err != nil {
		return err
	}
	s.state = next
	return nil
}

// loadWithFallback attempts to load from the main file, falling back to .bak if corruption occurs.
func (s *Store) loadWithFallback() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	mainExists := fileExists(s.filePath)
	bakExists := fileExists(s.bakPath)

	if !mainExists && !bakExists {
		// New store, no file yet
		return nil
	}

	var mainErr error
	if mainExists {
		state, err := s.readAndDecryptFile(s.filePath)
		if err == nil {
			s.state = *state
			return nil
		}
		mainErr = err
	}

	// Main file is missing or corrupted: attempt fallback to .bak
	if bakExists {
		state, err := s.readAndDecryptFile(s.bakPath)
		if err == nil {
			s.state = *state
			// Restore main file from healthy backup
			if err := s.persistLocked(*state, false); err != nil {
				return fmt.Errorf("restore config: %w", err)
			}
			return nil
		}
		return fmt.Errorf("%w: main error (%v), backup error (%v)", ErrStoreCorrupted, mainErr, err)
	}

	return fmt.Errorf("%w: %v", ErrStoreCorrupted, mainErr)
}

// readAndDecryptFile reads, parses envelope, decrypts and deserializes StoreState.
// If the file is unencrypted or in legacy format, it transparently imports it so that
// subsequent writes will securely encrypt it at rest.
func (s *Store) readAndDecryptFile(path string) (*StoreState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("empty file content")
	}

	var envelope StorageEnvelope
	unmarshalErr := json.Unmarshal(data, &envelope)

	// Case 1: Valid encrypted envelope
	if unmarshalErr == nil && envelope.Data != "" && (envelope.Encryption == EncryptionAES256GCM || envelope.Encryption == EncryptionDPAPI) {
		plaintext, err := s.encryptor.Decrypt(&envelope)
		if err != nil {
			return nil, fmt.Errorf("decrypt failed: %w", err)
		}

		var state StoreState
		if err := json.Unmarshal(plaintext, &state); err != nil {
			return nil, fmt.Errorf("payload unmarshal failed: %w", err)
		}

		return &state, nil
	}

	// Case 2 & 3: Plaintext inspection
	var rawCheck map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawCheck); err == nil {
		if _, ok := rawCheck["encryption"]; ok {
			return nil, errors.New("invalid storage envelope")
		}
		// Case 2: Native plaintext StoreState JSON format (has explicit "settings" object)
		if _, hasSettings := rawCheck["settings"]; hasSettings {
			var plainState StoreState
			if err := json.Unmarshal(data, &plainState); err == nil {
				return &plainState, nil
			}
		}

		// Case 3: Legacy Python client settings.json format (top-level properties)
		var legacyMap map[string]interface{}
		if err := json.Unmarshal(data, &legacyMap); err == nil && (legacyMap["profiles"] != nil || legacyMap["active_profile_id"] != nil || legacyMap["subscription_url"] != nil || legacyMap["subscription_token"] != nil || legacyMap["kill_switch"] != nil || legacyMap["dns_leak_protection"] != nil) {
			if migrated := migrateLegacyConfig(legacyMap); migrated != nil {
				return migrated, nil
			}
		}
	}

	if unmarshalErr != nil {
		return nil, fmt.Errorf("envelope unmarshal failed: %w", unmarshalErr)
	}
	return nil, errors.New("invalid or empty storage envelope")
}

// migrateLegacyConfig maps legacy Python configuration keys into StoreState.
func migrateLegacyConfig(raw map[string]interface{}) *StoreState {
	state := &StoreState{
		Settings: DefaultSettings(),
		Profiles: make([]Profile, 0),
	}

	if v, ok := raw["active_profile_id"].(string); ok {
		state.Settings.ActiveProfileID = v
	}
	if v, ok := raw["subscription_url"].(string); ok {
		state.Settings.SubscriptionURL = v
	}
	if v, ok := raw["subscription_token"].(string); ok {
		state.Settings.SubscriptionToken = v
	}
	if v, ok := raw["kill_switch"].(bool); ok {
		state.Settings.KillSwitch = v
	}
	if v, ok := raw["dns_leak_protection"].(bool); ok {
		state.Settings.DNSLeakProtection = v
	}

	rawProfiles, ok := raw["profiles"].([]interface{})
	if !ok || len(rawProfiles) == 0 {
		return state
	}

	for _, item := range rawProfiles {
		pMap, ok := item.(map[string]interface{})
		if !ok {
			continue
		}

		id, _ := pMap["id"].(string)
		name, _ := pMap["name"].(string)
		proto, _ := pMap["proto"].(string)
		server, _ := pMap["server"].(string)
		port := 443
		if pVal, ok := pMap["port"].(float64); ok {
			port = int(pVal)
		}

		if id == "" {
			id = fmt.Sprintf("prof-%d", time.Now().UnixNano())
		}
		if name == "" {
			name = "Imported Profile"
		}

		p := Profile{
			ID:        id,
			Name:      name,
			Server:    server,
			Port:      port,
			CreatedAt: time.Now().UTC(),
		}

		isSub, _ := pMap["is_subscription"].(bool)
		p.IsSubscription = isSub

		if isSplit, ok := pMap["split_tunnel"].(bool); ok {
			p.SplitTunnel = isSplit
		}
		if domainsRaw, ok := pMap["bypass_domains"].([]interface{}); ok {
			for _, d := range domainsRaw {
				if ds, ok := d.(string); ok && ds != "" {
					p.BypassDomains = append(p.BypassDomains, ds)
				}
			}
		}

		if proto == "openconnect" {
			p.Protocol = ProtocolOpenConnect
			user, _ := pMap["username"].(string)
			pass, _ := pMap["password"].(string)
			camo, _ := pMap["camouflage"].(string)
			p.OpenConnect = &OpenConnectConfig{
				Server:     server,
				Port:       port,
				Username:   user,
				Password:   pass,
				Camouflage: camo,
				Protocol:   "anyconnect",
			}
		} else {
			p.Protocol = ProtocolAmneziaWG
			confContent, _ := pMap["config_content"].(string)
			p.RawConfig = confContent
			p.AmneziaConfig = &AmneziaWGConfig{
				ConfigContent: confContent,
			}
		}

		state.Profiles = append(state.Profiles, p)
	}

	return state
}

// persistLocked atomically writes state to disk with .bak fallback.
// Caller MUST hold s.mu Lock.
func (s *Store) persistLocked(next StoreState, backup bool) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("failed to marshal store state: %w", err)
	}

	envelope, err := s.encryptor.Encrypt(raw)
	if err != nil {
		return fmt.Errorf("failed to encrypt store state: %w", err)
	}

	envelopeBytes, err := json.MarshalIndent(envelope, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal storage envelope: %w", err)
	}

	// 1. If destination file exists and is valid, backup to .bak
	if backup && fileExists(s.filePath) {
		// Re-encode the last committed state so legacy plaintext is never copied to .bak.
		previous, err := json.Marshal(s.state)
		if err != nil {
			return err
		}
		enc, err := s.encryptor.Encrypt(previous)
		if err != nil {
			return err
		}
		data, err := json.Marshal(enc)
		if err != nil {
			return err
		}
		if err := safeWriteFile(s.bakPath+".tmp", data); err != nil {
			return err
		}
		if err := os.Rename(s.bakPath+".tmp", s.bakPath); err != nil {
			return err
		}
	}

	// 2. Atomic write: write to .tmp, flush, sync, rename
	if err := safeWriteFile(s.tmpPath, envelopeBytes); err != nil {
		return fmt.Errorf("failed to write tmp file: %w", err)
	}

	// 3. Atomic rename tmp -> destination
	if err := os.Rename(s.tmpPath, s.filePath); err != nil {
		_ = os.Remove(s.tmpPath)
		return fmt.Errorf("failed to atomically rename config file: %w", err)
	}

	return nil
}

// safeWriteFile writes data to path with flush/sync to ensure durability.
func safeWriteFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer f.Close()

	if _, err := f.Write(data); err != nil {
		return err
	}

	return f.Sync()
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// generateUUID generates RFC 4122 v4 UUID.
func generateUUID() string {
	var b [16]byte
	_, _ = io.ReadFull(rand.Reader, b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
