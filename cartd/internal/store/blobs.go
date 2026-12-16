package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

var validSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// BlobStore stores immutable content-addressed blobs atomically on disk under <dir>/<sha256>.
type BlobStore struct {
	dir string
}

// NewBlobStore initializes a content-addressed blob directory.
func NewBlobStore(dir string) (*BlobStore, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create blob dir %q: %w", dir, err)
	}
	return &BlobStore{dir: dir}, nil
}

// Put writes data atomically (write temp -> fsync -> rename) and returns its hex SHA-256 digest.
func (b *BlobStore) Put(data []byte) (string, error) {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	dst := filepath.Join(b.dir, digest)
	if _, err := os.Stat(dst); err == nil {
		return digest, nil
	}

	tmp, err := os.CreateTemp(b.dir, ".blob-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp blob: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("chmod temp blob: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write temp blob: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sync temp blob: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp blob: %w", err)
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return "", fmt.Errorf("rename temp blob: %w", err)
	}
	cleanup = false
	return digest, nil
}

// Get reads an immutable blob by its hex SHA-256 digest.
func (b *BlobStore) Get(sha string) ([]byte, error) {
	if !validSHA256.MatchString(sha) {
		return nil, fmt.Errorf("invalid blob digest %q", sha)
	}
	data, err := os.ReadFile(filepath.Join(b.dir, sha))
	if err != nil {
		return nil, fmt.Errorf("read blob %q: %w", sha, err)
	}
	return data, nil
}
