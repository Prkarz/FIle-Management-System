package web

import (
	"embed"
	"fmt"
	"html/template"
	"io"

	"gdrive/internal/db"
)

//go:embed templates/*.html
var templateFS embed.FS

type AuthViewData struct {
	Mode  string // "login" or "register"
	Email string
	Error string
}

type DriveViewData struct {
	UserID          string
	UserEmail       string
	CurrentFolderID string
	View            string // "my-drive" or "shared"
	InSharedTree    bool
	CanWrite        bool
	Breadcrumbs     []db.Breadcrumb
	Nodes           []db.Node
	Error           string
	Notice          string
}

type ShareModalData struct {
	Node   db.Node
	Shares []db.Share
	Error  string
}

type NewFileModalData struct {
	ParentID string
	Name     string
	Content  string
	Error    string
}

type Renderer struct {
	authPage  *template.Template
	drivePage *template.Template
	partials  *template.Template
}

// NewRenderer parses all embedded Go html/template files using //go:embed.
func NewRenderer() (*Renderer, error) {
	funcs := template.FuncMap{
		"formatBytes": formatBytes,
		"canModify": func(perm string) bool {
			return perm == "owner" || perm == "write"
		},
		"isOwner": func(perm string) bool {
			return perm == "owner"
		},
	}

	authPage, err := template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/auth.html")
	if err != nil {
		return nil, fmt.Errorf("parse auth templates: %w", err)
	}

	drivePage, err := template.New("layout.html").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/drive.html", "templates/drive_content.html")
	if err != nil {
		return nil, fmt.Errorf("parse drive templates: %w", err)
	}

	partials, err := template.New("partials").Funcs(funcs).ParseFS(templateFS, "templates/drive_content.html", "templates/share_modal.html", "templates/new_file_modal.html")
	if err != nil {
		return nil, fmt.Errorf("parse partial templates: %w", err)
	}

	return &Renderer{
		authPage:  authPage,
		drivePage: drivePage,
		partials:  partials,
	}, nil
}

func (r *Renderer) RenderAuth(w io.Writer, data AuthViewData) error {
	return r.authPage.ExecuteTemplate(w, "layout", data)
}

func (r *Renderer) RenderDrive(w io.Writer, data DriveViewData) error {
	return r.drivePage.ExecuteTemplate(w, "layout", data)
}

func (r *Renderer) RenderDrivePartial(w io.Writer, data DriveViewData) error {
	return r.partials.ExecuteTemplate(w, "drive_content", data)
}

func (r *Renderer) RenderShareModal(w io.Writer, data ShareModalData) error {
	return r.partials.ExecuteTemplate(w, "share_modal", data)
}

func (r *Renderer) RenderNewFileModal(w io.Writer, data NewFileModalData) error {
	return r.partials.ExecuteTemplate(w, "new_file_modal", data)
}

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
