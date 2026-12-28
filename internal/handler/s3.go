package handler

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/SolaTyolo/storage-api/internal/adapter"
	"github.com/SolaTyolo/storage-api/internal/auth"
)

const (
	s3Namespace   = "http://s3.amazonaws.com/doc/2006-03-01/"
	s3TimeFormat  = "2006-01-02T15:04:05.000Z"
	maxSinglePut  = 5 << 30
	s3OwnerID     = "obj-gateway"
	s3StorageStd  = "STANDARD"
	s3MetaPrefix  = "x-amz-meta-"
	s3CopySource  = "X-Amz-Copy-Source"
	s3ContentType = "application/octet-stream"
)

// s3Server serves the S3-compatible API on the gateway root.
type s3Server struct {
	h       *Handler
	creds   map[string]s3Credential
	domain  string
	started time.Time
}

func newS3Server(h *Handler) *s3Server {
	s := &s3Server{h: h, creds: map[string]s3Credential{}, domain: h.cfg.S3Domain, started: time.Now().UTC()}
	for _, c := range h.cfg.S3Credentials {
		s.creds[c.AccessKey] = s3Credential{secret: c.SecretKey, claims: &auth.Claims{
			Bucket:          c.Bucket,
			AllowedPrefixes: c.AllowedPrefixes,
			Scopes:          c.Scopes,
		}}
	}
	return s
}

// hostBucket returns the bucket named by a virtual-hosted-style Host header.
func (s *s3Server) hostBucket(r *http.Request) string {
	if s.domain == "" {
		return ""
	}
	host := strings.ToLower(r.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if b, ok := strings.CutSuffix(host, "."+s.domain); ok {
		return b
	}
	return ""
}

// matches decides whether a request belongs to the S3 API.
func (s *s3Server) matches(r *http.Request) bool {
	if s.hostBucket(r) != "" || isSigV4Request(r) {
		return true
	}
	p := r.URL.Path
	return p != "/health" && p != "/ready" && p != "/api/v1" && !strings.HasPrefix(p, "/api/v1/")
}

type s3Request struct {
	w      http.ResponseWriter
	r      *http.Request
	auth   *s3Auth
	query  url.Values
	bucket string
	key    string
}

func (q *s3Request) ctx() context.Context { return q.r.Context() }

func (s *s3Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Object transfers may outlast the server-wide read/write timeouts.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	if id := middleware.GetReqID(r.Context()); id != "" {
		w.Header().Set("X-Amz-Request-Id", id)
	}
	if err := s.serve(w, r); err != nil {
		s.writeError(w, r, err)
	}
}

func (s *s3Server) serve(w http.ResponseWriter, r *http.Request) error {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return s3Err(http.StatusBadRequest, "InvalidArgument", "Malformed query string.")
	}
	a, err := s.authenticate(r, query)
	if err != nil {
		return err
	}
	if a.presigned {
		for k, v := range query {
			lk := strings.ToLower(k)
			if (strings.HasPrefix(lk, s3MetaPrefix) || lk == "content-type") && r.Header.Get(k) == "" && len(v) > 0 {
				r.Header.Set(k, v[0])
			}
		}
	}
	q := &s3Request{w: w, r: r, auth: a, query: query}
	path := strings.TrimPrefix(r.URL.Path, "/")
	if b := s.hostBucket(r); b != "" {
		q.bucket, q.key = b, path
	} else {
		q.bucket, q.key, _ = strings.Cut(path, "/")
	}
	switch {
	case q.bucket == "":
		return s.service(q)
	case q.key == "":
		return s.bucketOp(q)
	default:
		return s.objectOp(q)
	}
}

// allowQuery rejects unsupported subresources so they are never executed as
// a plain object operation.
func allowQuery(query url.Values, allowed ...string) error {
outer:
	for k := range query {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-") || lk == "content-type" {
			continue
		}
		for _, a := range allowed {
			if k == a {
				continue outer
			}
		}
		return s3Err(http.StatusNotImplemented, "NotImplemented", "Unsupported query parameter: "+k)
	}
	return nil
}

func errMethodNotAllowed() error {
	return s3Err(http.StatusMethodNotAllowed, "MethodNotAllowed", "The specified method is not allowed against this resource.")
}

func (s *s3Server) service(q *s3Request) error {
	if q.r.Method != http.MethodGet {
		return errMethodNotAllowed()
	}
	if err := allowQuery(q.query, "max-buckets", "continuation-token", "prefix", "bucket-region"); err != nil {
		return err
	}
	res := listAllMyBucketsResult{Xmlns: s3Namespace, Owner: owner()}
	prefix := q.query.Get("prefix")
	for _, name := range s.h.registry.Buckets() {
		if b := q.auth.claims.Bucket; b != "" && b != name {
			continue
		}
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		res.Buckets.Bucket = append(res.Buckets.Bucket, bucketEntry{Name: name, CreationDate: s3Time(s.started)})
	}
	return writeXML(q.w, http.StatusOK, res)
}

func (s *s3Server) bucketOp(q *s3Request) error {
	r := q.r
	switch r.Method {
	case http.MethodHead:
		if err := allowQuery(q.query); err != nil {
			return err
		}
		if _, err := s.bucket(q, q.bucket); err != nil {
			return err
		}
		q.w.Header().Set("X-Amz-Bucket-Region", s.region(q.bucket))
		q.w.WriteHeader(http.StatusOK)
		return nil
	case http.MethodGet:
		switch {
		case q.query.Has("location"):
			if err := allowQuery(q.query, "location"); err != nil {
				return err
			}
			if _, err := s.bucket(q, q.bucket); err != nil {
				return err
			}
			region := s.region(q.bucket)
			if region == "us-east-1" {
				region = ""
			}
			return writeXML(q.w, http.StatusOK, locationConstraint{Xmlns: s3Namespace, Value: region})
		case q.query.Has("uploads"):
			if err := allowQuery(q.query, "uploads", "prefix", "delimiter", "key-marker", "upload-id-marker", "max-uploads", "encoding-type"); err != nil {
				return err
			}
			return s.listUploads(q)
		default:
			if err := allowQuery(q.query, "list-type", "prefix", "delimiter", "max-keys", "encoding-type",
				"marker", "start-after", "continuation-token", "fetch-owner"); err != nil {
				return err
			}
			return s.listObjects(q)
		}
	case http.MethodPost:
		if q.query.Has("delete") {
			if err := allowQuery(q.query, "delete"); err != nil {
				return err
			}
			return s.deleteObjects(q)
		}
		return errMethodNotAllowed()
	case http.MethodPut, http.MethodDelete:
		if err := allowQuery(q.query); err != nil {
			return err
		}
		return s3Err(http.StatusForbidden, "AccessDenied", "Buckets are managed by the gateway configuration.")
	}
	return errMethodNotAllowed()
}

var responseOverrides = map[string]string{
	"response-content-type":        "Content-Type",
	"response-content-language":    "Content-Language",
	"response-expires":             "Expires",
	"response-cache-control":       "Cache-Control",
	"response-content-disposition": "Content-Disposition",
	"response-content-encoding":    "Content-Encoding",
}

func (s *s3Server) objectOp(q *s3Request) error {
	if err := validateKey(q.key); err != nil {
		return s3Err(http.StatusBadRequest, "InvalidArgument", err.Error())
	}
	r := q.r
	uploadID := q.query.Get("uploadId")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if r.Method == http.MethodGet && q.query.Has("uploadId") {
			if err := allowQuery(q.query, "uploadId", "max-parts", "part-number-marker", "encoding-type"); err != nil {
				return err
			}
			return s.listParts(q, uploadID)
		}
		if err := allowQuery(q.query, "response-content-type", "response-content-language", "response-expires",
			"response-cache-control", "response-content-disposition", "response-content-encoding"); err != nil {
			return err
		}
		return s.getObject(q)
	case http.MethodPut:
		if err := allowQuery(q.query, "uploadId", "partNumber"); err != nil {
			return err
		}
		if q.query.Has("uploadId") || q.query.Has("partNumber") {
			return s.uploadPart(q, uploadID)
		}
		if r.Header.Get(s3CopySource) != "" {
			return s.copyObject(q)
		}
		return s.putObject(q)
	case http.MethodDelete:
		if err := allowQuery(q.query, "uploadId"); err != nil {
			return err
		}
		ad, err := s.resolve(q, q.bucket, q.key, true)
		if err != nil {
			return err
		}
		if q.query.Has("uploadId") {
			if uploadID == "" {
				return s3Err(http.StatusBadRequest, "InvalidArgument", "uploadId is required.")
			}
			err = ad.AbortMultipart(q.ctx(), q.bucket, q.key, uploadID)
		} else {
			err = ad.DeleteObject(q.ctx(), q.bucket, q.key)
		}
		if err != nil {
			return err
		}
		q.w.WriteHeader(http.StatusNoContent)
		return nil
	case http.MethodPost:
		if err := allowQuery(q.query, "uploads", "uploadId"); err != nil {
			return err
		}
		if q.query.Has("uploads") {
			return s.createUpload(q)
		}
		if uploadID != "" {
			return s.completeUpload(q, uploadID)
		}
	}
	return errMethodNotAllowed()
}

func (s *s3Server) region(bucket string) string {
	bc, _ := s.h.cfg.GetBucket(bucket)
	if bc.Region == "" {
		return "us-east-1"
	}
	return bc.Region
}

// bucket resolves a bucket for bucket-level metadata calls.
func (s *s3Server) bucket(q *s3Request, name string) (adapter.StreamAdapter, error) {
	if b := q.auth.claims.Bucket; b != "" && b != name {
		return nil, s3Err(http.StatusForbidden, "AccessDenied", "Access Denied.")
	}
	return s.lookup(name)
}

func (s *s3Server) resolve(q *s3Request, bucket, key string, write bool) (adapter.StreamAdapter, error) {
	if err := auth.AuthorizeBucketKey(q.auth.claims, bucket, key, write); err != nil {
		return nil, s3Err(http.StatusForbidden, "AccessDenied", err.Error())
	}
	return s.lookup(bucket)
}

func (s *s3Server) lookup(name string) (adapter.StreamAdapter, error) {
	ad, err := s.h.registry.Get(name)
	if err != nil {
		return nil, s3Err(http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist.")
	}
	sa, ok := ad.(adapter.StreamAdapter)
	if !ok {
		return nil, s3Err(http.StatusNotImplemented, "NotImplemented", "This bucket does not support the S3 API.")
	}
	return sa, nil
}

func objectAttrs(h http.Header) adapter.ObjectAttrs {
	a := adapter.ObjectAttrs{
		ContentType:        h.Get("Content-Type"),
		ContentEncoding:    stripAWSChunked(h.Get("Content-Encoding")),
		ContentDisposition: h.Get("Content-Disposition"),
		ContentLanguage:    h.Get("Content-Language"),
		CacheControl:       h.Get("Cache-Control"),
		StorageClass:       h.Get("X-Amz-Storage-Class"),
	}
	if a.ContentType == "" {
		a.ContentType = s3ContentType
	}
	if t, err := http.ParseTime(h.Get("Expires")); err == nil {
		a.Expires = t
	}
	for k, v := range h {
		if name, ok := strings.CutPrefix(strings.ToLower(k), s3MetaPrefix); ok && name != "" && len(v) > 0 {
			if a.Meta == nil {
				a.Meta = map[string]string{}
			}
			a.Meta[name] = strings.Join(v, ",")
		}
	}
	return a
}

func stripAWSChunked(enc string) string {
	if enc == "" {
		return ""
	}
	var keep []string
	for _, e := range strings.Split(enc, ",") {
		if e = strings.TrimSpace(e); e != "" && !strings.EqualFold(e, "aws-chunked") {
			keep = append(keep, e)
		}
	}
	return strings.Join(keep, ",")
}

func (s *s3Server) checkContentType(bucket, contentType string) error {
	bc, _ := s.h.cfg.GetBucket(bucket)
	if !bc.ContentTypeAllowed(contentType) {
		return s3Err(http.StatusUnsupportedMediaType, "InvalidRequest", "Content type "+strconv.Quote(contentType)+" is not allowed for this bucket.")
	}
	return nil
}

func (s *s3Server) checkSize(bucket string, size int64) error {
	if size > maxSinglePut {
		return s3Err(http.StatusBadRequest, "EntityTooLarge", "Your proposed upload exceeds the maximum allowed size.")
	}
	if bc, _ := s.h.cfg.GetBucket(bucket); bc.MaxUploadBytes > 0 && size > bc.MaxUploadBytes {
		return s3Err(http.StatusBadRequest, "EntityTooLarge", "Object exceeds maxUploadBytes ("+strconv.FormatInt(bc.MaxUploadBytes, 10)+").")
	}
	return nil
}

func (s *s3Server) putObject(q *s3Request) error {
	ad, err := s.resolve(q, q.bucket, q.key, true)
	if err != nil {
		return err
	}
	attrs := objectAttrs(q.r.Header)
	if err := s.checkContentType(q.bucket, attrs.ContentType); err != nil {
		return err
	}
	body, err := newPayloadReader(q.r, q.auth)
	if err != nil {
		return err
	}
	if err := s.checkSize(q.bucket, body.size); err != nil {
		return err
	}
	etag, err := ad.PutStream(q.ctx(), q.key, body, body.size, adapter.PutOptions{
		ObjectAttrs: attrs,
		ContentMD5:  q.r.Header.Get("Content-Md5"),
		IfMatch:     q.r.Header.Get("If-Match"),
		IfNoneMatch: q.r.Header.Get("If-None-Match"),
	})
	if err != nil {
		return payloadErr(body, err)
	}
	q.w.Header().Set("ETag", quoteETag(etag))
	body.writeChecksums(q.w.Header())
	q.w.WriteHeader(http.StatusOK)
	return nil
}

func payloadErr(body *payloadReader, err error) error {
	if ferr := body.failure(); ferr != nil {
		return ferr
	}
	return err
}

func getOptions(h http.Header) adapter.GetOptions {
	return adapter.GetOptions{
		Range:             h.Get("Range"),
		IfMatch:           h.Get("If-Match"),
		IfNoneMatch:       h.Get("If-None-Match"),
		IfModifiedSince:   h.Get("If-Modified-Since"),
		IfUnmodifiedSince: h.Get("If-Unmodified-Since"),
	}
}

func (s *s3Server) getObject(q *s3Request) error {
	ad, err := s.resolve(q, q.bucket, q.key, false)
	if err != nil {
		return err
	}
	opts := getOptions(q.r.Header)
	head := q.r.Method == http.MethodHead
	if head && opts.Range == "" {
		st, err := ad.StatStream(q.ctx(), q.key, opts)
		if err != nil {
			return err
		}
		writeObjectHeaders(q, st)
		q.w.WriteHeader(http.StatusOK)
		return nil
	}
	obj, err := ad.GetStream(q.ctx(), q.key, opts)
	if err != nil {
		return err
	}
	defer obj.Body.Close()
	writeObjectHeaders(q, &obj.ObjectStat)
	status := http.StatusOK
	if obj.ContentRange != "" {
		q.w.Header().Set("Content-Range", obj.ContentRange)
		status = http.StatusPartialContent
	}
	q.w.WriteHeader(status)
	if head {
		return nil
	}
	if _, err := io.Copy(q.w, obj.Body); err != nil {
		s.h.logger(q.r).Warn("object stream interrupted", "path", q.r.URL.Path, "error", err)
		panic(http.ErrAbortHandler)
	}
	return nil
}

func writeObjectHeaders(q *s3Request, st *adapter.ObjectStat) {
	h := q.w.Header()
	set := func(k, v string) {
		if v != "" {
			h.Set(k, v)
		}
	}
	ct := st.ContentType
	if ct == "" {
		ct = s3ContentType
	}
	h.Set("Content-Type", ct)
	if st.Size >= 0 {
		h.Set("Content-Length", strconv.FormatInt(st.Size, 10))
	}
	h.Set("Accept-Ranges", "bytes")
	if st.ETag != "" {
		h.Set("ETag", quoteETag(st.ETag))
	}
	if !st.LastModified.IsZero() {
		h.Set("Last-Modified", st.LastModified.UTC().Format(http.TimeFormat))
	}
	if !st.Expires.IsZero() {
		h.Set("Expires", st.Expires.UTC().Format(http.TimeFormat))
	}
	set("Content-Encoding", st.ContentEncoding)
	set("Content-Disposition", st.ContentDisposition)
	set("Content-Language", st.ContentLanguage)
	set("Cache-Control", st.CacheControl)
	if st.StorageClass != s3StorageStd {
		set("X-Amz-Storage-Class", st.StorageClass)
	}
	for k, v := range st.Meta {
		// Keep the lowercase spelling S3 uses for user metadata.
		h[s3MetaPrefix+strings.ToLower(k)] = []string{v}
	}
	for param, header := range responseOverrides {
		if v := q.query.Get(param); v != "" {
			h.Set(header, v)
		}
	}
}

func quoteETag(etag string) string {
	return `"` + strings.Trim(etag, `"`) + `"`
}

func s3Time(t time.Time) string {
	return t.UTC().Format(s3TimeFormat)
}

type s3Error struct {
	status  int
	code    string
	message string
}

func (e *s3Error) Error() string { return e.code + ": " + e.message }

func s3Err(status int, code, message string) error {
	return &s3Error{status: status, code: code, message: message}
}

// upstreamCodes are storage error codes that are safe to pass to clients.
var upstreamCodes = map[string]int{
	"NoSuchKey":                  http.StatusNotFound,
	"NoSuchUpload":               http.StatusNotFound,
	"InvalidPart":                http.StatusBadRequest,
	"InvalidPartOrder":           http.StatusBadRequest,
	"EntityTooSmall":             http.StatusBadRequest,
	"EntityTooLarge":             http.StatusBadRequest,
	"InvalidArgument":            http.StatusBadRequest,
	"InvalidRequest":             http.StatusBadRequest,
	"KeyTooLongError":            http.StatusBadRequest,
	"MalformedXML":               http.StatusBadRequest,
	"BadDigest":                  http.StatusBadRequest,
	"InvalidDigest":              http.StatusBadRequest,
	"InvalidRange":               http.StatusRequestedRangeNotSatisfiable,
	"PreconditionFailed":         http.StatusPreconditionFailed,
	"NotModified":                http.StatusNotModified,
	"ConditionalRequestConflict": http.StatusConflict,
	"SlowDown":                   http.StatusServiceUnavailable,
}

func toS3Error(err error) *s3Error {
	var se *s3Error
	if errors.As(err, &se) {
		return se
	}
	code, status := adapter.StorageError(err)
	switch status {
	case http.StatusNotModified:
		return &s3Error{status: status, code: "NotModified"}
	case http.StatusRequestedRangeNotSatisfiable:
		return &s3Error{status: status, code: "InvalidRange", message: "The requested range is not satisfiable."}
	}
	if st, ok := upstreamCodes[code]; ok {
		return &s3Error{status: st, code: code, message: http.StatusText(st)}
	}
	switch {
	case errors.Is(err, adapter.ErrNotFound):
		return &s3Error{status: http.StatusNotFound, code: "NoSuchKey", message: "The specified key does not exist."}
	case errors.Is(err, adapter.ErrInvalid):
		return &s3Error{status: http.StatusBadRequest, code: "InvalidRequest", message: "The request is invalid."}
	case errors.Is(err, adapter.ErrPrecondition):
		return &s3Error{status: http.StatusPreconditionFailed, code: "PreconditionFailed", message: "At least one of the pre-conditions you specified did not hold."}
	case errors.Is(err, adapter.ErrAccessDenied):
		return &s3Error{status: http.StatusBadGateway, code: "InternalError", message: "Storage rejected the gateway credentials."}
	case errors.Is(err, context.DeadlineExceeded):
		return &s3Error{status: http.StatusGatewayTimeout, code: "RequestTimeout", message: "Storage request timed out."}
	}
	return &s3Error{status: http.StatusInternalServerError, code: "InternalError", message: "We encountered an internal error. Please try again."}
}

func (s *s3Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	se := toS3Error(err)
	if se.status >= http.StatusInternalServerError && se.status != http.StatusNotImplemented {
		s.h.logger(r).Error("s3 request failed", "path", r.URL.Path, "status", se.status, "error", err)
	}
	if se.status == http.StatusNotModified || r.Method == http.MethodHead {
		w.WriteHeader(se.status)
		return
	}
	_ = writeXML(w, se.status, errorResponse{
		Code:      se.code,
		Message:   se.message,
		Resource:  r.URL.Path,
		RequestID: middleware.GetReqID(r.Context()),
	})
}

func writeXML(w http.ResponseWriter, status int, v any) error {
	b, err := xml.Marshal(v)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Content-Length", strconv.Itoa(len(xml.Header)+len(b)))
	w.WriteHeader(status)
	_, _ = io.WriteString(w, xml.Header)
	_, _ = w.Write(b)
	return nil
}

func (s *s3Server) readXML(q *s3Request, v any) error {
	body, err := newPayloadReader(q.r, q.auth)
	if err != nil {
		return err
	}
	if body.size > s.h.cfg.MaxBodyBytes {
		return s3Err(http.StatusBadRequest, "MaxMessageLengthExceeded", "Your request was too big.")
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if err := xml.Unmarshal(b, v); err != nil {
		return s3Err(http.StatusBadRequest, "MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema.")
	}
	return nil
}
