package web

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"gdrive/internal/db"
)

func TestEmbeddedTemplatesRender(t *testing.T) {
	r, err := NewRenderer()
	if err != nil {
		t.Fatalf("NewRenderer: %v", err)
	}

	var authBuf bytes.Buffer
	if err := r.RenderAuth(&authBuf, AuthViewData{Mode: "login", Email: "a@b.com"}); err != nil {
		t.Fatalf("RenderAuth: %v", err)
	}
	if !strings.Contains(authBuf.String(), `action="/login"`) {
		t.Fatalf("expected login form in auth HTML")
	}

	now := time.Now()
	driveData := DriveViewData{
		UserID:    "u1",
		UserEmail: "a@b.com",
		View:      "my-drive",
		CanWrite:  true,
		Nodes: []db.Node{
			{ID: "f1", OwnerID: "u1", Name: "Docs", IsFolder: true, Permission: "owner", UpdatedAt: now},
			{ID: "f2", OwnerID: "u1", Name: "notes.txt", IsFolder: false, SizeBytes: 2048, Permission: "owner", UpdatedAt: now},
		},
	}

	var partialBuf bytes.Buffer
	if err := r.RenderDrivePartial(&partialBuf, driveData); err != nil {
		t.Fatalf("RenderDrivePartial: %v", err)
	}
	out := partialBuf.String()
	if !strings.Contains(out, "Docs") || !strings.Contains(out, "2.0 KB") || !strings.Contains(out, "/files/f2/download") {
		t.Fatalf("unexpected partial HTML: %s", out)
	}

	var modalBuf bytes.Buffer
	if err := r.RenderShareModal(&modalBuf, ShareModalData{
		Node: db.Node{ID: "f1", Name: "Docs"},
		Shares: []db.Share{
			{SharedWithID: "u2", SharedWithEmail: "bob@b.com", Permission: "read"},
		},
	}); err != nil {
		t.Fatalf("RenderShareModal: %v", err)
	}
	if !strings.Contains(modalBuf.String(), "bob@b.com") {
		t.Fatalf("expected shared user email in modal HTML")
	}

	var newFileBuf bytes.Buffer
	if err := r.RenderNewFileModal(&newFileBuf, NewFileModalData{ParentID: "f1"}); err != nil {
		t.Fatalf("RenderNewFileModal: %v", err)
	}
	if !strings.Contains(newFileBuf.String(), `hx-post="/files/create"`) {
		t.Fatalf("expected /files/create form in new file modal HTML")
	}
}
