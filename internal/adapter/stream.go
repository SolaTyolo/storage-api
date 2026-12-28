package adapter

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
)

// ObjectAttrs are the headers stored alongside an object.
type ObjectAttrs struct {
	ContentType        string
	ContentEncoding    string
	ContentDisposition string
	ContentLanguage    string
	CacheControl       string
	Expires            time.Time
	StorageClass       string
	// Meta holds x-amz-meta-* values keyed without the prefix.
	Meta map[string]string
}

// ObjectStat is full object metadata for the S3-compatible API.
type ObjectStat struct {
	ObjectAttrs
	Key          string
	Size         int64
	ETag         string
	LastModified time.Time
}

// PutOptions controls a streamed upload.
type PutOptions struct {
	ObjectAttrs
	ContentMD5  string
	IfMatch     string
	IfNoneMatch string
}

// GetOptions are conditional and range headers forwarded on reads.
type GetOptions struct {
	Range             string
	IfMatch           string
	IfNoneMatch       string
	IfModifiedSince   string
	IfUnmodifiedSince string
}

// ObjectBody is an open object stream.
type ObjectBody struct {
	ObjectStat
	Body         io.ReadCloser
	ContentRange string
}

// ListOptions select a page of objects.
type ListOptions struct {
	V2                bool
	Prefix            string
	Delimiter         string
	StartAfter        string
	ContinuationToken string
	Marker            string
	MaxKeys           int
}

// ListPage is a page of objects in S3 semantics.
type ListPage struct {
	Objects               []ObjectStat
	CommonPrefixes        []string
	IsTruncated           bool
	NextContinuationToken string
	NextMarker            string
}

// CopyOptions controls a server-side copy within one bucket.
type CopyOptions struct {
	ReplaceMetadata bool
	Attrs           ObjectAttrs
	IfMatch         string
	IfNoneMatch     string
	IfModifiedSince time.Time
	IfUnmodified    time.Time
}

// Part is one uploaded multipart part.
type Part struct {
	Number       int
	ETag         string
	Size         int64
	LastModified time.Time
}

// PartPage is a page of uploaded parts.
type PartPage struct {
	Parts       []Part
	IsTruncated bool
	NextMarker  int
}

// Upload is an in-progress multipart upload.
type Upload struct {
	Key       string
	UploadID  string
	Initiated time.Time
}

// UploadPage is a page of in-progress multipart uploads.
type UploadPage struct {
	Uploads            []Upload
	CommonPrefixes     []string
	IsTruncated        bool
	NextKeyMarker      string
	NextUploadIDMarker string
}

// StreamAdapter adds byte-streaming operations used by the S3-compatible API.
type StreamAdapter interface {
	ObjectAdapter
	PutStream(ctx context.Context, key string, body io.Reader, size int64, opts PutOptions) (etag string, err error)
	GetStream(ctx context.Context, key string, opts GetOptions) (*ObjectBody, error)
	StatStream(ctx context.Context, key string, opts GetOptions) (*ObjectStat, error)
	ListStream(ctx context.Context, opts ListOptions) (*ListPage, error)
	CopyStream(ctx context.Context, srcKey, destKey string, opts CopyOptions) (*ObjectStat, error)
	CreateUpload(ctx context.Context, key string, attrs ObjectAttrs) (uploadID string, err error)
	PutPart(ctx context.Context, key, uploadID string, number int, body io.Reader, size int64, contentMD5 string) (etag string, err error)
	// CopyPart copies a source range into a part; length < 0 copies the whole object.
	CopyPart(ctx context.Context, srcKey, destKey, uploadID string, number int, start, length int64) (etag string, err error)
	ListParts(ctx context.Context, key, uploadID string, marker, maxParts int) (*PartPage, error)
	ListUploads(ctx context.Context, prefix, delimiter, keyMarker, uploadIDMarker string, maxUploads int) (*UploadPage, error)
}

// StorageError returns the upstream S3 error code and HTTP status, if any.
func StorageError(err error) (code string, status int) {
	var er minio.ErrorResponse
	if errors.As(err, &er) {
		return er.Code, er.StatusCode
	}
	return "", 0
}

func prefixedMeta(meta map[string]string) map[string]string {
	if len(meta) == 0 {
		return nil
	}
	out := make(map[string]string, len(meta))
	for k, v := range meta {
		out["x-amz-meta-"+k] = v
	}
	return out
}

func putOptions(a ObjectAttrs) minio.PutObjectOptions {
	return minio.PutObjectOptions{
		ContentType:        a.ContentType,
		ContentEncoding:    a.ContentEncoding,
		ContentDisposition: a.ContentDisposition,
		ContentLanguage:    a.ContentLanguage,
		CacheControl:       a.CacheControl,
		Expires:            a.Expires,
		StorageClass:       a.StorageClass,
		UserMetadata:       prefixedMeta(a.Meta),
	}
}

func getOptions(o GetOptions) minio.GetObjectOptions {
	var g minio.GetObjectOptions
	for k, v := range map[string]string{
		"Range":               o.Range,
		"If-Match":            o.IfMatch,
		"If-None-Match":       o.IfNoneMatch,
		"If-Modified-Since":   o.IfModifiedSince,
		"If-Unmodified-Since": o.IfUnmodifiedSince,
	} {
		if v != "" {
			g.Set(k, v)
		}
	}
	return g
}

func objectStat(info minio.ObjectInfo) ObjectStat {
	s := ObjectStat{
		ObjectAttrs: ObjectAttrs{
			ContentType:        info.ContentType,
			ContentEncoding:    info.Metadata.Get("Content-Encoding"),
			ContentDisposition: info.Metadata.Get("Content-Disposition"),
			ContentLanguage:    info.Metadata.Get("Content-Language"),
			CacheControl:       info.Metadata.Get("Cache-Control"),
			Expires:            info.Expires,
			StorageClass:       info.StorageClass,
		},
		Key:          info.Key,
		Size:         info.Size,
		ETag:         strings.Trim(info.ETag, `"`),
		LastModified: info.LastModified,
	}
	if s.StorageClass == "" {
		s.StorageClass = info.Metadata.Get("X-Amz-Storage-Class")
	}
	if len(info.UserMetadata) > 0 {
		s.Meta = make(map[string]string, len(info.UserMetadata))
		for k, v := range info.UserMetadata {
			s.Meta[strings.ToLower(k)] = v
		}
	}
	return s
}

func (a *MinioAdapter) PutStream(ctx context.Context, key string, body io.Reader, size int64, opts PutOptions) (string, error) {
	po := putOptions(opts.ObjectAttrs)
	if opts.IfMatch != "" {
		po.SetMatchETag(strings.Trim(opts.IfMatch, `"`))
	}
	if opts.IfNoneMatch != "" {
		po.SetMatchETagExcept(strings.Trim(opts.IfNoneMatch, `"`))
	}
	info, err := a.core.PutObject(ctx, a.s3Bucket, key, body, size, opts.ContentMD5, "", po)
	if err != nil {
		return "", wrapErr("put object", err)
	}
	return strings.Trim(info.ETag, `"`), nil
}

func (a *MinioAdapter) GetStream(ctx context.Context, key string, opts GetOptions) (*ObjectBody, error) {
	body, info, hdr, err := a.core.GetObject(ctx, a.s3Bucket, key, getOptions(opts))
	if err != nil {
		return nil, wrapErr("get object", err)
	}
	return &ObjectBody{ObjectStat: objectStat(info), Body: body, ContentRange: hdr.Get("Content-Range")}, nil
}

func (a *MinioAdapter) StatStream(ctx context.Context, key string, opts GetOptions) (*ObjectStat, error) {
	opts.Range = ""
	info, err := a.client.StatObject(ctx, a.s3Bucket, key, getOptions(opts))
	if err != nil {
		return nil, wrapErr("head object", err)
	}
	s := objectStat(info)
	return &s, nil
}

func (a *MinioAdapter) ListStream(ctx context.Context, opts ListOptions) (*ListPage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	page := &ListPage{}
	var contents []minio.ObjectInfo
	var prefixes []minio.CommonPrefix
	if opts.V2 {
		res, err := a.core.ListObjectsV2(a.s3Bucket, opts.Prefix, opts.StartAfter, opts.ContinuationToken, opts.Delimiter, opts.MaxKeys)
		if err != nil {
			return nil, wrapErr("list objects", err)
		}
		contents, prefixes = res.Contents, res.CommonPrefixes
		page.IsTruncated, page.NextContinuationToken = res.IsTruncated, res.NextContinuationToken
	} else {
		res, err := a.core.ListObjects(a.s3Bucket, opts.Prefix, opts.Marker, opts.Delimiter, opts.MaxKeys)
		if err != nil {
			return nil, wrapErr("list objects", err)
		}
		contents, prefixes = res.Contents, res.CommonPrefixes
		page.IsTruncated, page.NextMarker = res.IsTruncated, res.NextMarker
	}
	for _, o := range contents {
		page.Objects = append(page.Objects, objectStat(o))
	}
	for _, p := range prefixes {
		page.CommonPrefixes = append(page.CommonPrefixes, p.Prefix)
	}
	return page, nil
}

func (a *MinioAdapter) CopyStream(ctx context.Context, srcKey, destKey string, opts CopyOptions) (*ObjectStat, error) {
	headers := map[string]string{}
	set := func(k, v string) {
		if v != "" {
			headers[k] = v
		}
	}
	set("x-amz-copy-source-if-match", opts.IfMatch)
	set("x-amz-copy-source-if-none-match", opts.IfNoneMatch)
	if !opts.IfModifiedSince.IsZero() {
		set("x-amz-copy-source-if-modified-since", opts.IfModifiedSince.UTC().Format(http.TimeFormat))
	}
	if !opts.IfUnmodified.IsZero() {
		set("x-amz-copy-source-if-unmodified-since", opts.IfUnmodified.UTC().Format(http.TimeFormat))
	}
	set("x-amz-storage-class", opts.Attrs.StorageClass)
	if opts.ReplaceMetadata {
		for k, v := range putOptions(opts.Attrs).Header() {
			headers[k] = v[0]
		}
		headers["x-amz-metadata-directive"] = "REPLACE"
	}
	info, err := a.core.CopyObject(ctx, a.s3Bucket, srcKey, a.s3Bucket, destKey, headers, minio.CopySrcOptions{}, minio.PutObjectOptions{})
	if err != nil {
		return nil, wrapErr("copy object", err)
	}
	s := objectStat(info)
	return &s, nil
}

func (a *MinioAdapter) CreateUpload(ctx context.Context, key string, attrs ObjectAttrs) (string, error) {
	id, err := a.core.NewMultipartUpload(ctx, a.s3Bucket, key, putOptions(attrs))
	if err != nil {
		return "", wrapErr("create multipart", err)
	}
	return id, nil
}

func (a *MinioAdapter) PutPart(ctx context.Context, key, uploadID string, number int, body io.Reader, size int64, contentMD5 string) (string, error) {
	p, err := a.core.PutObjectPart(ctx, a.s3Bucket, key, uploadID, number, body, size, minio.PutObjectPartOptions{Md5Base64: contentMD5})
	if err != nil {
		return "", wrapErr("upload part", err)
	}
	return strings.Trim(p.ETag, `"`), nil
}

func (a *MinioAdapter) CopyPart(ctx context.Context, srcKey, destKey, uploadID string, number int, start, length int64) (string, error) {
	p, err := a.core.CopyObjectPart(ctx, a.s3Bucket, srcKey, a.s3Bucket, destKey, uploadID, number, start, length, nil)
	if err != nil {
		return "", wrapErr("copy part", err)
	}
	return strings.Trim(p.ETag, `"`), nil
}

func (a *MinioAdapter) ListParts(ctx context.Context, key, uploadID string, marker, maxParts int) (*PartPage, error) {
	res, err := a.core.ListObjectParts(ctx, a.s3Bucket, key, uploadID, marker, maxParts)
	if err != nil {
		return nil, wrapErr("list parts", err)
	}
	page := &PartPage{IsTruncated: res.IsTruncated, NextMarker: res.NextPartNumberMarker}
	for _, p := range res.ObjectParts {
		page.Parts = append(page.Parts, Part{Number: p.PartNumber, ETag: strings.Trim(p.ETag, `"`), Size: p.Size, LastModified: p.LastModified})
	}
	return page, nil
}

func (a *MinioAdapter) ListUploads(ctx context.Context, prefix, delimiter, keyMarker, uploadIDMarker string, maxUploads int) (*UploadPage, error) {
	res, err := a.core.ListMultipartUploads(ctx, a.s3Bucket, prefix, keyMarker, uploadIDMarker, delimiter, maxUploads)
	if err != nil {
		return nil, wrapErr("list multipart uploads", err)
	}
	page := &UploadPage{IsTruncated: res.IsTruncated, NextKeyMarker: res.NextKeyMarker, NextUploadIDMarker: res.NextUploadIDMarker}
	for _, u := range res.Uploads {
		page.Uploads = append(page.Uploads, Upload{Key: u.Key, UploadID: u.UploadID, Initiated: u.Initiated})
	}
	for _, p := range res.CommonPrefixes {
		page.CommonPrefixes = append(page.CommonPrefixes, p.Prefix)
	}
	return page, nil
}
