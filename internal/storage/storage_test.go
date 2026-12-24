package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLocalStoreLifecycle(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}
	ctx := context.Background()

	key := CallObjectKey("county-p25", time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC), "call-1", "blob-1")
	payload := []byte("0123456789abcdef")

	if err := store.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "audio/wav"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	// Must not silently overwrite existing key.
	if err := store.Put(ctx, key, bytes.NewReader(payload), int64(len(payload)), "audio/wav"); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists on overwrite, got %v", err)
	}

	info, err := store.Stat(ctx, key)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Size != int64(len(payload)) || info.ContentType != "audio/wav" {
		t.Fatalf("unexpected info: %+v", info)
	}

	rc, _, err := store.Open(ctx, key)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("got %q want %q", got, payload)
	}

	rc, _, err = store.OpenRange(ctx, key, 4, 9)
	if err != nil {
		t.Fatalf("OpenRange: %v", err)
	}
	gotRange, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(gotRange) != "456789" {
		t.Fatalf("got range %q want %q", gotRange, "456789")
	}

	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	// Delete must be idempotent.
	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("second Delete: %v", err)
	}
	if _, err := store.Stat(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestLocalStoreRejectsTraversalAndSymlink(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatalf("NewLocalStore: %v", err)
	}
	ctx := context.Background()

	for _, bad := range []string{"", "/etc/passwd", "../escape.wav", "a/../../escape.wav"} {
		if err := store.Put(ctx, bad, bytes.NewReader([]byte("x")), 1, "audio/wav"); err == nil {
			t.Fatalf("expected error for key %q", bad)
		}
	}

	linkPath := filepath.Join(dir, "escape")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := store.Put(ctx, "escape/test.wav", bytes.NewReader([]byte("x")), 1, "audio/wav"); err == nil {
		t.Fatalf("expected error when writing through symlink")
	}
}
