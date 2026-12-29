# storage-api（obj-gateway）

面向 S3 兼容对象存储（RustFS / MinIO / OSS / COS）的网关。模块路径：`github.com/SolaTyolo/storage-api`。

网关提供两套入口：

- **JSON 控制面**（`/api/v1`，JWT）：给前端用。浏览器先向网关要一次预签名 URL，再直传对象存储（Put 或 Multipart）。这一层不接收文件二进制。
- **S3 兼容 API**（网关根路径，SigV4）：给后端用。分配网关自己的 access key / secret，S3 客户端打到网关。这一层会转发对象字节，上游 AK/SK 不会离开网关。

[English](./README.md)

## 特性

- S3 兼容接口：Put / Get / Head / Delete / Copy、ListObjects v1/v2、Multipart、DeleteObjects
- PutObject 预签名 + S3 Multipart（创建 / 分片 / 合并 / 终止）
- JSON API 使用 JWT；S3 API 使用 SigV4 Access Key
- 可选 bucket / key 前缀（按目录边界）隔离与 read / write 权限范围
- 按桶限制上传大小（`maxUploadBytes`）与 Content-Type（`allowedContentTypes`）
- 业务元数据写入 `x-amz-meta-*`，基础信息走 `HeadObject`（无独立元数据库）
- 开发环境：**RustFS** + Nginx CDN + 网关一键启动

## 快速开始

```bash
make docker-up
# JSON API   http://localhost:8080/api/v1
# S3 API     http://localhost:8080
# CDN        http://localhost:8081
# RustFS     http://localhost:9000（控制台 :9001）
```

健康检查：`GET http://localhost:8080/health`（存活），`GET http://localhost:8080/ready`（存储可达）

S3 客户端请使用 path-style（除非配置了 `S3_DOMAIN`）：

```bash
aws --endpoint-url http://localhost:8080 s3 cp ./hello.txt s3://uploads/demo/hello.txt
```

本地默认密钥：`S3_ACCESS_KEY=gateway`，`S3_SECRET_KEY=gateway-secret`。

## 仓库结构

```
cmd/gateway/           Go 网关入口
internal/              adapter / auth / config / HTTP handlers
docker/                Compose（RustFS）/ Dockerfile / Nginx
docs/                  架构、OpenAPI
```

## 配置

| 变量 | 说明 |
|------|------|
| `JWT_SECRET` | HS256 密钥（**必填**） |
| `ALLOW_NO_JWT` | 设为 `true` 且 `JWT_SECRET` 为空时关闭 JSON API 鉴权，**仅限本地开发** |
| `JWT_ISSUER` / `JWT_AUDIENCE` | 设置后校验 `iss` / `aud` |
| `DEFAULT_EXPIRE_SEC` / `MAX_EXPIRE_SEC` | 预签名默认有效期（900）/ 客户端可请求的上限（86400） |
| `CORS_ALLOWED_ORIGINS` | 允许的浏览器来源，逗号分隔（默认 `*`） |
| `MAX_BODY_BYTES` | JSON 请求体以及 S3 XML 控制请求上限（默认 1 MiB） |
| `S3_ACCESS_KEY` / `S3_SECRET_KEY` | S3 兼容 API 的 SigV4 密钥；两者都为空则关闭该入口 |
| `S3_DOMAIN` | 可选，启用虚拟主机风格：`<bucket>.<S3_DOMAIN>` |
| `ENV_FILE` | 可选 `.env` 路径；未设置时若存在 `./.env` 则加载。已有进程环境变量优先 |
| `CONFIG_FILE` | 可选 YAML（见 [config/buckets.yaml](config/buckets.yaml)）。`${VAR}` / `${VAR:-default}` 从环境展开 |
| `BUCKET_<KEY>_*` | YAML 未声明 `bucket` 时按桶拆分的环境变量。对外 bucket id 用 `<KEY>`（小写）。必填 `ENDPOINT` / `ACCESSKEY` / `SECRETKEY`；可选 `NAME`（底层存储桶，默认等于 key）、`USESSL`、`REGION`、`MAXUPLOADBYTES`、`ALLOWEDCONTENTTYPES`。网关到存储固定 virtual-hosted（`{NAME}.{ENDPOINT host}/{key}`），`ENDPOINT` 必须是 DNS 名。 |

加载顺序：`.env`（只补未设置的键）→ YAML（`CONFIG_FILE`）→ 进程环境变量覆盖。包装镜像可以自带 YAML，密钥仍由 Compose / `.env` 注入。

按 bucket / 前缀 / 读写范围限制的 S3 密钥只能写在 YAML 的 `s3.credentials` 里。

JWT 必须带 `exp`。浏览器只应拿到按用户前缀限定的短期 token，不要下发 `service_role`。公开访问地址（CDN 等）由调用方自己配置；本服务只签发存储 URL。私有对象放到单独的桶，通过 `/presign/get` 访问。

本地 Docker 基础镜像可通过根目录 `.env` 覆盖（见 `.env.example` 中的 `GOLANG_IMAGE` / `ALPINE_IMAGE` 等）。gateway 镜像改为手动发布：GitHub Actions → **Publish gateway image to TCR**。GitHub 不会在打 tag 时自动推送。public 镜像 `solat/obj-gateway` 发布后，再在 befship-backend 包装为 `befship/storage-api`。

## 业务集成

业务后端只需持久化 `bucket + key`。可以用：

- JSON 控制面：申请预签名 URL，字节直传对象存储
- S3 客户端：把 endpoint 指到网关，用网关发放的 Access Key 签名

更多见 [docs/architecture.md](docs/architecture.md)。
