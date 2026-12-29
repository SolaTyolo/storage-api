# Obj-gateway architecture

## Core design principles

1. **JSON control plane does not receive file streams**: PUT / multipart binary goes from the browser directly to object storage; `/api/v1` only issues presigned URLs.
2. **S3-compatible plane proxies bytes**: AWS S3 clients talk to the gateway with SigV4. The gateway re-signs requests with upstream credentials, so clients never see storage AK/SK.
3. **No separate metadata database**: custom business metadata lives in S3 `x-amz-meta-*` headers; size / content-type / etag come from `HeadObject`.
4. **Native S3 semantics**: resource id is `bucket + key`. The public `bucket` is the YAML/env key. Gateway maps it to the underlying storage `name`.
5. **No upstream AK/SK on clients**: cloud credentials stay in the Go gateway.
6. **Multi-vendor adapter**: unified `minio-go` client; domestic clouds use S3-compatible mode.
7. **Dev / prod parity**: RustFS + Nginx (dev CDN) locally; switch bucket config to OSS/COS in production. For the JSON plane, `endpoint` is the parent S3 host for gateway calls and for **signing** browser URLs. Gateway → storage is always virtual-hosted (`{name}.{endpoint-host}/{key}`); SigV4 Host must match the client host — do not rewrite after signing. Client → gateway S3 API stays path-style unless `S3_DOMAIN` is set.

## Data flow

Frontend and backend use different paths. Browsers never receive gateway S3 access keys.

### Frontend (presign, bytes bypass the gateway)

```
Browser
    ↓① POST /api/v1/presign/put   or   /multipart/create + /presign-part(s)
       Authorization: Bearer <JWT>
Go Gateway
    ├ JWT + bucket / scope / key prefix authorization
    ├ Bucket upload policy (maxUploadBytes, allowedContentTypes)
    ├ Sign an upstream URL with storage AK/SK
    ↓② Return uploadUrl / uploadId / part URLs
Browser
    ↓③ PUT bytes straight to object storage (or upload parts in parallel)
    ↓④ POST /api/v1/multipart/complete when using multipart
Object storage → CDN (Nginx → RustFS in development)
```

The JSON plane only issues URLs and runs multipart control calls. Object bytes go browser → storage.

### Backend (S3 client through the gateway)

```
Backend S3 client (aws-sdk-go, boto3, aws-cli, …)
    ↓ SigV4 with a gateway-issued access key / secret
       PUT /uploads/demo/hello.txt
Go Gateway
    ├ Verify SigV4 against S3_ACCESS_KEY / s3.credentials
    ├ Apply bucket / prefix / scope on the credential
    ├ Re-sign with upstream AK/SK
    ├ Stream the body to object storage
    └ Return S3 XML / object bytes
```

Backends can also keep using `/api/v1` if they prefer the same presign model as the frontend.

## ObjectAdapter

```go
type ObjectAdapter interface {
	PresignPut(ctx context.Context, bucket, key, contentType string, size int64, meta map[string]string, expiry time.Duration) (string, error)
	CreateMultipart(ctx context.Context, bucket, key, contentType string, meta map[string]string) (uploadID string, err error)
	PresignUploadPart(ctx context.Context, bucket, key, uploadID string, partNumber int, expiry time.Duration) (string, error)
	CompleteMultipart(ctx context.Context, bucket, key, uploadID string, parts []CompletePart) (etag string, err error)
	AbortMultipart(ctx context.Context, bucket, key, uploadID string) error
	PresignGet(ctx context.Context, bucket, key string, expiry time.Duration) (string, error)
	HeadObject(ctx context.Context, bucket, key string) (*ObjectInfo, error)
	ListObjects(ctx context.Context, bucket, prefix, delimiter, continuationToken string, maxKeys int) (*ListResult, error)
	DeleteObject(ctx context.Context, bucket, key string) error
	CopyObject(ctx context.Context, bucket, srcKey, destKey string) error
	Ping(ctx context.Context, bucket string) error
}
```

The S3 plane uses `StreamAdapter`, which adds streamed Put/Get/List/Copy and multipart part uploads on top of `ObjectAdapter`.

Adapters wrap storage errors with `adapter.ErrNotFound`, `ErrInvalid`, `ErrAccessDenied` or `ErrPrecondition`; handlers map these to HTTP status codes without depending on a specific client library. Unclassified errors become a generic 500 (details are logged with the request id, never returned to clients).

## Security

- `JWT_SECRET` is required. Unauthenticated JSON mode needs an explicit `ALLOW_NO_JWT=true` (local dev only).
- JWTs must be HS256 and carry `exp`; `iss` / `aud` are enforced when `JWT_ISSUER` / `JWT_AUDIENCE` are set.
- Claims: `bucket`, `allowedPrefixes` (directory boundaries: `users/1` grants `users/1/...`, not `users/10/...`), `scopes` (`read` / `write`), `role` (`service_role` bypasses checks — backends only, never browsers).
- S3 credentials use the same bucket / prefix / scope rules. `S3_ACCESS_KEY` from the environment is unrestricted unless YAML scopes it.
- Keys containing `.`/`..`/empty segments, a leading `/` or control characters are rejected so CDNs and browsers cannot normalize them into another user's path.
- Presign TTL defaults to 900s and is capped by `MAX_EXPIRE_SEC` (default 86400, S3 max 604800). The same cap applies to S3 `X-Amz-Expires`.
- Optional per-bucket `maxUploadBytes` (size signed into PUT URLs; multipart objects re-checked on complete) and `allowedContentTypes`.
- CORS origins come from `CORS_ALLOWED_ORIGINS`; JSON bodies are capped by `MAX_BODY_BYTES`.
- Upstream AK/SK only in gateway config.

### Public vs private buckets

A publicly readable bucket (anonymous read policy) exposes **every** object to anyone who knows the key, so prefix and scope checks only protect writes and presigned GETs. Display URLs such as a CDN origin are configured by clients, not by this service. Keep private data in a separate bucket **without** an anonymous policy and serve it via `/presign/get` or an authenticated S3 GET. The Docker dev stack makes `uploads` public for convenience.

## Configuration sources

Gateway loads, in order: optional `.env` (`ENV_FILE` or `./.env`, existing env wins), optional YAML (`CONFIG_FILE`), then process environment overrides. Buckets come from YAML `bucket:` when that map is present, otherwise from `BUCKET_<KEY>_*`. YAML strings expand `${VAR}` and `${VAR:-default}`.

Clients, JWT `bucket` claims, S3 bucket names, and registry lookup all use the public key. `name` is only the storage bucket passed to S3.

## Operations

- `GET /health`: liveness (process up).
- `GET /ready`: readiness — checks every configured bucket is reachable (503 otherwise).
- Every JSON response carries `X-Request-Id`; S3 responses carry `X-Amz-Request-Id`. Access logs and error logs are JSON with `request_id`.
- Graceful shutdown on SIGINT/SIGTERM (20s drain); JSON requests are bounded by server read/write timeouts. S3 object transfers clear those deadlines so large uploads can finish.

## Out of scope (MVP)

- Local metadata DB, trash/versioning, media transforms, non-S3 adapters, full RBAC, multipart GC cron, bucket create/delete, object tagging, ACLs, lifecycle.
