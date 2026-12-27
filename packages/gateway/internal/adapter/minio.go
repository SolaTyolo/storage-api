package adapter

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SolaTyolo/storage-api/internal/config"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// MinioAdapter implements ObjectAdapter via minio-go (S3-compatible).
type MinioAdapter struct {
	client    *minio.Client
	core      *minio.Core
	cdnDomain string
	s3Bucket  string // underlying storage bucket (BucketConfig.Name)
}

// NewMinioAdapter builds an adapter for one bucket config.
func NewMinioAdapter(cfg config.BucketConfig) (*MinioAdapter, error) {
	lookup := bucketLookup(cfg)
	client, err := newMinioClient(cfg.Endpoint, cfg.AccessKey, cfg.SecretKey, cfg.UseSSL, cfg.Region, lookup)
	if err != nil {
		return nil, fmt.Errorf("minio client for %q: %w", cfg.PublicID(), err)
	}

	return &MinioAdapter{
		client:    client,
		core:      &minio.Core{Client: client},
		cdnDomain: strings.TrimRight(cfg.CDNDomain, "/"),
		s3Bucket:  cfg.StorageName(),
	}, nil
}

func bucketLookup(cfg config.BucketConfig) minio.BucketLookupType {
	if cfg.UseVirtualHost() {
		return minio.BucketLookupDNS
	}
	if strings.EqualFold(strings.TrimSpace(cfg.Addressing), "path") {
		return minio.BucketLookupPath
	}
	return minio.BucketLookupAuto
}

func newMinioClient(rawEndpoint, accessKey, secretKey string, secure bool, region string, lookup minio.BucketLookupType) (*minio.Client, error) {
	endpoint := strings.TrimPrefix(strings.TrimPrefix(rawEndpoint, "https://"), "http://")
	endpoint = strings.TrimSuffix(endpoint, "/")
	return minio.New(endpoint, &minio.Options{
		Creds:        credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure:       secure,
		Region:       region,
		BucketLookup: lookup,
	})
}

// wrapErr annotates storage errors with an adapter error kind.
func wrapErr(op string, err error) error {
	var kind error
	var er minio.ErrorResponse
	if errors.As(err, &er) {
		switch er.Code {
		case "NoSuchKey", "NoSuchUpload", "NoSuchBucket":
			kind = ErrNotFound
		case "AccessDenied", "InvalidAccessKeyId", "SignatureDoesNotMatch":
			kind = ErrAccessDenied
		case "InvalidPart", "InvalidPartOrder", "EntityTooSmall", "EntityTooLarge",
			"InvalidArgument", "InvalidRequest", "KeyTooLongError", "MalformedXML", "InvalidObjectName":
			kind = ErrInvalid
		case "PreconditionFailed":
			kind = ErrPrecondition
		default:
			if er.StatusCode == http.StatusNotFound {
				kind = ErrNotFound
			} else if msg := strings.ToLower(er.Message); strings.Contains(msg, "virtual-styled") ||
				strings.Contains(msg, "virtual hosted") {
				kind = ErrInvalid
			}
		}
	}
	if kind != nil {
		return fmt.Errorf("%s: %w: %w", op, kind, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

func (a *MinioAdapter) PresignPut(ctx context.Context, bucket, key, contentType string, size int64, meta map[string]string, expiry time.Duration) (string, error) {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	headers := http.Header{}
	headers.Set("Content-Type", contentType)
	if size >= 0 {
		headers.Set("Content-Length", strconv.FormatInt(size, 10))
	}
	for k, v := range normalizeMeta(meta) {
		headers.Set("x-amz-meta-"+k, v)
	}
	u, err := a.client.PresignHeader(ctx, http.MethodPut, a.s3Bucket, key, expiry, nil, headers)
	if err != nil {
		return "", wrapErr("presign put", err)
	}
	return u.String(), nil
}

func (a *MinioAdapter) CreateMultipart(ctx context.Context, bucket, key, contentType string, meta map[string]string) (string, error) {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	uploadID, err := a.core.NewMultipartUpload(ctx, a.s3Bucket, key, minio.PutObjectOptions{
		ContentType:  contentType,
		UserMetadata: normalizeMeta(meta),
	})
	if err != nil {
		return "", wrapErr("create multipart", err)
	}
	return uploadID, nil
}

func (a *MinioAdapter) PresignUploadPart(ctx context.Context, bucket, key, uploadID string, partNumber int, expiry time.Duration) (string, error) {
	u, err := a.client.Presign(ctx, http.MethodPut, a.s3Bucket, key, expiry, url.Values{
		"uploadId":   []string{uploadID},
		"partNumber": []string{strconv.Itoa(partNumber)},
	})
	if err != nil {
		return "", wrapErr("presign upload part", err)
	}
	return u.String(), nil
}

func (a *MinioAdapter) CompleteMultipart(ctx context.Context, bucket, key, uploadID string, parts []CompletePart) (string, error) {
	complete := make([]minio.CompletePart, 0, len(parts))
	for _, p := range parts {
		complete = append(complete, minio.CompletePart{
			PartNumber: p.PartNumber,
			ETag:       strings.Trim(p.ETag, `"`),
		})
	}
	info, err := a.core.CompleteMultipartUpload(ctx, a.s3Bucket, key, uploadID, complete, minio.PutObjectOptions{})
	if err != nil {
		return "", wrapErr("complete multipart", err)
	}
	return strings.Trim(info.ETag, `"`), nil
}

func (a *MinioAdapter) AbortMultipart(ctx context.Context, bucket, key, uploadID string) error {
	if err := a.core.AbortMultipartUpload(ctx, a.s3Bucket, key, uploadID); err != nil {
		return wrapErr("abort multipart", err)
	}
	return nil
}

func (a *MinioAdapter) PresignGet(ctx context.Context, bucket, key string, expiry time.Duration) (string, error) {
	u, err := a.client.PresignedGetObject(ctx, a.s3Bucket, key, expiry, nil)
	if err != nil {
		return "", wrapErr("presign get", err)
	}
	return u.String(), nil
}

func (a *MinioAdapter) HeadObject(ctx context.Context, bucket, key string) (*ObjectInfo, error) {
	info, err := a.client.StatObject(ctx, a.s3Bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return nil, wrapErr("head object", err)
	}
	meta := make(map[string]string, len(info.UserMetadata))
	for k, v := range info.UserMetadata {
		meta[strings.ToLower(k)] = v
	}
	return &ObjectInfo{
		Size:        info.Size,
		ContentType: info.ContentType,
		ETag:        strings.Trim(info.ETag, `"`),
		Meta:        meta,
	}, nil
}

func (a *MinioAdapter) ListObjects(ctx context.Context, bucket, prefix, delimiter, continuationToken string, maxKeys int) (*ListResult, error) {
	// minio.Core.ListObjectsV2 takes no context; honor cancellation before the call.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if maxKeys <= 0 {
		maxKeys = 1000
	}
	res, err := a.core.ListObjectsV2(a.s3Bucket, prefix, "", continuationToken, delimiter, maxKeys)
	if err != nil {
		return nil, wrapErr("list objects", err)
	}
	out := &ListResult{
		IsTruncated:           res.IsTruncated,
		NextContinuationToken: res.NextContinuationToken,
	}
	for _, p := range res.CommonPrefixes {
		if p.Prefix == "" || p.Prefix == prefix {
			continue
		}
		out.Entries = append(out.Entries, ListEntry{Key: p.Prefix, IsDir: true})
	}
	for _, obj := range res.Contents {
		if obj.Key == "" || obj.Key == prefix || strings.HasSuffix(obj.Key, "/") {
			continue
		}
		out.Entries = append(out.Entries, ListEntry{
			Key:          obj.Key,
			Size:         obj.Size,
			ETag:         strings.Trim(obj.ETag, `"`),
			LastModified: obj.LastModified,
		})
	}
	return out, nil
}

func (a *MinioAdapter) DeleteObject(ctx context.Context, bucket, key string) error {
	if err := a.client.RemoveObject(ctx, a.s3Bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return wrapErr("delete object", err)
	}
	return nil
}

func (a *MinioAdapter) CopyObject(ctx context.Context, bucket, srcKey, destKey string) error {
	src := minio.CopySrcOptions{Bucket: a.s3Bucket, Object: srcKey}
	dst := minio.CopyDestOptions{Bucket: a.s3Bucket, Object: destKey}
	if _, err := a.client.CopyObject(ctx, dst, src); err != nil {
		return wrapErr("copy object", err)
	}
	return nil
}

func (a *MinioAdapter) Ping(ctx context.Context, bucket string) error {
	ok, err := a.client.BucketExists(ctx, a.s3Bucket)
	if err != nil {
		return wrapErr("bucket exists", err)
	}
	if !ok {
		return fmt.Errorf("bucket %q: %w", a.s3Bucket, ErrNotFound)
	}
	return nil
}

// CDNURL returns the public CDN URL for key; bucket is implied by the per-bucket cdnDomain.
func (a *MinioAdapter) CDNURL(_, key string) string {
	if a.cdnDomain == "" {
		return ""
	}
	segments := strings.Split(strings.TrimPrefix(key, "/"), "/")
	for i, s := range segments {
		segments[i] = url.PathEscape(s)
	}
	return a.cdnDomain + "/" + strings.Join(segments, "/")
}

func normalizeMeta(meta map[string]string) map[string]string {
	if len(meta) == 0 {
		return nil
	}
	out := make(map[string]string, len(meta))
	for k, v := range meta {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		k = strings.TrimPrefix(strings.ToLower(k), "x-amz-meta-")
		out[k] = v
	}
	return out
}
