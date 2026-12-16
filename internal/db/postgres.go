package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound      = errors.New("not found")
	ErrAlreadyExists = errors.New("already exists")
	ErrForbidden     = errors.New("forbidden")
	ErrInvalidMove   = errors.New("cannot move folder into itself or a descendant")
)

type User struct {
	ID           string
	Email        string
	PasswordHash string
	CreatedAt    time.Time
}

type Node struct {
	ID         string
	OwnerID    string
	ParentID   *string
	Name       string
	IsFolder   bool
	SizeBytes  int64
	MimeType   string
	BlobID     *string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	Permission string // Populated for shared listings ("owner", "write", "read")
	OwnerEmail string // Populated for shared-with-me listings
}

type Share struct {
	ID              string
	NodeID          string
	SharedWithID    string
	SharedWithEmail string
	Permission      string
	CreatedAt       time.Time
}

type Breadcrumb struct {
	ID   string
	Name string
}

type Store struct {
	Pool *pgxpool.Pool
}

// NewStore opens a pgxpool connection pool and verifies connectivity.
func NewStore(ctx context.Context, connString string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(connString)
	if err != nil {
		return nil, fmt.Errorf("parse postgres config: %w", err)
	}

	// Bound pool size for Supabase free-tier limits and recycle idle cross-region sockets.
	cfg.MaxConns = 10
	cfg.MinConns = 1
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute
	cfg.HealthCheckPeriod = 1 * time.Minute
	cfg.ConnConfig.ConnectTimeout = 10 * time.Second

	// Disable prepared statement caching for Supabase Transaction Pooler (port 6543).
	if cfg.ConnConfig.Port == 6543 {
		cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	}

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pgx pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &Store{Pool: pool}, nil
}

// Close closes the underlying connection pool.
func (s *Store) Close() {
	if s != nil && s.Pool != nil {
		s.Pool.Close()
	}
}

// Ping verifies database connectivity for readiness checks.
func (s *Store) Ping(ctx context.Context) error {
	if s == nil || s.Pool == nil {
		return errors.New("database pool not initialized")
	}
	return s.Pool.Ping(ctx)
}

// Migrate creates the users, adjacency-list nodes, and shares tables and indexes.
func (s *Store) Migrate(ctx context.Context) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS users (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	email TEXT NOT NULL UNIQUE,
	password_hash TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS nodes (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	owner_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	parent_id UUID REFERENCES nodes(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	is_folder BOOLEAN NOT NULL DEFAULT FALSE,
	size_bytes BIGINT NOT NULL DEFAULT 0,
	mime_type TEXT NOT NULL DEFAULT 'application/octet-stream',
	blob_id UUID,
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_nodes_unique_root_name
	ON nodes (owner_id, name) WHERE parent_id IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS idx_nodes_unique_child_name
	ON nodes (owner_id, parent_id, name) WHERE parent_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_nodes_parent_id ON nodes (parent_id);
CREATE INDEX IF NOT EXISTS idx_nodes_owner_id ON nodes (owner_id);

CREATE TABLE IF NOT EXISTS shares (
	id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	node_id UUID NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
	shared_with_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	permission TEXT NOT NULL CHECK (permission IN ('read', 'write')),
	created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
	UNIQUE (node_id, shared_with_user_id)
);

CREATE INDEX IF NOT EXISTS idx_shares_shared_with ON shares (shared_with_user_id);
`
	if _, err := s.Pool.Exec(ctx, ddl); err != nil {
		return fmt.Errorf("run migrations: %w", err)
	}
	return nil
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrAlreadyExists
	}
	return err
}

// CreateUser inserts a new user with a normalized lowercase email.
func (s *Store) CreateUser(ctx context.Context, email, passwordHash string) (User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	const q = `
INSERT INTO users (email, password_hash)
VALUES ($1, $2)
RETURNING id::text, email, password_hash, created_at
`
	var u User
	err := s.Pool.QueryRow(ctx, q, email, passwordHash).Scan(&u.ID, &u.Email, &u.PasswordHash, &u.CreatedAt)
	return u, mapErr(err)
}

// GetUserByEmail fetches a user by normalized email.
func (s *Store) GetUserByEmail(ctx context.Context, email string) (User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	const q = `
SELECT id::text, email, password_hash, created_at
FROM users
WHERE email = $1
`
	var u User
	err := s.Pool.QueryRow(ctx, q, email).Scan(&u.ID, &u.Email, &u.PasswordHash, &u.CreatedAt)
	return u, mapErr(err)
}

// GetUserByID fetches a user by UUID.
func (s *Store) GetUserByID(ctx context.Context, id string) (User, error) {
	const q = `
SELECT id::text, email, password_hash, created_at
FROM users
WHERE id = $1::uuid
`
	var u User
	err := s.Pool.QueryRow(ctx, q, id).Scan(&u.ID, &u.Email, &u.PasswordHash, &u.CreatedAt)
	return u, mapErr(err)
}

// CreateFolder inserts a folder node into the adjacency list.
func (s *Store) CreateFolder(ctx context.Context, ownerID string, parentID *string, name string) (Node, error) {
	name = strings.TrimSpace(name)
	const q = `
INSERT INTO nodes (owner_id, parent_id, name, is_folder, mime_type)
VALUES ($1::uuid, $2::uuid, $3, TRUE, 'inode/directory')
RETURNING id::text, owner_id::text, parent_id::text, name, is_folder, size_bytes, mime_type, blob_id::text, created_at, updated_at
`
	var n Node
	err := s.Pool.QueryRow(ctx, q, ownerID, parentID, name).Scan(
		&n.ID, &n.OwnerID, &n.ParentID, &n.Name, &n.IsFolder,
		&n.SizeBytes, &n.MimeType, &n.BlobID, &n.CreatedAt, &n.UpdatedAt,
	)
	return n, mapErr(err)
}

// CreateFile inserts a file node referencing a flat UUID blob stored on disk.
func (s *Store) CreateFile(ctx context.Context, ownerID string, parentID *string, name string, sizeBytes int64, mimeType, blobID string) (Node, error) {
	name = strings.TrimSpace(name)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	const q = `
INSERT INTO nodes (owner_id, parent_id, name, is_folder, size_bytes, mime_type, blob_id)
VALUES ($1::uuid, $2::uuid, $3, FALSE, $4, $5, $6::uuid)
RETURNING id::text, owner_id::text, parent_id::text, name, is_folder, size_bytes, mime_type, blob_id::text, created_at, updated_at
`
	var n Node
	err := s.Pool.QueryRow(ctx, q, ownerID, parentID, name, sizeBytes, mimeType, blobID).Scan(
		&n.ID, &n.OwnerID, &n.ParentID, &n.Name, &n.IsFolder,
		&n.SizeBytes, &n.MimeType, &n.BlobID, &n.CreatedAt, &n.UpdatedAt,
	)
	return n, mapErr(err)
}

// GetNode retrieves a single node by ID.
func (s *Store) GetNode(ctx context.Context, nodeID string) (Node, error) {
	const q = `
SELECT id::text, owner_id::text, parent_id::text, name, is_folder, size_bytes, mime_type, blob_id::text, created_at, updated_at
FROM nodes
WHERE id = $1::uuid
`
	var n Node
	err := s.Pool.QueryRow(ctx, q, nodeID).Scan(
		&n.ID, &n.OwnerID, &n.ParentID, &n.Name, &n.IsFolder,
		&n.SizeBytes, &n.MimeType, &n.BlobID, &n.CreatedAt, &n.UpdatedAt,
	)
	return n, mapErr(err)
}

// ListChildren returns direct children of parentID (or root items for ownerID when parentID is nil).
func (s *Store) ListChildren(ctx context.Context, ownerID string, parentID *string) ([]Node, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if parentID == nil {
		const q = `
SELECT id::text, owner_id::text, parent_id::text, name, is_folder, size_bytes, mime_type, blob_id::text, created_at, updated_at
FROM nodes
WHERE owner_id = $1::uuid AND parent_id IS NULL
ORDER BY is_folder DESC, LOWER(name) ASC
`
		rows, err = s.Pool.Query(ctx, q, ownerID)
	} else {
		const q = `
SELECT id::text, owner_id::text, parent_id::text, name, is_folder, size_bytes, mime_type, blob_id::text, created_at, updated_at
FROM nodes
WHERE parent_id = $1::uuid
ORDER BY is_folder DESC, LOWER(name) ASC
`
		rows, err = s.Pool.Query(ctx, q, *parentID)
	}
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	return scanNodes(rows)
}

// GetBreadcrumbs walks the adjacency list upward from nodeID to the root.
func (s *Store) GetBreadcrumbs(ctx context.Context, nodeID string) ([]Breadcrumb, error) {
	const q = `
WITH RECURSIVE chain AS (
	SELECT id, parent_id, name, 0 AS depth
	FROM nodes
	WHERE id = $1::uuid
	UNION ALL
	SELECT n.id, n.parent_id, n.name, c.depth + 1
	FROM nodes n
	JOIN chain c ON n.id = c.parent_id
)
SELECT id::text, name
FROM chain
ORDER BY depth DESC
`
	rows, err := s.Pool.Query(ctx, q, nodeID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var crumbs []Breadcrumb
	for rows.Next() {
		var b Breadcrumb
		if err := rows.Scan(&b.ID, &b.Name); err != nil {
			return nil, err
		}
		crumbs = append(crumbs, b)
	}
	return crumbs, rows.Err()
}

// GetBreadcrumbsForUser returns breadcrumbs starting at the highest ancestor accessible to userID.
func (s *Store) GetBreadcrumbsForUser(ctx context.Context, userID, nodeID string) ([]Breadcrumb, error) {
	const q = `
WITH RECURSIVE chain AS (
	SELECT id, parent_id, owner_id, name, 0 AS depth
	FROM nodes
	WHERE id = $1::uuid
	UNION ALL
	SELECT n.id, n.parent_id, n.owner_id, n.name, c.depth + 1
	FROM nodes n
	JOIN chain c ON n.id = c.parent_id
)
SELECT c.id::text,
       c.name,
       (c.owner_id = $2::uuid OR EXISTS(
           SELECT 1 FROM shares s WHERE s.node_id = c.id AND s.shared_with_user_id = $2::uuid
       )) AS accessible
FROM chain c
ORDER BY c.depth DESC
`
	rows, err := s.Pool.Query(ctx, q, nodeID, userID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	type row struct {
		crumb      Breadcrumb
		accessible bool
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.crumb.ID, &r.crumb.Name, &r.accessible); err != nil {
			return nil, err
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	start := -1
	for i, r := range all {
		if r.accessible {
			start = i
			break
		}
	}
	if start == -1 {
		return nil, ErrForbidden
	}

	crumbs := make([]Breadcrumb, 0, len(all)-start)
	for _, r := range all[start:] {
		crumbs = append(crumbs, r.crumb)
	}
	return crumbs, nil
}

// RenameNode updates a node's display name and updated_at timestamp.
func (s *Store) RenameNode(ctx context.Context, nodeID, newName string) (Node, error) {
	newName = strings.TrimSpace(newName)
	const q = `
UPDATE nodes
SET name = $2, updated_at = NOW()
WHERE id = $1::uuid
RETURNING id::text, owner_id::text, parent_id::text, name, is_folder, size_bytes, mime_type, blob_id::text, created_at, updated_at
`
	var n Node
	err := s.Pool.QueryRow(ctx, q, nodeID, newName).Scan(
		&n.ID, &n.OwnerID, &n.ParentID, &n.Name, &n.IsFolder,
		&n.SizeBytes, &n.MimeType, &n.BlobID, &n.CreatedAt, &n.UpdatedAt,
	)
	return n, mapErr(err)
}

// MoveNode updates parent_id after ensuring newParentID is not nodeID or a descendant of nodeID.
func (s *Store) MoveNode(ctx context.Context, nodeID string, newParentID *string) (Node, error) {
	if newParentID != nil {
		if *newParentID == nodeID {
			return Node{}, ErrInvalidMove
		}
		const cycleQuery = `
WITH RECURSIVE ancestors AS (
	SELECT id, parent_id
	FROM nodes
	WHERE id = $1::uuid
	UNION ALL
	SELECT n.id, n.parent_id
	FROM nodes n
	JOIN ancestors a ON n.id = a.parent_id
)
SELECT EXISTS(SELECT 1 FROM ancestors WHERE id = $2::uuid)
`
		var isDescendant bool
		if err := s.Pool.QueryRow(ctx, cycleQuery, *newParentID, nodeID).Scan(&isDescendant); err != nil {
			return Node{}, mapErr(err)
		}
		if isDescendant {
			return Node{}, ErrInvalidMove
		}
	}

	const q = `
UPDATE nodes
SET parent_id = $2::uuid, updated_at = NOW()
WHERE id = $1::uuid
RETURNING id::text, owner_id::text, parent_id::text, name, is_folder, size_bytes, mime_type, blob_id::text, created_at, updated_at
`
	var n Node
	err := s.Pool.QueryRow(ctx, q, nodeID, newParentID).Scan(
		&n.ID, &n.OwnerID, &n.ParentID, &n.Name, &n.IsFolder,
		&n.SizeBytes, &n.MimeType, &n.BlobID, &n.CreatedAt, &n.UpdatedAt,
	)
	return n, mapErr(err)
}

// DeleteNode deletes nodeID (and cascaded descendants) and returns all blob IDs to unlink from disk.
func (s *Store) DeleteNode(ctx context.Context, nodeID string) ([]string, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	const blobQuery = `
WITH RECURSIVE subtree AS (
	SELECT id, blob_id
	FROM nodes
	WHERE id = $1::uuid
	UNION ALL
	SELECT n.id, n.blob_id
	FROM nodes n
	JOIN subtree st ON n.parent_id = st.id
)
SELECT blob_id::text
FROM subtree
WHERE blob_id IS NOT NULL
`
	rows, err := tx.Query(ctx, blobQuery, nodeID)
	if err != nil {
		return nil, mapErr(err)
	}
	var blobIDs []string
	for rows.Next() {
		var blobID string
		if err := rows.Scan(&blobID); err != nil {
			rows.Close()
			return nil, err
		}
		blobIDs = append(blobIDs, blobID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	tag, err := tx.Exec(ctx, `DELETE FROM nodes WHERE id = $1::uuid`, nodeID)
	if err != nil {
		return nil, mapErr(err)
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return blobIDs, nil
}

// ShareNode grants or updates read/write access on nodeID to the user identified by email.
func (s *Store) ShareNode(ctx context.Context, nodeID, sharedWithEmail, permission string) (Share, error) {
	if permission != "read" && permission != "write" {
		permission = "read"
	}
	target, err := s.GetUserByEmail(ctx, sharedWithEmail)
	if err != nil {
		return Share{}, err
	}

	const q = `
INSERT INTO shares (node_id, shared_with_user_id, permission)
VALUES ($1::uuid, $2::uuid, $3)
ON CONFLICT (node_id, shared_with_user_id)
DO UPDATE SET permission = EXCLUDED.permission
RETURNING id::text, node_id::text, shared_with_user_id::text, permission, created_at
`
	var sh Share
	err = s.Pool.QueryRow(ctx, q, nodeID, target.ID, permission).Scan(
		&sh.ID, &sh.NodeID, &sh.SharedWithID, &sh.Permission, &sh.CreatedAt,
	)
	if err != nil {
		return Share{}, mapErr(err)
	}
	sh.SharedWithEmail = target.Email
	return sh, nil
}

// RevokeShare removes a user's share entry on nodeID.
func (s *Store) RevokeShare(ctx context.Context, nodeID, sharedWithUserID string) error {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM shares WHERE node_id = $1::uuid AND shared_with_user_id = $2::uuid`, nodeID, sharedWithUserID)
	if err != nil {
		return mapErr(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListNodeShares returns all active shares for a node.
func (s *Store) ListNodeShares(ctx context.Context, nodeID string) ([]Share, error) {
	const q = `
SELECT s.id::text, s.node_id::text, s.shared_with_user_id::text, u.email, s.permission, s.created_at
FROM shares s
JOIN users u ON u.id = s.shared_with_user_id
WHERE s.node_id = $1::uuid
ORDER BY u.email ASC
`
	rows, err := s.Pool.Query(ctx, q, nodeID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var shares []Share
	for rows.Next() {
		var sh Share
		if err := rows.Scan(&sh.ID, &sh.NodeID, &sh.SharedWithID, &sh.SharedWithEmail, &sh.Permission, &sh.CreatedAt); err != nil {
			return nil, err
		}
		shares = append(shares, sh)
	}
	return shares, rows.Err()
}

// ListSharedWithUser returns nodes directly shared with userID, including owner email and permission.
func (s *Store) ListSharedWithUser(ctx context.Context, userID string) ([]Node, error) {
	const q = `
SELECT n.id::text, n.owner_id::text, n.parent_id::text, n.name, n.is_folder,
       n.size_bytes, n.mime_type, n.blob_id::text, n.created_at, n.updated_at,
       s.permission, u.email
FROM shares s
JOIN nodes n ON n.id = s.node_id
JOIN users u ON u.id = n.owner_id
WHERE s.shared_with_user_id = $1::uuid
ORDER BY n.is_folder DESC, LOWER(n.name) ASC
`
	rows, err := s.Pool.Query(ctx, q, userID)
	if err != nil {
		return nil, mapErr(err)
	}
	defer rows.Close()

	var nodes []Node
	for rows.Next() {
		var n Node
		if err := rows.Scan(
			&n.ID, &n.OwnerID, &n.ParentID, &n.Name, &n.IsFolder,
			&n.SizeBytes, &n.MimeType, &n.BlobID, &n.CreatedAt, &n.UpdatedAt,
			&n.Permission, &n.OwnerEmail,
		); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

// CheckAccess resolves userID's effective permission ("owner", "write", "read") on nodeID
// by checking ownership (including ancestor folder ownership) and walking up the adjacency list for inherited shares.
func (s *Store) CheckAccess(ctx context.Context, userID, nodeID string) (string, error) {
	if _, err := s.GetNode(ctx, nodeID); err != nil {
		return "", err
	}

	const q = `
WITH RECURSIVE ancestors AS (
	SELECT id, parent_id, owner_id
	FROM nodes
	WHERE id = $1::uuid
	UNION ALL
	SELECT n.id, n.parent_id, n.owner_id
	FROM nodes n
	JOIN ancestors a ON n.id = a.parent_id
)
SELECT perm FROM (
	SELECT 'owner' AS perm, 0 AS rank
	FROM ancestors
	WHERE owner_id = $2::uuid
	UNION ALL
	SELECT s.permission AS perm, CASE WHEN s.permission = 'write' THEN 1 ELSE 2 END AS rank
	FROM shares s
	JOIN ancestors a ON s.node_id = a.id
	WHERE s.shared_with_user_id = $2::uuid
) perms
ORDER BY rank ASC
LIMIT 1
`
	var perm string
	err := s.Pool.QueryRow(ctx, q, nodeID, userID).Scan(&perm)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrForbidden
	}
	if err != nil {
		return "", mapErr(err)
	}
	return perm, nil
}

func scanNodes(rows pgx.Rows) ([]Node, error) {
	var nodes []Node
	for rows.Next() {
		var n Node
		if err := rows.Scan(
			&n.ID, &n.OwnerID, &n.ParentID, &n.Name, &n.IsFolder,
			&n.SizeBytes, &n.MimeType, &n.BlobID, &n.CreatedAt, &n.UpdatedAt,
		); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}
