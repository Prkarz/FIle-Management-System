# GoDrive

A minimal Google Drive clone built in Go using only the standard library (`net/http` with Go 1.24+ method routing, `os.Root`, `html/template`, `//go:embed`), `pgxpool`, `golang-jwt/jwt/v5`, and `bcrypt`, with an HTMX + Pico.css frontend.

## Features

- **Auth**: Email/password registration and login (`bcrypt`), stateless HS256 JWT stored in `HttpOnly` cookies.
- **Metadata**: PostgreSQL adjacency-list `nodes` table (`parent_id` self-reference), `users`, and `shares` with recursive CTEs for breadcrumbs, inherited folder permissions, cycle-free moves, and subtree blob cleanup.
- **Blob Storage**: Flat UUID blobs stored on local disk inside an `os.Root` directory handle (`internal/storage/local.go`).
- **Streaming**: Multipart uploads streamed directly to disk via `r.MultipartReader()` + `io.Copy`; downloads streamed via `http.ServeContent` (with `Range` and `Content-Disposition` support).
- **Frontend**: Server-rendered `html/template` embedded via `//go:embed`, HTMX partial swaps for navigation/CRUD/sharing, and Pico.css styling.
- **Health Check**: `GET /healthz` checks PostgreSQL connectivity for Kubernetes probes.

## Environment Variables

- `DATABASE_URL` — PostgreSQL DSN (default: `postgres://postgres:postgres@localhost:5432/gdrive?sslmode=disable`)
- `JWT_SECRET` — Secret key for signing JWTs (required in production; generates an ephemeral key if unset)
- `STORAGE_DIR` — Local directory for flat UUID blobs (default: `./data/blobs`)
- `ADDR` — Listen address (default: `:$PORT`, or `:8080` if `PORT` is unset)
- `SECURE_COOKIE` — Set `true` behind HTTPS (default: `false`)

## Running Locally

```powershell
go run ./cmd/server
```

## Deploying with GitHub Actions + Kubernetes

1. **Push to GitHub (`main`)**:
   [`.github/workflows/ci-cd.yml`](.github/workflows/ci-cd.yml) runs `go vet`, `go test -race`, and `go build`, then builds and pushes `ghcr.io/prkarz/file-management-system:latest` via `GITHUB_TOKEN`.
2. **Update domain**:
   - Set your domain in `k8s/ingress.yaml` (replace `drive.example.com`).
   - Because the repository/image is private, either make the GHCR package public or create a pull secret and uncomment `imagePullSecrets` in `k8s/deployment.yaml`:
     ```bash
     kubectl -n gdrive create secret docker-registry ghcr-pull \
       --docker-server=ghcr.io \
       --docker-username=Prkarz \
       --docker-password=YOUR_GITHUB_PAT_WITH_READ_PACKAGES
     ```
3. **Create namespace & secrets**:
   ```bash
   kubectl apply -f k8s/namespace.yaml
   # Optional in-cluster PostgreSQL (skip if using Supabase / external DB):
   # kubectl -n gdrive create secret generic postgres-auth --from-literal=POSTGRES_PASSWORD='strong-db-password'
   # kubectl apply -f k8s/postgres.yaml

   kubectl -n gdrive create secret generic gdrive-secrets \
     --from-literal=DATABASE_URL='postgres://user:pass@host:5432/gdrive?sslmode=require' \
     --from-literal=JWT_SECRET="$(openssl rand -hex 32)"
   ```
4. **Deploy**:
   ```bash
   kubectl apply -k k8s/
   ```
   If your GHCR package is private, add an `imagePullSecrets` entry in `k8s/deployment.yaml` (or make the GHCR package public).
