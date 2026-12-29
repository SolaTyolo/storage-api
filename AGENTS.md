# AGENTS.md

Instructions for AI coding agents working in **storage-api** (obj-gateway).

## Project overview

Object-storage gateway for S3-compatible backends (RustFS / MinIO / OSS / COS). Go module: `github.com/SolaTyolo/storage-api`.

This repo is the gateway itself. Clients talk to it in one of two ways:

1. **JSON control API** (`/api/v1`, JWT) — frontend path: browser asks once for a presigned URL, then PUTs / multipart-uploads straight to storage.
2. **S3-compatible API** (gateway root, SigV4) — backend path: S3 clients use gateway-issued access keys. This path **does** proxy object bytes so clients never see upstream AK/SK.

- Metadata: `x-amz-meta-*` + `HeadObject` (no PostgreSQL / metadata DB).
- JSON API base: `/api/v1`
- Client → gateway S3 API: `/<bucket>/<key>` (path-style). Virtual-hosted style when `S3_DOMAIN` is set.
- Gateway → storage: always virtual-hosted (`{name}.{endpoint-host}/{key}`). No `addressing` field. `endpoint` must be a DNS name, not an IP.

## Setup and commands

```bash
# Docker stack (RustFS + gateway + Nginx CDN)
make docker-up

# Gateway locally
cp .env.example .env
make run

# Build / test
make build
make test
go build ./cmd/gateway
```

| Endpoint | URL |
|----------|-----|
| JSON API | http://localhost:8080/api/v1 |
| S3 API | http://localhost:8080 |
| Health | http://localhost:8080/health |
| CDN (dev) | http://localhost:8081 |
| RustFS S3 / Console | :9000 / :9001 |

## Repository layout

```
cmd/gateway/           Main binary
internal/adapter       minio-go ObjectAdapter + StreamAdapter
internal/auth          JWT + prefix checks
internal/handler       /api/v1 and S3-compatible handlers
internal/config        .env / CONFIG_FILE YAML / BUCKET_<NAME>_* / S3_* loading
docker/                           # Compose (RustFS) + Nginx + gateway Dockerfile
docs/                             # architecture, OpenAPI
```

## Architecture rules

1. **No database** — do not add Postgres or object metadata tables.
2. **JSON API never streams object bodies** — only presign / multipart control APIs. The S3-compatible API is the exception and must proxy bytes.
3. **Adapter isolation** — handlers use `adapter.ObjectAdapter` / `adapter.StreamAdapter` via registry; do not hardcode one S3 client in handlers.
4. **minio-go** — domestic clouds via S3-compatible mode; force ContentType on PresignPut.
5. **English** in code comments and docs; Chinese only in `README.zh-CN.md`.
6. **Docker** uses RustFS with `RUSTFS_SERVER_DOMAINS`. Set `endpoint` to the parent DNS host both the gateway and the browser can reach as `{bucket}.<host>` (local default `http://localhost:9000` → `http://uploads.localhost:9000`) so SigV4 Host matches the client PUT/GET.

## Code conventions

- JSON API errors: `{"error","message"}`. S3 API errors: S3 XML `<Error>`.
- JSON auth: `Authorization: Bearer` JWT (HS256, `exp` required); claims `bucket` (public YAML/env key), `allowedPrefixes` (directory boundaries), `scopes` (`read`/`write`), `role`.
- S3 auth: SigV4 (`AWS4-HMAC-SHA256`) with `S3_ACCESS_KEY` / `S3_SECRET_KEY` or YAML `s3.credentials`.
- Bucket routing uses the public key; `name` is the underlying S3/COS/RustFS bucket.
- Handlers: use the generic `handle(h, fn)` helper for JSON routes and return errors; adapters wrap storage errors with `adapter.Err*` kinds for HTTP mapping.
- New JSON routes: register under `/api/v1` in `internal/handler`. New S3 operations: `s3.go` / `s3_ops.go`.
- Minimal diffs; match existing chi patterns.

## Verification before finishing

```bash
go build ./cmd/gateway && go test ./...
```

Do not commit secrets or `bin/`.

## Do not

- Reintroduce Supabase `/storage/v1` compatibility or preview/transform pipelines unless explicitly requested
- Add a metadata database
- Proxy PUT/GET object bodies through the JSON `/api/v1` control plane
- Commit or push unless the user asks
