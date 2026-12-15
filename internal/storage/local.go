package storage

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

var ErrInvalidBlobID = errors.New("invalid blob id")

// LocalStorage stores flat UUID blobs on disk confined by an os.Root directory handle.
type LocalStorage struct {
	root *os.Root
}

// NewLocalStorage ensures baseDir exists and opens an os.Root handle for confined blob I/O.
func NewLocalStorage(baseDir string) (*LocalStorage, error) {
	if err := os.MkdirAll(baseDir, 0o750); err != nil {
		return nil, fmt.Errorf("create storage directory: %w", err)
	}
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil, fmt.Errorf("open storage root: %w", err)
	}
	return &LocalStorage{root: root}, nil
}

// Close closes the underlying os.Root handle.
func (s *LocalStorage) Close() error {
	if s != nil && s.root != nil {
		return s.root.Close()
	}
	return nil
}

// Save streams r directly into a new flat UUID blob inside os.Root using io.Copy.
func (s *LocalStorage) Save(r io.Reader) (string, int64, error) {
	blobID, err := newUUIDv4()
	if err != nil {
		return "", 0, fmt.Errorf("generate blob uuid: %w", err)
	}

	f, err := s.root.OpenFile(blobID, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o640)
	if err != nil {
		return "", 0, fmt.Errorf("create blob: %w", err)
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = s.root.Remove(blobID)
		}
	}()

	n, err := io.Copy(f, r)
	if err != nil {
		return "", 0, fmt.Errorf("stream blob write: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", 0, fmt.Errorf("close blob: %w", err)
	}

	cleanup = false
	return blobID, n, nil
}

// Open opens a flat UUID blob inside the os.Root for streaming (e.g. via http.ServeContent).
func (s *LocalStorage) Open(blobID string) (*os.File, os.FileInfo, error) {
	if !isValidUUID(blobID) {
		return nil, nil, ErrInvalidBlobID
	}
	f, err := s.root.Open(blobID)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// Delete removes a flat UUID blob from disk, treating missing blobs as already deleted.
func (s *LocalStorage) Delete(blobID string) error {
	if !isValidUUID(blobID) {
		return ErrInvalidBlobID
	}
	err := s.root.Remove(blobID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func isValidUUID(s string) bool {
	if len(s) != 36 || strings.ContainsAny(s, "/\\") {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
			if !isHex {
				return false
			}
		}
	}
	return true
}
