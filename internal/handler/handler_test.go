package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gdrive/internal/auth"
	"gdrive/internal/db"
	"gdrive/internal/storage"
	"gdrive/internal/web"
)

type memDriveStore struct {
	mu    sync.Mutex
	seq   int
	nodes map[string]db.Node
}

func newMemDriveStore() *memDriveStore {
	return &memDriveStore{nodes: make(map[string]db.Node)}
}

func (m *memDriveStore) Ping(context.Context) error { return nil }

func (m *memDriveStore) nextID() string {
	m.seq++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", m.seq)
}

func (m *memDriveStore) CreateUser(context.Context, string, string) (db.User, error) {
	return db.User{}, errors.New("not implemented")
}

func (m *memDriveStore) GetUserByEmail(context.Context, string) (db.User, error) {
	return db.User{}, db.ErrNotFound
}

func (m *memDriveStore) CreateFolder(_ context.Context, ownerID string, parentID *string, name string) (db.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := m.nextID()
	now := time.Now()
	n := db.Node{
		ID:        id,
		OwnerID:   ownerID,
		ParentID:  parentID,
		Name:      name,
		IsFolder:  true,
		MimeType:  "inode/directory",
		CreatedAt: now,
		UpdatedAt: now,
	}
	m.nodes[id] = n
	return n, nil
}

func (m *memDriveStore) CreateFile(_ context.Context, ownerID string, parentID *string, name string, sizeBytes int64, mimeType, blobID string) (db.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.nodes {
		sameParent := (existing.ParentID == nil && parentID == nil) || (existing.ParentID != nil && parentID != nil && *existing.ParentID == *parentID)
		if existing.OwnerID == ownerID && sameParent && existing.Name == name {
			return db.Node{}, db.ErrAlreadyExists
		}
	}
	id := m.nextID()
	now := time.Now()
	b := blobID
	n := db.Node{
		ID:        id,
		OwnerID:   ownerID,
		ParentID:  parentID,
		Name:      name,
		IsFolder:  false,
		SizeBytes: sizeBytes,
		MimeType:  mimeType,
		BlobID:    &b,
		CreatedAt: now,
		UpdatedAt: now,
	}
	m.nodes[id] = n
	return n, nil
}

func (m *memDriveStore) GetNode(_ context.Context, nodeID string) (db.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[nodeID]
	if !ok {
		return db.Node{}, db.ErrNotFound
	}
	return n, nil
}

func (m *memDriveStore) ListChildren(_ context.Context, ownerID string, parentID *string) ([]db.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []db.Node
	for _, n := range m.nodes {
		if parentID == nil {
			if n.OwnerID == ownerID && n.ParentID == nil {
				out = append(out, n)
			}
		} else if n.ParentID != nil && *n.ParentID == *parentID {
			out = append(out, n)
		}
	}
	return out, nil
}

func (m *memDriveStore) GetBreadcrumbsForUser(context.Context, string, string) ([]db.Breadcrumb, error) {
	return nil, nil
}

func (m *memDriveStore) RenameNode(_ context.Context, nodeID, newName string) (db.Node, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[nodeID]
	if !ok {
		return db.Node{}, db.ErrNotFound
	}
	n.Name = newName
	n.UpdatedAt = time.Now()
	m.nodes[nodeID] = n
	return n, nil
}

func (m *memDriveStore) DeleteNode(_ context.Context, nodeID string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[nodeID]
	if !ok {
		return nil, db.ErrNotFound
	}
	var blobs []string
	if n.BlobID != nil {
		blobs = append(blobs, *n.BlobID)
	}
	delete(m.nodes, nodeID)
	return blobs, nil
}

func (m *memDriveStore) ShareNode(context.Context, string, string, string) (db.Share, error) {
	return db.Share{}, nil
}

func (m *memDriveStore) RevokeShare(context.Context, string, string) error { return nil }
func (m *memDriveStore) ListNodeShares(context.Context, string) ([]db.Share, error) {
	return nil, nil
}
func (m *memDriveStore) ListSharedWithUser(context.Context, string) ([]db.Node, error) {
	return nil, nil
}

func (m *memDriveStore) CheckAccess(_ context.Context, userID, nodeID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n, ok := m.nodes[nodeID]
	if !ok {
		return "", db.ErrNotFound
	}
	if n.OwnerID != userID {
		return "", db.ErrForbidden
	}
	return "owner", nil
}

func TestAddUploadDownloadAndDeleteFile(t *testing.T) {
	store := newMemDriveStore()
	blobDir := t.TempDir()
	blobStore, err := storage.NewLocalStorage(blobDir)
	if err != nil {
		t.Fatalf("NewLocalStorage: %v", err)
	}
	defer blobStore.Close()

	views, err := web.NewRenderer()
	if err != nil {
		t.Fatalf("NewRenderer: %v", err)
	}

	authMgr := auth.NewManager("test-secret", time.Hour, false)
	srv := NewServer(store, blobStore, authMgr, views)

	tok, err := authMgr.IssueToken("user-1", "alice@example.com")
	if err != nil {
		t.Fatalf("IssueToken: %v", err)
	}
	sessionCookie := &http.Cookie{Name: auth.DefaultCookieName, Value: tok}

	// 0. Health check works without auth
	hzReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	hzRec := httptest.NewRecorder()
	srv.ServeHTTP(hzRec, hzReq)
	if hzRec.Code != http.StatusOK || strings.TrimSpace(hzRec.Body.String()) != "ok" {
		t.Fatalf("healthz got %d / %q", hzRec.Code, hzRec.Body.String())
	}

	// 1. Add a new file via /files/create
	form := url.Values{}
	form.Set("name", "todo.txt")
	form.Set("content", "buy milk\nwrite tests\n")

	req := httptest.NewRequest(http.MethodPost, "/files/create", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.AddCookie(sessionCookie)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("create file status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "todo.txt") || !strings.Contains(rec.Body.String(), "File added.") {
		t.Fatalf("expected created file in response HTML, got: %s", rec.Body.String())
	}

	nodes, _ := store.ListChildren(context.Background(), "user-1", nil)
	if len(nodes) != 1 || nodes[0].Name != "todo.txt" || nodes[0].BlobID == nil {
		t.Fatalf("unexpected stored nodes after create: %+v", nodes)
	}
	createdID := nodes[0].ID
	createdBlobID := *nodes[0].BlobID

	// 2. Download the added file via /files/{id}/download
	dlReq := httptest.NewRequest(http.MethodGet, "/files/"+createdID+"/download", nil)
	dlReq.AddCookie(sessionCookie)
	dlRec := httptest.NewRecorder()
	srv.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK || dlRec.Body.String() != "buy milk\nwrite tests\n" {
		t.Fatalf("download got %d / %q", dlRec.Code, dlRec.Body.String())
	}

	// 3. Delete the file via DELETE /files/{id} and verify disk blob removal
	delReq := httptest.NewRequest(http.MethodDelete, "/files/"+createdID, nil)
	delReq.Header.Set("HX-Request", "true")
	delReq.AddCookie(sessionCookie)
	delRec := httptest.NewRecorder()
	srv.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK || !strings.Contains(delRec.Body.String(), "File deleted.") {
		t.Fatalf("delete file got %d / %s", delRec.Code, delRec.Body.String())
	}
	if _, _, err := blobStore.Open(createdBlobID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected blob to be deleted from disk, got err=%v", err)
	}

	// 4. Upload a file via multipart POST /files and delete via DELETE /nodes/{id}
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, err := mw.CreateFormFile("file", "report.bin")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := io.WriteString(fw, "binary-payload"); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	_ = mw.Close()

	upReq := httptest.NewRequest(http.MethodPost, "/files", &mpBuf)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq.Header.Set("HX-Request", "true")
	upReq.AddCookie(sessionCookie)
	upRec := httptest.NewRecorder()
	srv.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusOK || !strings.Contains(upRec.Body.String(), "report.bin") {
		t.Fatalf("upload got %d / %s", upRec.Code, upRec.Body.String())
	}

	nodes, _ = store.ListChildren(context.Background(), "user-1", nil)
	if len(nodes) != 1 || nodes[0].Name != "report.bin" {
		t.Fatalf("unexpected nodes after upload: %+v", nodes)
	}
	uploadedBlobID := *nodes[0].BlobID

	delNodeReq := httptest.NewRequest(http.MethodDelete, "/nodes/"+nodes[0].ID, nil)
	delNodeReq.Header.Set("HX-Request", "true")
	delNodeReq.AddCookie(sessionCookie)
	delNodeRec := httptest.NewRecorder()
	srv.ServeHTTP(delNodeRec, delNodeReq)
	if delNodeRec.Code != http.StatusOK {
		t.Fatalf("delete node status = %d", delNodeRec.Code)
	}
	if _, _, err := blobStore.Open(uploadedBlobID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected uploaded blob to be deleted from disk, got err=%v", err)
	}
}
