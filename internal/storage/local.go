package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// LocalStore implements BlobStore on a local or shared filesystem directory.
type LocalStore struct {
	root string
}

// NewLocalStore creates a LocalStore rooted at dir.
func NewLocalStore(dir string) (*LocalStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("local storage directory is required")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	return &LocalStore{root: resolved}, nil
}

func (l *LocalStore) safePath(key string) (string, error) {
	if key == "" || strings.HasPrefix(key, "/") || strings.Contains(key, "\\") {
		return "", fmt.Errorf("invalid blob key %q", key)
	}
	cleaned := path.Clean(key)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return "", fmt.Errorf("invalid blob key %q", key)
	}
	full := filepath.Join(l.root, filepath.FromSlash(cleaned))
	rel, err := filepath.Rel(l.root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("blob key escapes root: %q", key)
	}
	return full, nil
}

func (l *LocalStore) verifyNoSymlinkEscape(full string) error {
	// Walk existing ancestor directories and ensure none resolve outside root.
	cur := full
	for {
		info, err := os.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("symlink not permitted in blob store: %s", cur)
			}
			resolved, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(l.root, resolved)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return fmt.Errorf("path resolves outside root: %s", cur)
			}
			return nil
		}
		if !os.IsNotExist(err) {
			return err
		}
		parent := filepath.Dir(cur)
		if parent == cur || parent == l.root {
			return nil
		}
		cur = parent
	}
}

func (l *LocalStore) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	full, err := l.safePath(key)
	if err != nil {
		return err
	}
	if err := l.verifyNoSymlinkEscape(full); err != nil {
		return err
	}

	dir := filepath.Dir(full)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := l.verifyNoSymlinkEscape(dir); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".sb-upload-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	written, err := io.Copy(tmp, r)
	if err != nil {
		return err
	}
	if size >= 0 && written != size {
		return fmt.Errorf("short write: expected %d bytes, wrote %d", size, written)
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	// Atomic publish without overwriting an existing key using os.Link + remove temp.
	if err := os.Link(tmpPath, full); err != nil {
		if os.IsExist(err) {
			return ErrAlreadyExists
		}
		return err
	}
	_ = os.Remove(tmpPath)
	cleanup = false

	// Sync parent directory for crash durability.
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func (l *LocalStore) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	full, err := l.safePath(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	if err := l.verifyNoSymlinkEscape(full); err != nil {
		return ObjectInfo{}, err
	}
	st, err := os.Stat(full)
	if err != nil {
		if os.IsNotExist(err) {
			return ObjectInfo{}, ErrNotFound
		}
		return ObjectInfo{}, err
	}
	return ObjectInfo{
		Size:        st.Size(),
		ContentType: inferContentType(key),
		ModTime:     st.ModTime().UTC(),
		ETag:        localETag(key, st.Size(), st.ModTime().UnixNano()),
	}, nil
}

func (l *LocalStore) Open(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, ObjectInfo{}, err
	}
	full, err := l.safePath(key)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	if err := l.verifyNoSymlinkEscape(full); err != nil {
		return nil, ObjectInfo{}, err
	}
	f, err := os.Open(full)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ObjectInfo{}, ErrNotFound
		}
		return nil, ObjectInfo{}, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, ObjectInfo{}, err
	}
	info := ObjectInfo{
		Size:        st.Size(),
		ContentType: inferContentType(key),
		ModTime:     st.ModTime().UTC(),
		ETag:        localETag(key, st.Size(), st.ModTime().UnixNano()),
	}
	return f, info, nil
}

func (l *LocalStore) OpenRange(ctx context.Context, key string, start, end int64) (io.ReadCloser, ObjectInfo, error) {
	f, info, err := l.Open(ctx, key)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	if start < 0 || end < start || end >= info.Size {
		_ = f.Close()
		return nil, info, fmt.Errorf("invalid range %d-%d for size %d", start, end, info.Size)
	}
	file := f.(*os.File)
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, ObjectInfo{}, err
	}
	length := end - start + 1
	return &limitedReadCloser{
		Reader: io.LimitReader(file, length),
		Closer: file,
	}, info, nil
}

func (l *LocalStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	full, err := l.safePath(key)
	if err != nil {
		return err
	}
	if err := l.verifyNoSymlinkEscape(full); err != nil {
		return err
	}
	if err := os.Remove(full); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (l *LocalStore) Ping(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	st, err := os.Stat(l.root)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("local storage root %s is not a directory", l.root)
	}
	return nil
}

type limitedReadCloser struct {
	io.Reader
	io.Closer
}

func inferContentType(key string) string {
	if strings.HasSuffix(strings.ToLower(key), ".wav") {
		return "audio/wav"
	}
	return "application/octet-stream"
}

func localETag(key string, size, mtime int64) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d", key, size, mtime)))
	return `"` + hex.EncodeToString(h[:16]) + `"`
}
