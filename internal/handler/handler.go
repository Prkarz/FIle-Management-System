package handler

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"gdrive/internal/auth"
	"gdrive/internal/db"
	"gdrive/internal/storage"
	"gdrive/internal/web"
)

// DriveStore abstracts PostgreSQL metadata operations used by HTTP handlers.
type DriveStore interface {
	Ping(ctx context.Context) error
	CreateUser(ctx context.Context, email, passwordHash string) (db.User, error)
	GetUserByEmail(ctx context.Context, email string) (db.User, error)
	CreateFolder(ctx context.Context, ownerID string, parentID *string, name string) (db.Node, error)
	CreateFile(ctx context.Context, ownerID string, parentID *string, name string, sizeBytes int64, mimeType, blobID string) (db.Node, error)
	GetNode(ctx context.Context, nodeID string) (db.Node, error)
	ListChildren(ctx context.Context, ownerID string, parentID *string) ([]db.Node, error)
	GetBreadcrumbsForUser(ctx context.Context, userID, nodeID string) ([]db.Breadcrumb, error)
	RenameNode(ctx context.Context, nodeID, newName string) (db.Node, error)
	DeleteNode(ctx context.Context, nodeID string) ([]string, error)
	ShareNode(ctx context.Context, nodeID, sharedWithEmail, permission string) (db.Share, error)
	RevokeShare(ctx context.Context, nodeID, sharedWithUserID string) error
	ListNodeShares(ctx context.Context, nodeID string) ([]db.Share, error)
	ListSharedWithUser(ctx context.Context, userID string) ([]db.Node, error)
	CheckAccess(ctx context.Context, userID, nodeID string) (string, error)
}

type Server struct {
	db      DriveStore
	storage *storage.LocalStorage
	auth    *auth.Manager
	views   *web.Renderer
}

// NewServer constructs the HTTP handler tree using Go 1.24+ ServeMux method routing.
func NewServer(store DriveStore, storeFS *storage.LocalStorage, authMgr *auth.Manager, views *web.Renderer) http.Handler {
	s := &Server{
		db:      store,
		storage: storeFS,
		auth:    authMgr,
		views:   views,
	}

	mux := http.NewServeMux()

	// Public health & auth endpoints
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("POST /login", s.handleLoginSubmit)
	mux.HandleFunc("GET /register", s.handleRegisterPage)
	mux.HandleFunc("POST /register", s.handleRegisterSubmit)
	mux.HandleFunc("POST /logout", s.handleLogout)

	// Protected Drive endpoints
	protected := http.NewServeMux()
	protected.HandleFunc("GET /{$}", s.handleDriveRoot)
	protected.HandleFunc("GET /folders/{id}", s.handleDriveFolder)
	protected.HandleFunc("GET /shared", s.handleSharedPage)
	protected.HandleFunc("GET /partials/nodes", s.handleNodesPartial)

	protected.HandleFunc("POST /folders", s.handleCreateFolder)
	protected.HandleFunc("GET /files/new", s.handleNewFileModal)
	protected.HandleFunc("POST /files/create", s.handleCreateFile)
	protected.HandleFunc("POST /files", s.handleUploadFile)
	protected.HandleFunc("GET /files/{id}/download", s.handleDownloadFile)
	protected.HandleFunc("DELETE /files/{id}", s.handleDeleteFile)
	protected.HandleFunc("POST /nodes/{id}/rename", s.handleRenameNode)
	protected.HandleFunc("DELETE /nodes/{id}", s.handleDeleteNode)

	protected.HandleFunc("GET /nodes/{id}/shares", s.handleShareModal)
	protected.HandleFunc("POST /nodes/{id}/shares", s.handleAddShare)
	protected.HandleFunc("DELETE /nodes/{id}/shares/{userId}", s.handleRevokeShare)

	mux.Handle("/", authMgr.Middleware(protected))
	return mux
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if _, err := s.auth.AuthenticateRequest(r); err == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderAuth(w, http.StatusOK, web.AuthViewData{Mode: "login"})
}

func (s *Server) handleRegisterPage(w http.ResponseWriter, r *http.Request) {
	if _, err := s.auth.AuthenticateRequest(r); err == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderAuth(w, http.StatusOK, web.AuthViewData{Mode: "register"})
}

func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	password := r.FormValue("password")

	if email == "" || password == "" {
		s.renderAuth(w, http.StatusBadRequest, web.AuthViewData{
			Mode:  "login",
			Email: email,
			Error: "Email and password are required.",
		})
		return
	}

	user, err := s.db.GetUserByEmail(r.Context(), email)
	if err != nil || auth.CheckPassword(user.PasswordHash, password) != nil {
		s.renderAuth(w, http.StatusUnauthorized, web.AuthViewData{
			Mode:  "login",
			Email: email,
			Error: "Invalid email or password.",
		})
		return
	}

	token, err := s.auth.IssueToken(user.ID, user.Email)
	if err != nil {
		http.Error(w, "failed to create session", http.StatusInternalServerError)
		return
	}
	s.auth.SetCookie(w, token)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleRegisterSubmit(w http.ResponseWriter, r *http.Request) {
	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	password := r.FormValue("password")

	if email == "" || !strings.Contains(email, "@") {
		s.renderAuth(w, http.StatusBadRequest, web.AuthViewData{
			Mode:  "register",
			Email: email,
			Error: "Please enter a valid email address.",
		})
		return
	}
	if len(password) < 8 {
		s.renderAuth(w, http.StatusBadRequest, web.AuthViewData{
			Mode:  "register",
			Email: email,
			Error: "Password must be at least 8 characters.",
		})
		return
	}

	hash, err := auth.HashPassword(password)
	if err != nil {
		http.Error(w, "failed to hash password", http.StatusInternalServerError)
		return
	}

	user, err := s.db.CreateUser(r.Context(), email, hash)
	if errors.Is(err, db.ErrAlreadyExists) {
		s.renderAuth(w, http.StatusConflict, web.AuthViewData{
			Mode:  "register",
			Email: email,
			Error: "An account with this email already exists.",
		})
		return
	}
	if err != nil {
		http.Error(w, "failed to register user", http.StatusInternalServerError)
		return
	}

	token, err := s.auth.IssueToken(user.ID, user.Email)
	if err != nil {
		http.Error(w, "failed to create session", http.StatusInternalServerError)
		return
	}
	s.auth.SetCookie(w, token)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.auth.ClearCookie(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) handleDriveRoot(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.UserFromContext(r.Context())
	data, status, err := s.buildDriveView(r.Context(), claims, "", "my-drive", "", "")
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	s.renderDrive(w, http.StatusOK, data)
}

func (s *Server) handleDriveFolder(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.UserFromContext(r.Context())
	folderID := r.PathValue("id")
	data, status, err := s.buildDriveView(r.Context(), claims, folderID, "my-drive", "", "")
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	s.renderDrive(w, http.StatusOK, data)
}

func (s *Server) handleSharedPage(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.UserFromContext(r.Context())
	data, status, err := s.buildDriveView(r.Context(), claims, "", "shared", "", "")
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	s.renderDrive(w, http.StatusOK, data)
}

func (s *Server) handleNodesPartial(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.UserFromContext(r.Context())
	parentID := strings.TrimSpace(r.URL.Query().Get("parent_id"))
	view := strings.TrimSpace(r.URL.Query().Get("view"))
	if view == "" {
		view = "my-drive"
	}

	data, status, err := s.buildDriveView(r.Context(), claims, parentID, view, "", "")
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	s.renderDrivePartial(w, http.StatusOK, data)
}

func (s *Server) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.UserFromContext(r.Context())
	parentID := strings.TrimSpace(r.FormValue("parent_id"))
	name := strings.TrimSpace(r.FormValue("name"))

	if name == "" || strings.ContainsAny(name, `/\`) {
		s.renderDriveError(w, r, claims, parentID, "my-drive", "Folder name cannot be empty or contain slashes.")
		return
	}

	parentPtr, ok := s.validateWriteParent(w, r, claims, parentID)
	if !ok {
		return
	}

	if _, err := s.db.CreateFolder(r.Context(), claims.UserID, parentPtr, name); err != nil {
		if errors.Is(err, db.ErrAlreadyExists) {
			s.renderDriveError(w, r, claims, parentID, "my-drive", "An item with that name already exists here.")
			return
		}
		http.Error(w, "failed to create folder", http.StatusInternalServerError)
		return
	}

	data, status, err := s.buildDriveView(r.Context(), claims, parentID, "my-drive", "", "Folder created.")
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	s.respondDrive(w, r, data)
}

func (s *Server) handleNewFileModal(w http.ResponseWriter, r *http.Request) {
	parentID := strings.TrimSpace(r.URL.Query().Get("parent_id"))
	s.renderNewFileModal(w, http.StatusOK, web.NewFileModalData{
		ParentID: parentID,
	})
}

func (s *Server) handleCreateFile(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.UserFromContext(r.Context())
	parentID := strings.TrimSpace(r.FormValue("parent_id"))
	name := sanitizeFilename(r.FormValue("name"))
	content := r.FormValue("content")

	if name == "" || strings.ContainsAny(r.FormValue("name"), `/\`) {
		s.renderDriveError(w, r, claims, parentID, "my-drive", "File name cannot be empty or contain slashes.")
		return
	}

	parentPtr, ok := s.validateWriteParent(w, r, claims, parentID)
	if !ok {
		return
	}

	blobID, sizeBytes, err := s.storage.Save(strings.NewReader(content))
	if err != nil {
		s.renderDriveError(w, r, claims, parentID, "my-drive", "Failed to save file to storage.")
		return
	}

	mimeType := mime.TypeByExtension(filepath.Ext(name))
	if mimeType == "" {
		if len(content) > 0 {
			mimeType = http.DetectContentType([]byte(content))
		} else {
			mimeType = "text/plain; charset=utf-8"
		}
	}

	if _, err := s.db.CreateFile(r.Context(), claims.UserID, parentPtr, name, sizeBytes, mimeType, blobID); err != nil {
		_ = s.storage.Delete(blobID)
		if errors.Is(err, db.ErrAlreadyExists) {
			s.renderDriveError(w, r, claims, parentID, "my-drive", "A file with that name already exists here.")
			return
		}
		http.Error(w, "failed to record file metadata", http.StatusInternalServerError)
		return
	}

	data, status, err := s.buildDriveView(r.Context(), claims, parentID, "my-drive", "", "File added.")
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	s.respondDrive(w, r, data)
}

func (s *Server) handleUploadFile(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.UserFromContext(r.Context())
	parentID := strings.TrimSpace(r.URL.Query().Get("parent_id"))

	mr, err := r.MultipartReader()
	if err != nil {
		s.renderDriveError(w, r, claims, parentID, "my-drive", "Invalid multipart upload request.")
		return
	}

	var uploadedCount int
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			s.renderDriveError(w, r, claims, parentID, "my-drive", "Failed while reading upload stream.")
			return
		}

		if part.FormName() == "parent_id" {
			raw, readErr := io.ReadAll(io.LimitReader(part, 128))
			_ = part.Close()
			if readErr == nil && parentID == "" {
				parentID = strings.TrimSpace(string(raw))
			}
			continue
		}

		if part.FormName() != "file" || part.FileName() == "" {
			_ = part.Close()
			continue
		}

		parentPtr, ok := s.validateWriteParent(w, r, claims, parentID)
		if !ok {
			_ = part.Close()
			return
		}

		filename := sanitizeFilename(part.FileName())
		if filename == "" {
			_ = part.Close()
			s.renderDriveError(w, r, claims, parentID, "my-drive", "Invalid filename.")
			return
		}

		// Peek up to 512 bytes to detect MIME type, then stream the whole upload in one pass via io.Copy.
		sniffBuf := make([]byte, 512)
		n, readErr := io.ReadFull(part, sniffBuf)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			_ = part.Close()
			s.renderDriveError(w, r, claims, parentID, "my-drive", "Failed to read uploaded file.")
			return
		}
		sniffBuf = sniffBuf[:n]

		mimeType := part.Header.Get("Content-Type")
		if mimeType == "" || mimeType == "application/octet-stream" {
			mimeType = http.DetectContentType(sniffBuf)
		}

		stream := io.MultiReader(bytes.NewReader(sniffBuf), part)
		blobID, sizeBytes, saveErr := s.storage.Save(stream)
		_ = part.Close()
		if saveErr != nil {
			s.renderDriveError(w, r, claims, parentID, "my-drive", "Failed to save file to storage.")
			return
		}

		if _, err := s.db.CreateFile(r.Context(), claims.UserID, parentPtr, filename, sizeBytes, mimeType, blobID); err != nil {
			_ = s.storage.Delete(blobID)
			if errors.Is(err, db.ErrAlreadyExists) {
				s.renderDriveError(w, r, claims, parentID, "my-drive", "A file with that name already exists here.")
				return
			}
			http.Error(w, "failed to record file metadata", http.StatusInternalServerError)
			return
		}
		uploadedCount++
	}

	if uploadedCount == 0 {
		s.renderDriveError(w, r, claims, parentID, "my-drive", "Please select a file to upload.")
		return
	}

	notice := "File uploaded."
	if uploadedCount > 1 {
		notice = "Files uploaded."
	}
	data, status, err := s.buildDriveView(r.Context(), claims, parentID, "my-drive", "", notice)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	s.respondDrive(w, r, data)
}

func (s *Server) handleDownloadFile(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.UserFromContext(r.Context())
	nodeID := r.PathValue("id")

	if _, err := s.db.CheckAccess(r.Context(), claims.UserID, nodeID); err != nil {
		s.writeDBErr(w, err)
		return
	}

	node, err := s.db.GetNode(r.Context(), nodeID)
	if err != nil {
		s.writeDBErr(w, err)
		return
	}
	if node.IsFolder || node.BlobID == nil {
		http.Error(w, "cannot download a folder", http.StatusBadRequest)
		return
	}

	f, _, err := s.storage.Open(*node.BlobID)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "blob missing from storage", http.StatusNotFound)
			return
		}
		http.Error(w, "failed to open file", http.StatusInternalServerError)
		return
	}
	defer f.Close()

	if node.MimeType != "" {
		w.Header().Set("Content-Type", node.MimeType)
	}
	if disp := mime.FormatMediaType("attachment", map[string]string{"filename": node.Name}); disp != "" {
		w.Header().Set("Content-Disposition", disp)
	}

	http.ServeContent(w, r, node.Name, node.UpdatedAt, f)
}

func (s *Server) handleRenameNode(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.UserFromContext(r.Context())
	nodeID := r.PathValue("id")
	view := strings.TrimSpace(r.URL.Query().Get("view"))
	if view == "" {
		view = "my-drive"
	}
	parentID := strings.TrimSpace(r.URL.Query().Get("parent_id"))

	perm, err := s.db.CheckAccess(r.Context(), claims.UserID, nodeID)
	if err != nil {
		s.writeDBErr(w, err)
		return
	}
	if perm != "owner" && perm != "write" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	newName := strings.TrimSpace(r.Header.Get("HX-Prompt"))
	if newName == "" {
		newName = strings.TrimSpace(r.FormValue("name"))
	}
	if newName == "" || strings.ContainsAny(newName, `/\`) {
		s.renderDriveError(w, r, claims, parentID, view, "Name cannot be empty or contain slashes.")
		return
	}

	if _, err := s.db.RenameNode(r.Context(), nodeID, newName); err != nil {
		if errors.Is(err, db.ErrAlreadyExists) {
			s.renderDriveError(w, r, claims, parentID, view, "An item with that name already exists here.")
			return
		}
		s.writeDBErr(w, err)
		return
	}

	data, status, err := s.buildDriveView(r.Context(), claims, parentID, view, "", "Renamed successfully.")
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	s.respondDrive(w, r, data)
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.UserFromContext(r.Context())
	fileID := r.PathValue("id")

	node, err := s.db.GetNode(r.Context(), fileID)
	if err != nil {
		s.writeDBErr(w, err)
		return
	}
	if node.IsFolder {
		http.Error(w, "node is a folder", http.StatusBadRequest)
		return
	}

	s.deleteNodeAndRespond(w, r, claims, fileID, "File deleted.")
}

func (s *Server) handleDeleteNode(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.UserFromContext(r.Context())
	s.deleteNodeAndRespond(w, r, claims, r.PathValue("id"), "Deleted.")
}

func (s *Server) deleteNodeAndRespond(w http.ResponseWriter, r *http.Request, claims *auth.Claims, nodeID, notice string) {
	view := strings.TrimSpace(r.URL.Query().Get("view"))
	if view == "" {
		view = "my-drive"
	}
	parentID := strings.TrimSpace(r.URL.Query().Get("parent_id"))

	perm, err := s.db.CheckAccess(r.Context(), claims.UserID, nodeID)
	if err != nil {
		s.writeDBErr(w, err)
		return
	}
	if perm != "owner" && perm != "write" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	blobIDs, err := s.db.DeleteNode(r.Context(), nodeID)
	if err != nil {
		s.writeDBErr(w, err)
		return
	}
	for _, blobID := range blobIDs {
		if delErr := s.storage.Delete(blobID); delErr != nil {
			log.Printf("warn: failed to delete blob %s: %v", blobID, delErr)
		}
	}

	data, status, err := s.buildDriveView(r.Context(), claims, parentID, view, "", notice)
	if err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	s.respondDrive(w, r, data)
}

func (s *Server) handleShareModal(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.UserFromContext(r.Context())
	nodeID := r.PathValue("id")

	node, perm, err := s.requireOwner(r.Context(), claims.UserID, nodeID)
	if err != nil {
		s.writeDBErr(w, err)
		return
	}
	_ = perm

	shares, err := s.db.ListNodeShares(r.Context(), nodeID)
	if err != nil {
		http.Error(w, "failed to load shares", http.StatusInternalServerError)
		return
	}

	s.renderShareModal(w, http.StatusOK, web.ShareModalData{
		Node:   node,
		Shares: shares,
	})
}

func (s *Server) handleAddShare(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.UserFromContext(r.Context())
	nodeID := r.PathValue("id")

	node, _, err := s.requireOwner(r.Context(), claims.UserID, nodeID)
	if err != nil {
		s.writeDBErr(w, err)
		return
	}

	email := strings.ToLower(strings.TrimSpace(r.FormValue("email")))
	permission := strings.TrimSpace(r.FormValue("permission"))
	if permission != "write" {
		permission = "read"
	}

	var modalErr string
	if email == "" || email == claims.Email {
		modalErr = "Enter another registered user's email."
	} else if _, err := s.db.ShareNode(r.Context(), nodeID, email, permission); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			modalErr = "No user found with that email."
		} else {
			modalErr = "Failed to share item."
		}
	}

	shares, err := s.db.ListNodeShares(r.Context(), nodeID)
	if err != nil {
		http.Error(w, "failed to load shares", http.StatusInternalServerError)
		return
	}

	s.renderShareModal(w, http.StatusOK, web.ShareModalData{
		Node:   node,
		Shares: shares,
		Error:  modalErr,
	})
}

func (s *Server) handleRevokeShare(w http.ResponseWriter, r *http.Request) {
	claims, _ := auth.UserFromContext(r.Context())
	nodeID := r.PathValue("id")
	targetUserID := r.PathValue("userId")

	node, _, err := s.requireOwner(r.Context(), claims.UserID, nodeID)
	if err != nil {
		s.writeDBErr(w, err)
		return
	}

	if err := s.db.RevokeShare(r.Context(), nodeID, targetUserID); err != nil && !errors.Is(err, db.ErrNotFound) {
		http.Error(w, "failed to revoke share", http.StatusInternalServerError)
		return
	}

	shares, err := s.db.ListNodeShares(r.Context(), nodeID)
	if err != nil {
		http.Error(w, "failed to load shares", http.StatusInternalServerError)
		return
	}

	s.renderShareModal(w, http.StatusOK, web.ShareModalData{
		Node:   node,
		Shares: shares,
	})
}

func (s *Server) requireOwner(ctx context.Context, userID, nodeID string) (db.Node, string, error) {
	node, err := s.db.GetNode(ctx, nodeID)
	if err != nil {
		return db.Node{}, "", err
	}
	perm, err := s.db.CheckAccess(ctx, userID, nodeID)
	if err != nil {
		return db.Node{}, "", err
	}
	if perm != "owner" {
		return db.Node{}, "", db.ErrForbidden
	}
	return node, perm, nil
}

func (s *Server) buildDriveView(
	ctx context.Context,
	claims *auth.Claims,
	parentID string,
	view string,
	errMsg string,
	notice string,
) (web.DriveViewData, int, error) {
	data := web.DriveViewData{
		UserID:          claims.UserID,
		UserEmail:       claims.Email,
		CurrentFolderID: parentID,
		View:            view,
		Error:           errMsg,
		Notice:          notice,
	}

	if view == "shared" && parentID == "" {
		nodes, err := s.db.ListSharedWithUser(ctx, claims.UserID)
		if err != nil {
			return data, http.StatusInternalServerError, errors.New("failed to load shared items")
		}
		data.Nodes = nodes
		data.CanWrite = false
		return data, http.StatusOK, nil
	}

	if parentID == "" {
		nodes, err := s.db.ListChildren(ctx, claims.UserID, nil)
		if err != nil {
			return data, http.StatusInternalServerError, errors.New("failed to load root items")
		}
		for i := range nodes {
			nodes[i].Permission = "owner"
		}
		data.Nodes = nodes
		data.CanWrite = true
		return data, http.StatusOK, nil
	}

	perm, err := s.db.CheckAccess(ctx, claims.UserID, parentID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return data, http.StatusNotFound, errors.New("folder not found")
		}
		if errors.Is(err, db.ErrForbidden) {
			return data, http.StatusForbidden, errors.New("forbidden")
		}
		return data, http.StatusInternalServerError, errors.New("access check failed")
	}

	folder, err := s.db.GetNode(ctx, parentID)
	if err != nil {
		return data, http.StatusNotFound, errors.New("folder not found")
	}
	if !folder.IsFolder {
		return data, http.StatusBadRequest, errors.New("node is not a folder")
	}

	crumbs, err := s.db.GetBreadcrumbsForUser(ctx, claims.UserID, parentID)
	if err != nil {
		return data, http.StatusInternalServerError, errors.New("failed to build breadcrumbs")
	}

	nodes, err := s.db.ListChildren(ctx, claims.UserID, &parentID)
	if err != nil {
		return data, http.StatusInternalServerError, errors.New("failed to list folder contents")
	}
	for i := range nodes {
		if nodes[i].OwnerID == claims.UserID {
			nodes[i].Permission = "owner"
		} else {
			nodes[i].Permission = perm
		}
	}

	data.Breadcrumbs = crumbs
	data.Nodes = nodes
	data.CanWrite = perm == "owner" || perm == "write"
	data.InSharedTree = folder.OwnerID != claims.UserID && perm != "owner"
	return data, http.StatusOK, nil
}

func (s *Server) respondDrive(w http.ResponseWriter, r *http.Request, data web.DriveViewData) {
	if r.Header.Get("HX-Request") == "true" {
		s.renderDrivePartial(w, http.StatusOK, data)
		return
	}
	if data.CurrentFolderID != "" {
		http.Redirect(w, r, "/folders/"+data.CurrentFolderID, http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) renderDriveError(w http.ResponseWriter, r *http.Request, claims *auth.Claims, parentID, view, msg string) {
	data, status, err := s.buildDriveView(r.Context(), claims, parentID, view, msg, "")
	if err != nil {
		http.Error(w, msg, status)
		return
	}
	if r.Header.Get("HX-Request") == "true" {
		s.renderDrivePartial(w, http.StatusOK, data)
		return
	}
	s.renderDrive(w, http.StatusBadRequest, data)
}

func (s *Server) writeDBErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrNotFound):
		http.Error(w, "not found", http.StatusNotFound)
	case errors.Is(err, db.ErrForbidden):
		http.Error(w, "forbidden", http.StatusForbidden)
	default:
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}
}

func (s *Server) renderAuth(w http.ResponseWriter, status int, data web.AuthViewData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.views.RenderAuth(w, data); err != nil {
		log.Printf("render auth template: %v", err)
	}
}

func (s *Server) renderDrive(w http.ResponseWriter, status int, data web.DriveViewData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.views.RenderDrive(w, data); err != nil {
		log.Printf("render drive template: %v", err)
	}
}

func (s *Server) renderDrivePartial(w http.ResponseWriter, status int, data web.DriveViewData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.views.RenderDrivePartial(w, data); err != nil {
		log.Printf("render drive partial template: %v", err)
	}
}

func (s *Server) renderShareModal(w http.ResponseWriter, status int, data web.ShareModalData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.views.RenderShareModal(w, data); err != nil {
		log.Printf("render share modal template: %v", err)
	}
}

func (s *Server) renderNewFileModal(w http.ResponseWriter, status int, data web.NewFileModalData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.views.RenderNewFileModal(w, data); err != nil {
		log.Printf("render new file modal template: %v", err)
	}
}

func (s *Server) validateWriteParent(w http.ResponseWriter, r *http.Request, claims *auth.Claims, parentID string) (*string, bool) {
	if parentID == "" {
		return nil, true
	}
	perm, err := s.db.CheckAccess(r.Context(), claims.UserID, parentID)
	if err != nil {
		s.writeDBErr(w, err)
		return nil, false
	}
	if perm != "owner" && perm != "write" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return nil, false
	}
	folder, err := s.db.GetNode(r.Context(), parentID)
	if err != nil || !folder.IsFolder {
		s.renderDriveError(w, r, claims, "", "my-drive", "Target parent is not a folder.")
		return nil, false
	}
	return &parentID, true
}

func sanitizeFilename(raw string) string {
	cleaned := path.Base(strings.ReplaceAll(strings.TrimSpace(raw), `\`, `/`))
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return ""
	}
	return cleaned
}
