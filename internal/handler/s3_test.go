package handler

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/SolaTyolo/storage-api/internal/adapter"
	"github.com/SolaTyolo/storage-api/internal/config"
	"github.com/minio/minio-go/v7"
)

// memObject is one stored object or part.
type memObject struct {
	data  []byte
	attrs adapter.ObjectAttrs
	etag  string
	mod   time.Time
}

type memUpload struct {
	key   string
	attrs adapter.ObjectAttrs
	parts map[int]memObject
}

// memAdapter is an in-memory StreamAdapter.
type memAdapter struct {
	fakeAdapter
	mu      sync.Mutex
	objects map[string]memObject
	uploads map[string]*memUpload
	nextID  int
}

func newMem() *memAdapter {
	return &memAdapter{fakeAdapter: *newFake(), objects: map[string]memObject{}, uploads: map[string]*memUpload{}}
}

func memETag(b []byte) string { return sha256Hex(b)[:32] }

func memErr(code string, status int) error {
	return minio.ErrorResponse{Code: code, StatusCode: status, Message: code}
}

func (a *memAdapter) PutStream(_ context.Context, key string, body io.Reader, size int64, opts adapter.PutOptions) (string, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return "", fmt.Errorf("put: %w: %w", adapter.ErrInvalid, err)
	}
	if int64(len(data)) != size {
		return "", memErr("IncompleteBody", 400)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	etag := memETag(data)
	a.objects[key] = memObject{data: data, attrs: opts.ObjectAttrs, etag: etag, mod: time.Now()}
	return etag, nil
}

func (a *memAdapter) get(key string, opts adapter.GetOptions) (memObject, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	o, ok := a.objects[key]
	if !ok {
		return o, memErr("NoSuchKey", 404)
	}
	q := quoteETag(o.etag)
	if opts.IfMatch != "" && opts.IfMatch != q {
		return o, memErr("PreconditionFailed", 412)
	}
	if opts.IfNoneMatch == q {
		return o, memErr("NotModified", 304)
	}
	return o, nil
}

func (a *memAdapter) GetStream(_ context.Context, key string, opts adapter.GetOptions) (*adapter.ObjectBody, error) {
	o, err := a.get(key, opts)
	if err != nil {
		return nil, err
	}
	data, cr := o.data, ""
	if opts.Range != "" {
		var from, to int64
		if _, err := fmt.Sscanf(opts.Range, "bytes=%d-%d", &from, &to); err != nil || from > to || to >= int64(len(data)) {
			return nil, memErr("InvalidRange", 416)
		}
		cr = fmt.Sprintf("bytes %d-%d/%d", from, to, len(data))
		data = data[from : to+1]
	}
	return &adapter.ObjectBody{
		ObjectStat:   adapter.ObjectStat{ObjectAttrs: o.attrs, Key: key, Size: int64(len(data)), ETag: o.etag, LastModified: o.mod},
		Body:         io.NopCloser(bytes.NewReader(data)),
		ContentRange: cr,
	}, nil
}

func (a *memAdapter) StatStream(ctx context.Context, key string, opts adapter.GetOptions) (*adapter.ObjectStat, error) {
	o, err := a.get(key, opts)
	if err != nil {
		return nil, err
	}
	return &adapter.ObjectStat{ObjectAttrs: o.attrs, Key: key, Size: int64(len(o.data)), ETag: o.etag, LastModified: o.mod}, nil
}

func (a *memAdapter) ListStream(_ context.Context, opts adapter.ListOptions) (*adapter.ListPage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var keys []string
	for k := range a.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	start := opts.StartAfter
	if !opts.V2 {
		start = opts.Marker
	}
	page := &adapter.ListPage{}
	seen := map[string]bool{}
	for _, k := range keys {
		if !strings.HasPrefix(k, opts.Prefix) || k <= start {
			continue
		}
		if opts.Delimiter != "" {
			if rest := k[len(opts.Prefix):]; strings.Contains(rest, opts.Delimiter) {
				cp := opts.Prefix + rest[:strings.Index(rest, opts.Delimiter)+len(opts.Delimiter)]
				if !seen[cp] {
					seen[cp] = true
					page.CommonPrefixes = append(page.CommonPrefixes, cp)
				}
				continue
			}
		}
		if len(page.Objects)+len(page.CommonPrefixes) >= opts.MaxKeys {
			page.IsTruncated = true
			break
		}
		o := a.objects[k]
		page.Objects = append(page.Objects, adapter.ObjectStat{Key: k, Size: int64(len(o.data)), ETag: o.etag, LastModified: o.mod})
	}
	if page.IsTruncated {
		last := ""
		if n := len(page.Objects); n > 0 {
			last = page.Objects[n-1].Key
		}
		if n := len(page.CommonPrefixes); n > 0 && page.CommonPrefixes[n-1] > last {
			last = page.CommonPrefixes[n-1]
		}
		page.NextContinuationToken, page.NextMarker = last, last
	}
	return page, nil
}

func (a *memAdapter) CopyStream(ctx context.Context, srcKey, destKey string, opts adapter.CopyOptions) (*adapter.ObjectStat, error) {
	src, err := a.get(srcKey, adapter.GetOptions{IfMatch: opts.IfMatch, IfNoneMatch: opts.IfNoneMatch})
	if err != nil {
		if toS3Error(err).status == 304 {
			err = memErr("PreconditionFailed", 412)
		}
		return nil, err
	}
	attrs := src.attrs
	if opts.ReplaceMetadata {
		attrs = opts.Attrs
	}
	if _, err := a.PutStream(ctx, destKey, bytes.NewReader(src.data), int64(len(src.data)), adapter.PutOptions{ObjectAttrs: attrs}); err != nil {
		return nil, err
	}
	return a.StatStream(ctx, destKey, adapter.GetOptions{})
}

func (a *memAdapter) CreateUpload(_ context.Context, key string, attrs adapter.ObjectAttrs) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.nextID++
	id := fmt.Sprintf("upload-%d", a.nextID)
	a.uploads[id] = &memUpload{key: key, attrs: attrs, parts: map[int]memObject{}}
	return id, nil
}

func (a *memAdapter) upload(key, id string) (*memUpload, error) {
	u, ok := a.uploads[id]
	if !ok || u.key != key {
		return nil, memErr("NoSuchUpload", 404)
	}
	return u, nil
}

func (a *memAdapter) PutPart(_ context.Context, key, id string, n int, body io.Reader, size int64, _ string) (string, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return "", fmt.Errorf("part: %w: %w", adapter.ErrInvalid, err)
	}
	if int64(len(data)) != size {
		return "", memErr("IncompleteBody", 400)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	u, err := a.upload(key, id)
	if err != nil {
		return "", err
	}
	etag := memETag(data)
	u.parts[n] = memObject{data: data, etag: etag, mod: time.Now()}
	return etag, nil
}

func (a *memAdapter) CopyPart(_ context.Context, srcKey, destKey, id string, n int, start, length int64) (string, error) {
	src, err := a.get(srcKey, adapter.GetOptions{})
	if err != nil {
		return "", err
	}
	data := src.data
	if length >= 0 {
		data = data[start : start+length]
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	u, err := a.upload(destKey, id)
	if err != nil {
		return "", err
	}
	etag := memETag(data)
	u.parts[n] = memObject{data: append([]byte(nil), data...), etag: etag, mod: time.Now()}
	return etag, nil
}

func (a *memAdapter) ListParts(_ context.Context, key, id string, marker, maxParts int) (*adapter.PartPage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	u, err := a.upload(key, id)
	if err != nil {
		return nil, err
	}
	var nums []int
	for n := range u.parts {
		if n > marker {
			nums = append(nums, n)
		}
	}
	sort.Ints(nums)
	page := &adapter.PartPage{}
	for _, n := range nums {
		if len(page.Parts) >= maxParts {
			page.IsTruncated = true
			page.NextMarker = page.Parts[len(page.Parts)-1].Number
			break
		}
		p := u.parts[n]
		page.Parts = append(page.Parts, adapter.Part{Number: n, ETag: p.etag, Size: int64(len(p.data)), LastModified: p.mod})
	}
	return page, nil
}

func (a *memAdapter) ListUploads(context.Context, string, string, string, string, int) (*adapter.UploadPage, error) {
	return &adapter.UploadPage{}, nil
}

func (a *memAdapter) CompleteMultipart(ctx context.Context, _, key, id string, parts []adapter.CompletePart) (string, error) {
	a.mu.Lock()
	u, err := a.upload(key, id)
	a.mu.Unlock()
	if err != nil {
		return "", fmt.Errorf("complete: %w: %w", adapter.ErrNotFound, err)
	}
	var data []byte
	for _, p := range parts {
		a.mu.Lock()
		got, ok := u.parts[p.PartNumber]
		a.mu.Unlock()
		if !ok || strings.Trim(p.ETag, `"`) != got.etag {
			return "", memErr("InvalidPart", 400)
		}
		data = append(data, got.data...)
	}
	a.mu.Lock()
	delete(a.uploads, id)
	a.mu.Unlock()
	return a.PutStream(ctx, key, bytes.NewReader(data), int64(len(data)), adapter.PutOptions{ObjectAttrs: u.attrs})
}

func (a *memAdapter) AbortMultipart(_ context.Context, _, key, id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, err := a.upload(key, id); err != nil {
		return err
	}
	delete(a.uploads, id)
	return nil
}

func (a *memAdapter) DeleteObject(_ context.Context, _, key string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.objects, key)
	return nil
}

func (a *memAdapter) Ping(context.Context, string) error { return nil }

type s3Env struct {
	srv *httptest.Server
	mem *memAdapter
}

func newS3Env(t *testing.T) *s3Env {
	t.Helper()
	mem := newMem()
	env := newEnv(t, func(c *config.Config) {
		c.S3Credentials = []config.S3Credential{
			{AccessKey: "gw", SecretKey: "gw-secret"},
			{AccessKey: "scoped", SecretKey: "scoped-secret", Bucket: "uploads", AllowedPrefixes: []string{"demo"}, Scopes: []string{"read", "write"}},
			{AccessKey: "ro", SecretKey: "ro-secret", Scopes: []string{"read"}},
		}
	})
	env.h.registry = adapter.NewRegistryFrom(map[string]adapter.ObjectAdapter{"uploads": mem})
	env.srv.Close()
	env.srv = httptest.NewServer(env.h.Router())
	t.Cleanup(env.srv.Close)
	return &s3Env{srv: env.srv, mem: mem}
}

func s3Client(t *testing.T, env *s3Env, ak, sk string, pathStyle bool) *s3.Client {
	t.Helper()
	return s3.New(s3.Options{
		Region:       "us-east-1",
		Credentials:  credentials.NewStaticCredentialsProvider(ak, sk, ""),
		BaseEndpoint: aws.String(env.srv.URL),
		UsePathStyle: pathStyle,
	})
}

func TestS3PutGetHeadDelete(t *testing.T) {
	env := newS3Env(t)
	ctx := context.Background()
	c := s3Client(t, env, "gw", "gw-secret", true)

	body := []byte("hello s3 gateway")
	put, err := c.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String("uploads"),
		Key:         aws.String("demo/hello.txt"),
		Body:        bytes.NewReader(body),
		ContentType: aws.String("text/plain"),
		Metadata:    map[string]string{"owner": "demo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToString(put.ETag) == "" {
		t.Fatal("missing etag")
	}

	head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("uploads"), Key: aws.String("demo/hello.txt")})
	if err != nil {
		t.Fatal(err)
	}
	if aws.ToInt64(head.ContentLength) != int64(len(body)) || aws.ToString(head.ContentType) != "text/plain" {
		t.Fatalf("head = %+v", head)
	}
	if head.Metadata["owner"] != "demo" {
		t.Fatalf("metadata = %v", head.Metadata)
	}

	got, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("uploads"), Key: aws.String("demo/hello.txt")})
	if err != nil {
		t.Fatal(err)
	}
	defer got.Body.Close()
	data, _ := io.ReadAll(got.Body)
	if !bytes.Equal(data, body) {
		t.Fatalf("body = %q", data)
	}

	rng, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("uploads"), Key: aws.String("demo/hello.txt"), Range: aws.String("bytes=0-4")})
	if err != nil {
		t.Fatal(err)
	}
	defer rng.Body.Close()
	part, _ := io.ReadAll(rng.Body)
	if string(part) != "hello" {
		t.Fatalf("range = %q", part)
	}

	if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("uploads"), Key: aws.String("demo/hello.txt")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("uploads"), Key: aws.String("demo/hello.txt")}); err == nil {
		t.Fatal("expected not found")
	}
}

func TestS3ListAndCopy(t *testing.T) {
	env := newS3Env(t)
	ctx := context.Background()
	c := s3Client(t, env, "gw", "gw-secret", true)
	for _, k := range []string{"a.txt", "dir/b.txt", "dir/c.txt"} {
		if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("uploads"), Key: aws.String(k), Body: strings.NewReader("x")}); err != nil {
			t.Fatal(err)
		}
	}
	ls, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("uploads"), Prefix: aws.String("dir/")})
	if err != nil {
		t.Fatal(err)
	}
	if len(ls.Contents) != 2 {
		t.Fatalf("list = %+v", ls.Contents)
	}
	root, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("uploads"), Delimiter: aws.String("/")})
	if err != nil {
		t.Fatal(err)
	}
	if len(root.Contents) != 1 || len(root.CommonPrefixes) != 1 || aws.ToString(root.CommonPrefixes[0].Prefix) != "dir/" {
		t.Fatalf("root = %+v / %+v", root.Contents, root.CommonPrefixes)
	}
	if _, err := c.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket: aws.String("uploads"), Key: aws.String("copy.txt"), CopySource: aws.String("uploads/a.txt"),
	}); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("uploads"), Key: aws.String("copy.txt")})
	if err != nil {
		t.Fatal(err)
	}
	defer got.Body.Close()
	data, _ := io.ReadAll(got.Body)
	if string(data) != "x" {
		t.Fatalf("copy = %q", data)
	}
}

func TestS3Multipart(t *testing.T) {
	env := newS3Env(t)
	ctx := context.Background()
	c := s3Client(t, env, "gw", "gw-secret", true)
	create, err := c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String("uploads"), Key: aws.String("big.bin"), ContentType: aws.String("application/octet-stream"),
	})
	if err != nil {
		t.Fatal(err)
	}
	part1 := bytes.Repeat([]byte("a"), 1024)
	part2 := bytes.Repeat([]byte("b"), 512)
	p1, err := c.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("uploads"), Key: aws.String("big.bin"), UploadId: create.UploadId, PartNumber: aws.Int32(1), Body: bytes.NewReader(part1)})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := c.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("uploads"), Key: aws.String("big.bin"), UploadId: create.UploadId, PartNumber: aws.Int32(2), Body: bytes.NewReader(part2)})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := c.ListParts(ctx, &s3.ListPartsInput{Bucket: aws.String("uploads"), Key: aws.String("big.bin"), UploadId: create.UploadId})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Parts) != 2 {
		t.Fatalf("parts = %d", len(listed.Parts))
	}
	if _, err := c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String("uploads"), Key: aws.String("big.bin"), UploadId: create.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{
			{PartNumber: aws.Int32(1), ETag: p1.ETag},
			{PartNumber: aws.Int32(2), ETag: p2.ETag},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("uploads"), Key: aws.String("big.bin")})
	if err != nil {
		t.Fatal(err)
	}
	defer got.Body.Close()
	data, _ := io.ReadAll(got.Body)
	if len(data) != len(part1)+len(part2) {
		t.Fatalf("size = %d", len(data))
	}
}

func TestS3AuthAndScopes(t *testing.T) {
	env := newS3Env(t)
	ctx := context.Background()
	bad := s3Client(t, env, "gw", "wrong", true)
	if _, err := bad.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("uploads"), Key: aws.String("x"), Body: strings.NewReader("x")}); err == nil {
		t.Fatal("expected signature mismatch")
	}

	scoped := s3Client(t, env, "scoped", "scoped-secret", true)
	if _, err := scoped.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("uploads"), Key: aws.String("demo/ok.txt"), Body: strings.NewReader("ok")}); err != nil {
		t.Fatal(err)
	}
	if _, err := scoped.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("uploads"), Key: aws.String("other/no.txt"), Body: strings.NewReader("no")}); err == nil {
		t.Fatal("expected prefix denial")
	}

	ro := s3Client(t, env, "ro", "ro-secret", true)
	if _, err := ro.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("uploads"), Key: aws.String("demo/ro.txt"), Body: strings.NewReader("x")}); err == nil {
		t.Fatal("expected write denial")
	}
}

func TestS3PresignAndListBuckets(t *testing.T) {
	env := newS3Env(t)
	ctx := context.Background()
	c := s3Client(t, env, "gw", "gw-secret", true)
	if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("uploads"), Key: aws.String("p.txt"), Body: strings.NewReader("presign")}); err != nil {
		t.Fatal(err)
	}
	ps := s3.NewPresignClient(c)
	u, err := ps.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("uploads"), Key: aws.String("p.txt")}, s3.WithPresignExpires(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.Get(u.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || string(data) != "presign" {
		t.Fatalf("presign get %d %q", res.StatusCode, data)
	}

	ls, err := c.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(ls.Buckets) != 1 || aws.ToString(ls.Buckets[0].Name) != "uploads" {
		t.Fatalf("buckets = %+v", ls.Buckets)
	}
}

func TestS3DisabledKeepsJSONAPI(t *testing.T) {
	env := newEnv(t, nil)
	req, _ := http.NewRequest(http.MethodPut, env.srv.URL+"/uploads/x", strings.NewReader("x"))
	res, err := env.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNotFound && res.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d", res.StatusCode)
	}
}

func TestS3ErrorXML(t *testing.T) {
	env := newS3Env(t)
	res, err := http.Get(env.srv.URL + "/uploads/missing")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d", res.StatusCode)
	}
	var e errorResponse
	if err := xml.NewDecoder(res.Body).Decode(&e); err != nil {
		t.Fatal(err)
	}
	if e.Code != "AccessDenied" {
		t.Fatalf("code = %s", e.Code)
	}
}
