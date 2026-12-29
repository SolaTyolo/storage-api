# storage-api (obj-gateway)

Object-storage gateway for S3-compatible backends (RustFS / MinIO / OSS / COS). Go module path: `github.com/SolaTyolo/storage-api`.

The gateway exposes two client surfaces:

- **JSON control API** (`/api/v1`, JWT) — for browsers. The frontend asks the gateway once for a presigned URL, then PUTs (or multipart-uploads) straight to object storage. The JSON plane never receives file bytes.
- **S3-compatible API** (gateway root, SigV4) — for backends. Allocate a gateway access key / secret and point an S3 client at the gateway. This plane proxies object bytes so upstream AK/SK never leave the process.

[中文文档](./README.zh-CN.md)

## Features

- S3-compatible endpoint: Put / Get / Head / Delete / Copy, ListObjects v1/v2, multipart, DeleteObjects
- Presigned PutObject + S3 multipart (create / part / complete / abort) on `/api/v1`
- JWT auth for the JSON API; SigV4 access keys for the S3 API
- Optional bucket / key-prefix isolation and read/write scopes
- Per-bucket upload limits (`maxUploadBytes`, `allowedContentTypes`)
- Metadata via `x-amz-meta-*` + `HeadObject` (no metadata DB)
- Dev stack: **RustFS** + Nginx CDN + gateway

## Quick start

```bash
# Full local stack (RustFS + gateway + CDN)
make docker-up
# JSON API   http://localhost:8080/api/v1
# S3 API     http://localhost:8080
# CDN        http://localhost:8081
# RustFS     http://localhost:9000  (console :9001, rustfsadmin/rustfsadmin)
```

Health: `GET http://localhost:8080/health` (liveness), `GET http://localhost:8080/ready` (storage reachable)

### S3 client

Use path-style addressing unless `S3_DOMAIN` is set:

```bash
export AWS_ACCESS_KEY_ID=gateway
export AWS_SECRET_ACCESS_KEY=gateway-secret
export AWS_DEFAULT_REGION=us-east-1
aws --endpoint-url http://localhost:8080 s3 cp ./hello.txt s3://uploads/demo/hello.txt
aws --endpoint-url http://localhost:8080 s3 ls s3://uploads/demo/
```

```go
client := s3.New(s3.Options{
    Region:       "us-east-1",
    Credentials:  credentials.NewStaticCredentialsProvider("gateway", "gateway-secret", ""),
    BaseEndpoint: aws.String("http://localhost:8080"),
    UsePathStyle: true,
})
```

## Repository layout

```
cmd/gateway/           Go gateway binary
internal/              adapter, auth, config, HTTP handlers
docker/                Compose (RustFS), Dockerfiles, Nginx CDN
docs/                  architecture, OpenAPI
```

## JSON HTTP API

All under `/api/v1` with `Authorization: Bearer <jwt>`:

| Method | Path | Purpose |
|--------|------|---------|
| POST | `/presign/put` | Presigned upload URL |
| POST | `/multipart/create` | Start multipart |
| POST | `/multipart/presign-part` | Presigned part URL |
| POST | `/multipart/presign-parts` | Batch of presigned part URLs (≤1000) |
| POST | `/multipart/complete` | Complete multipart |
| POST | `/multipart/abort` | Abort multipart |
| POST | `/presign/get` | Presigned download URL |
| POST | `/object/head` | Object metadata |
| POST | `/object/list` | List objects / folders |
| POST | `/object/delete` | Delete object |
| POST | `/object/copy` | Server-side copy |

Read-only calls also use `POST` + JSON so keys and tokens stay out of URLs and access logs. See [docs/api-spec.yaml](docs/api-spec.yaml).

## Configuration

| Variable | Description |
|----------|-------------|
| `LISTEN_ADDR` | Default `:8080` |
| `JWT_SECRET` | HS256 secret (**required**) |
| `ALLOW_NO_JWT` | `true` + empty `JWT_SECRET` = open JSON API, **local dev only** |
| `JWT_ISSUER` / `JWT_AUDIENCE` | Enforce `iss` / `aud` when set |
| `DEFAULT_EXPIRE_SEC` | Presign TTL (default 900) |
| `MAX_EXPIRE_SEC` | Upper bound for client `expireSec` and S3 `X-Amz-Expires` (default 86400, max 604800) |
| `CORS_ALLOWED_ORIGINS` | Comma-separated origins (default `*`) |
| `MAX_BODY_BYTES` | Max JSON body and S3 XML control bodies (default 1 MiB) |
| `S3_ACCESS_KEY` / `S3_SECRET_KEY` | SigV4 credentials for the S3-compatible API; both empty disables it |
| `S3_DOMAIN` | Optional hostname for virtual-hosted-style URLs (`<bucket>.<S3_DOMAIN>`) |
| `ENV_FILE` | Optional `.env` path. If unset, `./.env` is loaded when present. Existing process env wins |
| `CONFIG_FILE` | Optional YAML path ([config/buckets.yaml](config/buckets.yaml)). `${VAR}` / `${VAR:-default}` expand from the environment |
| `BUCKET_<KEY>_*` | Per-bucket env when YAML has no `bucket` map. Clients use `<KEY>` (lowercased) as the public bucket id. `ENDPOINT`, `ACCESSKEY`, `SECRETKEY` required; optional `NAME` (storage bucket, default = key), `USESSL`, `REGION`, `MAXUPLOADBYTES`, `ALLOWEDCONTENTTYPES`. Gateway → storage is always virtual-hosted (`{NAME}.{ENDPOINT host}/{key}`); `ENDPOINT` must be a DNS name. |

Load order: `.env` (fills unset keys) → YAML (`CONFIG_FILE`) → process environment overrides. Wrapped images can bake their own YAML and still inject secrets from Compose / `.env`.

Scoped S3 credentials (bucket / prefixes / scopes) are YAML-only; see `s3.credentials` in [config/buckets.yaml](config/buckets.yaml).

Public display URLs (CDN or otherwise) are a client concern; this service only signs storage URLs. Keep private objects in a separate bucket and serve them via `/presign/get` (see [docs/architecture.md](docs/architecture.md#public-vs-private-buckets)).

## Gateway image (Tencent TCR)

Image publish is manual: GitHub Actions → **Publish gateway image to TCR**. GitHub does not auto-release on tag. After the public `solat/obj-gateway` image is pushed, wrap it as `befship/storage-api` from befship-backend.

Repo secrets: `TCR_USERNAME`, `TCR_PASSWORD`. Optional vars: `TCR_REGISTRY` (default `ccr.ccs.tencentyun.com`), `TCR_NAMESPACE` (default `solat`), `TCR_IMAGE_NAME` (default `obj-gateway`).

Docker base images for local compose are overridable via `.env` (`GOLANG_IMAGE`, `ALPINE_IMAGE`, `NGINX_IMAGE`, …); see `.env.example`.

## Verify

```bash
make test
make build
```

## Docs

- [docs/architecture.md](docs/architecture.md)
- [docs/api-spec.yaml](docs/api-spec.yaml)
- [AGENTS.md](AGENTS.md)

## License

MIT
