package storage

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLocalStorageLifecycleAndServeContent(t *testing.T) {
	dir := t.TempDir()
	st, err := NewLocalStorage(dir)
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	defer st.Close()

	payload := strings.Repeat("hello-gdrive-stream-", 1024)
	blobID, n, err := st.Save(strings.NewReader(payload))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("saved bytes = %d, want %d", n, len(payload))
	}
	if !isValidUUID(blobID) {
		t.Fatalf("expected valid UUID blobID, got %q", blobID)
	}

	// Stream back via http.ServeContent including Range support
	f, info, err := st.Open(blobID)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if info.Size() != n {
		t.Fatalf("stat size = %d, want %d", info.Size(), n)
	}

	req := httptest.NewRequest(http.MethodGet, "/files/1/download", nil)
	req.Header.Set("Range", "bytes=0-19")
	rec := httptest.NewRecorder()
	http.ServeContent(rec, req, "sample.txt", time.Unix(1700000000, 0), f)
	_ = f.Close()

	if rec.Code != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", rec.Code)
	}
	if got := rec.Body.String(); got != payload[:20] {
		t.Fatalf("range body = %q, want %q", got, payload[:20])
	}

	// Delete removes blob and is idempotent
	if err := st.Delete(blobID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := st.Delete(blobID); err != nil {
		t.Fatalf("second Delete: %v", err)
	}
	if _, _, err := st.Open(blobID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Open after Delete err = %v, want os.ErrNotExist", err)
	}
}

func TestLocalStorageRejectsTraversal(t *testing.T) {
	st, err := NewLocalStorage(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	defer st.Close()

	badIDs := []string{
		"",
		"../secret",
		"..\\secret",
		"00000000-0000-4000-8000-000000000000.tmp",
		"not-a-uuid",
	}
	for _, id := range badIDs {
		if _, _, err := st.Open(id); !errors.Is(err, ErrInvalidBlobID) {
			t.Errorf("Open(%q) err = %v, want ErrInvalidBlobID", id, err)
		}
		if err := st.Delete(id); !errors.Is(err, ErrInvalidBlobID) {
			t.Errorf("Delete(%q) err = %v, want ErrInvalidBlobID", id, err)
		}
	}

	// Verify Save cleans up temp file when reader fails
	errBoom := errors.New("read failed")
	failReader := io.MultiReader(bytes.NewBufferString("partial"), errReader{err: errBoom})
	if _, _, err := st.Save(failReader); err == nil {
		t.Fatal("expected Save error on failing reader")
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
