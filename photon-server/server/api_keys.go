package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// apiKeyPrefix marks Photon API keys so /v2 can distinguish them from the shared
	// station password and reject invalid keys without ambiguity.
	apiKeyPrefix     = "photon_k_"
	apiKeyFileName   = "api_keys.json"
	maxAPIKeyLabel   = 128
	maxAPIKeyOwner   = 254
	maxAPIKeyBodyLen = 4096
)

var (
	errAPIKeyNotFound = errors.New("api key not found")
)

// apiKeyRecord is one persisted API key. Only the SHA-256 hash is stored on disk;
// the plaintext key is returned once at creation time.
type apiKeyRecord struct {
	ID         string     `json:"id"`
	Prefix     string     `json:"prefix"`
	Hash       string     `json:"hash"`
	Owner      string     `json:"owner"`
	Label      string     `json:"label"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

// apiKeyView is the public metadata returned by GET /api/keys (never includes Hash).
type apiKeyView struct {
	ID         string     `json:"id"`
	Prefix     string     `json:"prefix"`
	Owner      string     `json:"owner"`
	Label      string     `json:"label"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

func (r apiKeyRecord) view() apiKeyView {
	return apiKeyView{
		ID:         r.ID,
		Prefix:     r.Prefix,
		Owner:      r.Owner,
		Label:      r.Label,
		CreatedAt:  r.CreatedAt,
		LastUsedAt: r.LastUsedAt,
		RevokedAt:  r.RevokedAt,
	}
}

// apiKeyStore persists hashed API keys in a 0600 JSON file under the data directory.
type apiKeyStore struct {
	path string
	now  func() time.Time

	mu   sync.Mutex
	keys []apiKeyRecord
}

type apiKeyFile struct {
	Keys []apiKeyRecord `json:"keys"`
}

// openAPIKeyStore loads keys from path, or starts an empty store when path does
// not exist yet.
func openAPIKeyStore(path string) (*apiKeyStore, error) {
	s := &apiKeyStore{path: path, now: time.Now}
	if path == "" {
		return s, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read api keys: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return s, nil
	}
	var f apiKeyFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("parse api keys: %w", err)
	}
	s.keys = f.Keys
	return s, nil
}

// hashAPIKey returns the lowercase hex SHA-256 digest of a plaintext API key.
func hashAPIKey(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// Create generates a new API key for owner, persists its hash, and returns the
// plaintext key (shown once) and its metadata.
func (s *apiKeyStore) Create(owner, label string) (string, apiKeyView, error) {
	owner = strings.TrimSpace(owner)
	label = strings.TrimSpace(label)
	if owner == "" {
		return "", apiKeyView{}, errors.New("owner is required")
	}
	if len(owner) > maxAPIKeyOwner {
		owner = owner[:maxAPIKeyOwner]
	}
	if len(label) > maxAPIKeyLabel {
		label = label[:maxAPIKeyLabel]
	}

	var idBytes [8]byte
	var secretBytes [32]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return "", apiKeyView{}, fmt.Errorf("generate key id: %w", err)
	}
	if _, err := rand.Read(secretBytes[:]); err != nil {
		return "", apiKeyView{}, fmt.Errorf("generate key secret: %w", err)
	}
	id := "key_" + hex.EncodeToString(idBytes[:])
	plaintext := apiKeyPrefix + hex.EncodeToString(secretBytes[:])
	prefix := plaintext[:len(apiKeyPrefix)+8]
	rec := apiKeyRecord{
		ID:        id,
		Prefix:    prefix,
		Hash:      hashAPIKey(plaintext),
		Owner:     owner,
		Label:     label,
		CreatedAt: s.now().UTC(),
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys = append(s.keys, rec)
	if err := s.saveLocked(); err != nil {
		s.keys = s.keys[:len(s.keys)-1]
		return "", apiKeyView{}, err
	}
	return plaintext, rec.view(), nil
}

// List returns key metadata. When all is false, only keys owned by owner are returned.
func (s *apiKeyStore) List(owner string, all bool) []apiKeyView {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]apiKeyView, 0, len(s.keys))
	for _, k := range s.keys {
		if !all && !strings.EqualFold(k.Owner, owner) {
			continue
		}
		out = append(out, k.view())
	}
	return out
}

// Revoke marks key id as revoked. When all is false, the key must belong to owner.
func (s *apiKeyStore) Revoke(id, owner string, all bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.keys {
		if s.keys[i].ID != id {
			continue
		}
		if !all && !strings.EqualFold(s.keys[i].Owner, owner) {
			return errAPIKeyNotFound
		}
		if s.keys[i].RevokedAt == nil {
			now := s.now().UTC()
			s.keys[i].RevokedAt = &now
			if err := s.saveLocked(); err != nil {
				s.keys[i].RevokedAt = nil
				return err
			}
		}
		return nil
	}
	return errAPIKeyNotFound
}

// Verify checks plaintext against active (non-revoked) keys using constant-time
// hash comparison and records LastUsedAt on match.
func (s *apiKeyStore) Verify(plaintext string) (apiKeyView, bool) {
	if s == nil || !strings.HasPrefix(plaintext, apiKeyPrefix) {
		return apiKeyView{}, false
	}
	got := []byte(hashAPIKey(plaintext))

	s.mu.Lock()
	defer s.mu.Unlock()
	matched := -1
	for i := range s.keys {
		if s.keys[i].RevokedAt != nil {
			continue
		}
		if len(s.keys[i].Hash) == len(got) && subtle.ConstantTimeCompare([]byte(s.keys[i].Hash), got) == 1 {
			matched = i
		}
	}
	if matched < 0 {
		return apiKeyView{}, false
	}
	now := s.now().UTC()
	s.keys[matched].LastUsedAt = &now
	return s.keys[matched].view(), true
}

// saveLocked atomically writes the store to disk with mode 0600.
func (s *apiKeyStore) saveLocked() error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("create api key dir: %w", err)
	}
	data, err := json.MarshalIndent(apiKeyFile{Keys: s.keys}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write api keys: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace api keys: %w", err)
	}
	return nil
}

// normalizeAllowedEmail validates an explicit individual email address (no @domain wildcards).
func normalizeAllowedEmail(raw string) (string, bool) {
	email := strings.ToLower(strings.TrimSpace(raw))
	if email == "" || strings.ContainsAny(email, " \t\r\n") {
		return "", false
	}
	at := strings.LastIndexByte(email, '@')
	if at <= 0 || at >= len(email)-1 || strings.ContainsRune(email[:at], '@') {
		return "", false
	}
	return email, true
}

// loadAllowedUsers reads explicit individual LHR emails from envValue (comma-separated)
// and/or filePath (plain text one-per-line with # comments, or a .csv with an Email column).
// Whole-domain wildcards like "@utexas.edu" are ignored.
func loadAllowedUsers(envValue, filePath string) (map[string]struct{}, error) {
	allowed := make(map[string]struct{})
	for _, part := range strings.Split(envValue, ",") {
		if email, ok := normalizeAllowedEmail(part); ok {
			allowed[email] = struct{}{}
		}
	}
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return allowed, nil
	}
	f, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("open allowlist %q: %w", filePath, err)
	}
	defer f.Close()

	if strings.EqualFold(filepath.Ext(filePath), ".csv") {
		r := csv.NewReader(f)
		headers, err := r.Read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return allowed, nil
			}
			return nil, fmt.Errorf("read allowlist csv %q: %w", filePath, err)
		}
		emailCol := -1
		for i, h := range headers {
			h = strings.TrimPrefix(h, "\ufeff")
			if strings.EqualFold(strings.TrimSpace(h), "email") {
				emailCol = i
				break
			}
		}
		if emailCol >= 0 {
			for {
				row, err := r.Read()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return nil, fmt.Errorf("read allowlist csv %q: %w", filePath, err)
				}
				if emailCol < len(row) {
					if email, ok := normalizeAllowedEmail(row[emailCol]); ok {
						allowed[email] = struct{}{}
					}
				}
			}
		}
		return allowed, nil
	}

	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read allowlist %q: %w", filePath, err)
	}
	for _, line := range strings.Split(strings.TrimPrefix(string(raw), "\ufeff"), "\n") {
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		if email, ok := normalizeAllowedEmail(line); ok {
			allowed[email] = struct{}{}
		}
	}
	return allowed, nil
}

// bearerToken extracts the token from an "Authorization: Bearer <token>" header.
func bearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) < 7 || !strings.EqualFold(auth[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(auth[7:])
}

// authenticateKeyAdmin verifies the caller of /api/keys*. Behind Cloudflare Access
// it requires a valid CF Access JWT (and LHR allowlist membership when configured),
// scoping operations to that user's own keys. On LAN it requires PHOTON_PASSWORD via
// Authorization: Bearer or X-Photon-Password.
func (h *hub) authenticateKeyAdmin(r *http.Request, cf bool) (owner string, isAdmin bool, status int, err error) {
	if cf {
		email, err := h.verifyAccess(r)
		if err != nil {
			h.authFailures.Add(1)
			return "", false, http.StatusForbidden, errors.New("forbidden")
		}
		return email, false, http.StatusOK, nil
	}
	ip := clientIP(r, h.trustCFIP)
	token := bearerToken(r)
	if token == "" {
		token = strings.TrimSpace(r.Header.Get("X-Photon-Password"))
	}
	if h.gate == nil || h.gate.CheckToken(ip, token) != nil {
		h.authFailures.Add(1)
		return "", false, http.StatusUnauthorized, errors.New("unauthorized")
	}
	return "lan:" + ip, true, http.StatusOK, nil
}

// serveCreateAPIKey handles POST /api/keys.
func (h *hub) serveCreateAPIKey(w http.ResponseWriter, r *http.Request, cf bool) {
	if h.apiKeys == nil {
		http.Error(w, "api keys are not enabled", http.StatusServiceUnavailable)
		return
	}
	caller, isAdmin, status, err := h.authenticateKeyAdmin(r, cf)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	var req struct {
		Label string `json:"label"`
		Owner string `json:"owner"`
	}
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, maxAPIKeyBodyLen))
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if len(strings.TrimSpace(string(body))) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				http.Error(w, "invalid json", http.StatusBadRequest)
				return
			}
		}
	}
	owner := caller
	if isAdmin && strings.TrimSpace(req.Owner) != "" {
		owner = strings.TrimSpace(req.Owner)
	}
	plaintext, view, err := h.apiKeys.Create(owner, req.Label)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(struct {
		Key string `json:"key"`
		apiKeyView
	}{Key: plaintext, apiKeyView: view})
}

// serveListAPIKeys handles GET /api/keys.
func (h *hub) serveListAPIKeys(w http.ResponseWriter, r *http.Request, cf bool) {
	if h.apiKeys == nil {
		http.Error(w, "api keys are not enabled", http.StatusServiceUnavailable)
		return
	}
	caller, isAdmin, status, err := h.authenticateKeyAdmin(r, cf)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"keys": h.apiKeys.List(caller, isAdmin),
	})
}

// serveRevokeAPIKey handles DELETE /api/keys/{id}.
func (h *hub) serveRevokeAPIKey(w http.ResponseWriter, r *http.Request, cf bool) {
	if h.apiKeys == nil {
		http.Error(w, "api keys are not enabled", http.StatusServiceUnavailable)
		return
	}
	caller, isAdmin, status, err := h.authenticateKeyAdmin(r, cf)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		http.Error(w, "missing key id", http.StatusBadRequest)
		return
	}
	if err := h.apiKeys.Revoke(id, caller, isAdmin); err != nil {
		if errors.Is(err, errAPIKeyNotFound) {
			http.Error(w, "api key not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
