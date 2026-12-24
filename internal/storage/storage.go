package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/UnitVectorY-Labs/squelchbeat/internal/config"
)

// ErrNotFound is returned when a requested blob key does not exist.
var ErrNotFound = errors.New("blob not found")

// ErrAlreadyExists is returned when Put is called for an existing key.
var ErrAlreadyExists = errors.New("blob already exists")

// ObjectInfo describes a stored audio object.
type ObjectInfo struct {
	Size        int64
	ContentType string
	ModTime     time.Time
	ETag        string
}

// BlobStore abstracts central audio object storage.
type BlobStore interface {
	Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error
	Open(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error)
	OpenRange(ctx context.Context, key string, start, end int64) (io.ReadCloser, ObjectInfo, error)
	Stat(ctx context.Context, key string) (ObjectInfo, error)
	Delete(ctx context.Context, key string) error
	Ping(ctx context.Context) error
}

// Presigner is an optional interface for backends that support presigned GET URLs.
type Presigner interface {
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
}

// Registry maps configured storage_backend IDs to BlobStore instances.
type Registry struct {
	defaultID string
	backends  map[string]BlobStore
}

// DefaultID returns the backend ID used for new writes.
func (r *Registry) DefaultID() string {
	return r.defaultID
}

// Default returns the BlobStore used for new writes.
func (r *Registry) Default() BlobStore {
	return r.backends[r.defaultID]
}

// Get resolves a backend ID to its BlobStore.
func (r *Registry) Get(backendID string) (BlobStore, error) {
	bs, ok := r.backends[backendID]
	if !ok {
		return nil, fmt.Errorf("unknown storage backend %q", backendID)
	}
	return bs, nil
}

// PingAll checks connectivity of all registered backends.
func (r *Registry) PingAll(ctx context.Context) error {
	for id, bs := range r.backends {
		if err := bs.Ping(ctx); err != nil {
			return fmt.Errorf("storage backend %q: %w", id, err)
		}
	}
	return nil
}

// CallObjectKey generates the canonical immutable object key for a call audio blob.
// calls/{system_slug}/{YYYY}/{MM}/{DD}/{call_uuid}/{blob_uuid}.wav
func CallObjectKey(systemSlug string, startedAt time.Time, callID, blobID string) string {
	u := startedAt.UTC()
	return path.Join(
		"calls",
		systemSlug,
		fmt.Sprintf("%04d", u.Year()),
		fmt.Sprintf("%02d", int(u.Month())),
		fmt.Sprintf("%02d", u.Day()),
		callID,
		blobID+".wav",
	)
}

type registryFileEntry struct {
	Type                string `json:"type"`
	LocalDir            string `json:"local_dir"`
	Endpoint            string `json:"endpoint"`
	Bucket              string `json:"bucket"`
	Region              string `json:"region"`
	PathStyle           bool   `json:"path_style"`
	AccessKeyIDFile     string `json:"access_key_id_file"`
	SecretAccessKeyFile string `json:"secret_access_key_file"`
	AccessKeyID         string `json:"access_key_id"`
	SecretAccessKey     string `json:"secret_access_key"`
}

// NewRegistry builds a BlobStore registry from Config.
func NewRegistry(ctx context.Context, cfg *config.Config) (*Registry, error) {
	backends := make(map[string]BlobStore)

	if cfg.StorageRegistryFile != "" {
		raw, err := os.ReadFile(cfg.StorageRegistryFile)
		if err != nil {
			return nil, fmt.Errorf("read storage registry file: %w", err)
		}
		var entries map[string]registryFileEntry
		if err := json.Unmarshal(raw, &entries); err != nil {
			return nil, fmt.Errorf("parse storage registry file: %w", err)
		}
		for id, e := range entries {
			bs, err := buildBackendFromEntry(ctx, e)
			if err != nil {
				return nil, fmt.Errorf("init storage backend %q: %w", id, err)
			}
			backends[id] = bs
		}
	}

	// Ensure default backend is configured if not already in registry file.
	if _, ok := backends[cfg.StorageBackend]; !ok {
		switch cfg.StorageBackend {
		case "local":
			bs, err := NewLocalStore(cfg.StorageLocalDir)
			if err != nil {
				return nil, fmt.Errorf("init local store: %w", err)
			}
			backends["local"] = bs
		case "s3":
			bs, err := NewS3Store(ctx, S3Config{
				Endpoint:        cfg.S3Endpoint,
				Bucket:          cfg.S3Bucket,
				Region:          cfg.S3Region,
				AccessKeyID:     cfg.S3AccessKeyID,
				SecretAccessKey: cfg.S3SecretAccessKey,
				PathStyle:       cfg.S3PathStyle,
			})
			if err != nil {
				return nil, fmt.Errorf("init s3 store: %w", err)
			}
			backends["s3"] = bs
		default:
			return nil, fmt.Errorf("default storage backend %q is not defined", cfg.StorageBackend)
		}
	}

	return &Registry{
		defaultID: cfg.StorageBackend,
		backends:  backends,
	}, nil
}

func buildBackendFromEntry(ctx context.Context, e registryFileEntry) (BlobStore, error) {
	switch strings.ToLower(e.Type) {
	case "local":
		return NewLocalStore(e.LocalDir)
	case "s3":
		ak := e.AccessKeyID
		if ak == "" && e.AccessKeyIDFile != "" {
			b, err := os.ReadFile(e.AccessKeyIDFile)
			if err != nil {
				return nil, err
			}
			ak = strings.TrimSpace(string(b))
		}
		sk := e.SecretAccessKey
		if sk == "" && e.SecretAccessKeyFile != "" {
			b, err := os.ReadFile(e.SecretAccessKeyFile)
			if err != nil {
				return nil, err
			}
			sk = strings.TrimSpace(string(b))
		}
		return NewS3Store(ctx, S3Config{
			Endpoint:        e.Endpoint,
			Bucket:          e.Bucket,
			Region:          e.Region,
			AccessKeyID:     ak,
			SecretAccessKey: sk,
			PathStyle:       e.PathStyle,
		})
	default:
		return nil, fmt.Errorf("unsupported storage backend type %q", e.Type)
	}
}
