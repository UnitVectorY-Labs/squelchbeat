package ingest

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
)

var hex64Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

// TokenEntry defines a single collector credential in the token registry file.
type TokenEntry struct {
	TokenSHA256 string   `json:"token_sha256"`
	CollectorID string   `json:"collector_id"`
	SystemSlugs []string `json:"system_slugs"`
}

// CollectorCredential is the authenticated identity for an ingest stream.
type CollectorCredential struct {
	Digest      [32]byte
	CollectorID string
	Systems     map[string]struct{}
}

// AllowsSystem reports whether this credential is authorized for systemSlug.
func (c *CollectorCredential) AllowsSystem(systemSlug string) bool {
	_, ok := c.Systems[systemSlug]
	return ok
}

// TokenRegistry manages collector credentials with atomic SIGHUP reload support.
type TokenRegistry struct {
	path string

	mu      sync.RWMutex
	entries []*CollectorCredential
	onRevoke func(revokedDigests map[[32]byte]struct{})
}

// LoadTokenRegistry reads and validates a collector token registry JSON file.
func LoadTokenRegistry(path string) (*TokenRegistry, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("SQUELCHBEAT_INGEST_TOKENS_FILE is required")
	}
	tr := &TokenRegistry{path: path}
	if err := tr.Reload(); err != nil {
		return nil, err
	}
	return tr, nil
}

// NewStaticTokenRegistry builds an in-memory TokenRegistry (useful for tests).
func NewStaticTokenRegistry(entries []TokenEntry) (*TokenRegistry, error) {
	creds, err := parseTokenEntries(entries)
	if err != nil {
		return nil, err
	}
	return &TokenRegistry{entries: creds}, nil
}

// SetRevokeHook registers a callback invoked on Reload when previously active credentials are removed.
func (r *TokenRegistry) SetRevokeHook(fn func(revokedDigests map[[32]byte]struct{})) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onRevoke = fn
}

// Reload atomically reloads the token registry from disk.
func (r *TokenRegistry) Reload() error {
	if r.path == "" {
		return nil
	}
	raw, err := os.ReadFile(r.path)
	if err != nil {
		return fmt.Errorf("read ingest tokens file %s: %w", r.path, err)
	}
	var entries []TokenEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return fmt.Errorf("parse ingest tokens file %s: %w", r.path, err)
	}
	creds, err := parseTokenEntries(entries)
	if err != nil {
		return err
	}

	r.mu.Lock()
	oldEntries := r.entries
	r.entries = creds
	hook := r.onRevoke
	r.mu.Unlock()

	if hook != nil && len(oldEntries) > 0 {
		newSet := make(map[[32]byte]struct{}, len(creds))
		for _, c := range creds {
			newSet[c.Digest] = struct{}{}
		}
		revoked := make(map[[32]byte]struct{})
		for _, old := range oldEntries {
			if _, stillActive := newSet[old.Digest]; !stillActive {
				revoked[old.Digest] = struct{}{}
			}
		}
		if len(revoked) > 0 {
			hook(revoked)
		}
	}
	return nil
}

// Authenticate validates a plaintext bearer token in constant time.
func (r *TokenRegistry) Authenticate(token string) (*CollectorCredential, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, false
	}
	sum := sha256.Sum256([]byte(token))

	r.mu.RLock()
	defer r.mu.RUnlock()

	var matched *CollectorCredential
	for _, c := range r.entries {
		if subtle.ConstantTimeCompare(sum[:], c.Digest[:]) == 1 {
			matched = c
		}
	}
	return matched, matched != nil
}

func parseTokenEntries(entries []TokenEntry) ([]*CollectorCredential, error) {
	seen := make(map[[32]byte]struct{}, len(entries))
	creds := make([]*CollectorCredential, 0, len(entries))
	for i, e := range entries {
		if !hex64Re.MatchString(e.TokenSHA256) {
			return nil, fmt.Errorf("token entry %d: token_sha256 must be 64 lowercase hex characters", i)
		}
		if !isValidCollectorID(e.CollectorID) {
			return nil, fmt.Errorf("token entry %d: invalid collector_id %q", i, e.CollectorID)
		}
		if len(e.SystemSlugs) == 0 {
			return nil, fmt.Errorf("token entry %d: system_slugs must be non-empty", i)
		}
		b, err := hex.DecodeString(e.TokenSHA256)
		if err != nil {
			return nil, fmt.Errorf("token entry %d: decode hex: %w", i, err)
		}
		var digest [32]byte
		copy(digest[:], b)
		if _, dup := seen[digest]; dup {
			return nil, fmt.Errorf("token entry %d: duplicate token_sha256", i)
		}
		seen[digest] = struct{}{}

		sysMap := make(map[string]struct{}, len(e.SystemSlugs))
		for _, slug := range e.SystemSlugs {
			if !isValidSlug(slug) {
				return nil, fmt.Errorf("token entry %d: invalid system_slug %q", i, slug)
			}
			sysMap[slug] = struct{}{}
		}
		creds = append(creds, &CollectorCredential{
			Digest:      digest,
			CollectorID: e.CollectorID,
			Systems:     sysMap,
		})
	}
	return creds, nil
}
