package handler

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/SolaTyolo/storage-api/internal/adapter"
)

func intParam(query url.Values, name string, def, limit int) (int, error) {
	v := query.Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, s3Err(http.StatusBadRequest, "InvalidArgument", name+" must be a non-negative integer.")
	}
	return min(n, limit), nil
}

func keyEncoder(query url.Values) (func(string) string, string, error) {
	switch query.Get("encoding-type") {
	case "":
		return func(s string) string { return s }, "", nil
	case "url":
		return func(s string) string { return uriEncode(s, false) }, "url", nil
	}
	return nil, "", s3Err(http.StatusBadRequest, "InvalidArgument", "Invalid Encoding Method specified in Request.")
}

func (s *s3Server) listObjects(q *s3Request) error {
	enc, encType, err := keyEncoder(q.query)
	if err != nil {
		return err
	}
	maxKeys, err := intParam(q.query, "max-keys", maxListKeys, maxListKeys)
	if err != nil {
		return err
	}
	v2 := false
	switch q.query.Get("list-type") {
	case "":
	case "2":
		v2 = true
	default:
		return s3Err(http.StatusBadRequest, "InvalidArgument", "Unsupported list-type.")
	}
	opts := adapter.ListOptions{
		V2:        v2,
		Prefix:    q.query.Get("prefix"),
		Delimiter: q.query.Get("delimiter"),
		MaxKeys:   maxKeys,
	}
	if v2 {
		opts.StartAfter = q.query.Get("start-after")
		opts.ContinuationToken = q.query.Get("continuation-token")
	} else {
		opts.Marker = q.query.Get("marker")
	}
	ad, err := s.resolve(q, q.bucket, opts.Prefix, false)
	if err != nil {
		return err
	}
	page := &adapter.ListPage{}
	if maxKeys > 0 {
		if page, err = ad.ListStream(q.ctx(), opts); err != nil {
			return err
		}
	}

	res := listBucketResult{
		Xmlns:        s3Namespace,
		Name:         q.bucket,
		Prefix:       enc(opts.Prefix),
		Delimiter:    enc(opts.Delimiter),
		MaxKeys:      maxKeys,
		IsTruncated:  page.IsTruncated,
		EncodingType: encType,
	}
	withOwner := !v2 || q.query.Get("fetch-owner") == "true"
	last := ""
	for _, o := range page.Objects {
		class := o.StorageClass
		if class == "" {
			class = s3StorageStd
		}
		c := listContent{Key: enc(o.Key), LastModified: s3Time(o.LastModified), ETag: quoteETag(o.ETag), Size: o.Size, StorageClass: class}
		if withOwner {
			ow := owner()
			c.Owner = &ow
		}
		res.Contents = append(res.Contents, c)
		last = max(last, o.Key)
	}
	for _, p := range page.CommonPrefixes {
		res.CommonPrefixes = append(res.CommonPrefixes, commonPrefix{Prefix: enc(p)})
		last = max(last, p)
	}
	if v2 {
		count := len(res.Contents) + len(res.CommonPrefixes)
		res.KeyCount = &count
		res.ContinuationToken = opts.ContinuationToken
		res.StartAfter = enc(opts.StartAfter)
		if page.IsTruncated {
			res.NextContinuationToken = page.NextContinuationToken
		}
	} else {
		marker := enc(opts.Marker)
		res.Marker = &marker
		if page.IsTruncated {
			next := page.NextMarker
			if next == "" {
				next = last
			}
			res.NextMarker = enc(next)
		}
	}
	return writeXML(q.w, http.StatusOK, res)
}

func (s *s3Server) deleteObjects(q *s3Request) error {
	if _, err := s.bucket(q, q.bucket); err != nil {
		return err
	}
	var req deleteRequest
	if err := s.readXML(q, &req); err != nil {
		return err
	}
	if len(req.Objects) == 0 || len(req.Objects) > maxListKeys {
		return s3Err(http.StatusBadRequest, "MalformedXML", "Delete requires between 1 and 1000 objects.")
	}
	res := deleteResult{Xmlns: s3Namespace}
	for _, o := range req.Objects {
		err := func() error {
			if o.Key == "" {
				return s3Err(http.StatusBadRequest, "InvalidArgument", "Key is required.")
			}
			if err := validateKey(o.Key); err != nil {
				return s3Err(http.StatusBadRequest, "InvalidArgument", err.Error())
			}
			ad, err := s.resolve(q, q.bucket, o.Key, true)
			if err != nil {
				return err
			}
			return ad.DeleteObject(q.ctx(), q.bucket, o.Key)
		}()
		if err != nil {
			se := toS3Error(err)
			if se.status >= http.StatusInternalServerError {
				s.h.logger(q.r).Error("s3 delete failed", "key", o.Key, "error", err)
			}
			res.Errors = append(res.Errors, deleteError{Key: o.Key, Code: se.code, Message: se.message})
			continue
		}
		if !req.Quiet {
			res.Deleted = append(res.Deleted, deletedObject{Key: o.Key})
		}
	}
	return writeXML(q.w, http.StatusOK, res)
}

func parseCopySource(raw string) (bucket, key string, err error) {
	if strings.Contains(raw, "?versionId=") {
		return "", "", s3Err(http.StatusNotImplemented, "NotImplemented", "Versioned copies are not supported.")
	}
	src, err := url.PathUnescape(raw)
	if err != nil {
		return "", "", s3Err(http.StatusBadRequest, "InvalidArgument", "Invalid copy source encoding.")
	}
	bucket, key, ok := strings.Cut(strings.TrimPrefix(src, "/"), "/")
	if !ok || bucket == "" || key == "" {
		return "", "", s3Err(http.StatusBadRequest, "InvalidArgument", "Copy Source must mention the source bucket and key.")
	}
	if err := validateKey(key); err != nil {
		return "", "", s3Err(http.StatusBadRequest, "InvalidArgument", err.Error())
	}
	return bucket, key, nil
}

func copyConditions(h http.Header) adapter.GetOptions {
	return adapter.GetOptions{
		IfMatch:           h.Get("X-Amz-Copy-Source-If-Match"),
		IfNoneMatch:       h.Get("X-Amz-Copy-Source-If-None-Match"),
		IfModifiedSince:   h.Get("X-Amz-Copy-Source-If-Modified-Since"),
		IfUnmodifiedSince: h.Get("X-Amz-Copy-Source-If-Unmodified-Since"),
	}
}

// copyErr maps a 304 from a source read to the 412 S3 uses for copies.
func copyErr(err error) error {
	if toS3Error(err).status == http.StatusNotModified {
		return s3Err(http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold.")
	}
	return err
}

func (s *s3Server) copyObject(q *s3Request) error {
	srcBucket, srcKey, err := parseCopySource(q.r.Header.Get(s3CopySource))
	if err != nil {
		return err
	}
	src, err := s.resolve(q, srcBucket, srcKey, false)
	if err != nil {
		return err
	}
	dst, err := s.resolve(q, q.bucket, q.key, true)
	if err != nil {
		return err
	}
	h := q.r.Header
	replace := false
	switch strings.ToUpper(h.Get("X-Amz-Metadata-Directive")) {
	case "", "COPY":
	case "REPLACE":
		replace = true
	default:
		return s3Err(http.StatusBadRequest, "InvalidArgument", "Unknown metadata directive.")
	}
	attrs := objectAttrs(h)
	cond := copyConditions(h)
	bc, _ := s.h.cfg.GetBucket(q.bucket)
	if replace {
		if err := s.checkContentType(q.bucket, attrs.ContentType); err != nil {
			return err
		}
	}

	var etag string
	modified := time.Now()
	if srcBucket == q.bucket {
		if bc.MaxUploadBytes > 0 || (!replace && len(bc.AllowedContentTypes) > 0) {
			st, err := src.StatStream(q.ctx(), srcKey, adapter.GetOptions{})
			if err != nil {
				return err
			}
			if err := s.checkSize(q.bucket, st.Size); err != nil {
				return err
			}
			if !replace {
				if err := s.checkContentType(q.bucket, st.ContentType); err != nil {
					return err
				}
			}
		}
		opts := adapter.CopyOptions{ReplaceMetadata: replace, Attrs: attrs, IfMatch: cond.IfMatch, IfNoneMatch: cond.IfNoneMatch}
		opts.IfModifiedSince, _ = http.ParseTime(cond.IfModifiedSince)
		opts.IfUnmodified, _ = http.ParseTime(cond.IfUnmodifiedSince)
		st, err := dst.CopyStream(q.ctx(), srcKey, q.key, opts)
		if err != nil {
			return copyErr(err)
		}
		etag = st.ETag
		if !st.LastModified.IsZero() {
			modified = st.LastModified
		}
	} else {
		// Buckets may live on different storage backends, so stream across.
		obj, err := src.GetStream(q.ctx(), srcKey, cond)
		if err != nil {
			return copyErr(err)
		}
		defer obj.Body.Close()
		if !replace {
			class := attrs.StorageClass
			attrs = obj.ObjectAttrs
			attrs.StorageClass = class
		}
		if err := s.checkContentType(q.bucket, attrs.ContentType); err != nil {
			return err
		}
		if err := s.checkSize(q.bucket, obj.Size); err != nil {
			return err
		}
		body := &payloadReader{src: obj.Body, size: obj.Size}
		if etag, err = dst.PutStream(q.ctx(), q.key, body, obj.Size, adapter.PutOptions{ObjectAttrs: attrs}); err != nil {
			return err
		}
	}
	return writeXML(q.w, http.StatusOK, copyObjectResult{Xmlns: s3Namespace, ETag: quoteETag(etag), LastModified: s3Time(modified)})
}

func (s *s3Server) createUpload(q *s3Request) error {
	ad, err := s.resolve(q, q.bucket, q.key, true)
	if err != nil {
		return err
	}
	attrs := objectAttrs(q.r.Header)
	if err := s.checkContentType(q.bucket, attrs.ContentType); err != nil {
		return err
	}
	id, err := ad.CreateUpload(q.ctx(), q.key, attrs)
	if err != nil {
		return err
	}
	return writeXML(q.w, http.StatusOK, initiateMultipartUploadResult{Xmlns: s3Namespace, Bucket: q.bucket, Key: q.key, UploadID: id})
}

func (s *s3Server) uploadPart(q *s3Request, uploadID string) error {
	number, err := strconv.Atoi(q.query.Get("partNumber"))
	if err != nil || number < 1 || number > maxPartNumber {
		return s3Err(http.StatusBadRequest, "InvalidArgument", "Part number must be an integer between 1 and 10000, inclusive.")
	}
	if uploadID == "" {
		return s3Err(http.StatusBadRequest, "InvalidArgument", "uploadId is required.")
	}
	ad, err := s.resolve(q, q.bucket, q.key, true)
	if err != nil {
		return err
	}
	if raw := q.r.Header.Get(s3CopySource); raw != "" {
		return s.uploadPartCopy(q, ad, uploadID, number, raw)
	}
	body, err := newPayloadReader(q.r, q.auth)
	if err != nil {
		return err
	}
	if err := s.checkSize(q.bucket, body.size); err != nil {
		return err
	}
	etag, err := ad.PutPart(q.ctx(), q.key, uploadID, number, body, body.size, q.r.Header.Get("Content-Md5"))
	if err != nil {
		return payloadErr(body, err)
	}
	q.w.Header().Set("ETag", quoteETag(etag))
	body.writeChecksums(q.w.Header())
	q.w.WriteHeader(http.StatusOK)
	return nil
}

func (s *s3Server) uploadPartCopy(q *s3Request, dst adapter.StreamAdapter, uploadID string, number int, raw string) error {
	srcBucket, srcKey, err := parseCopySource(raw)
	if err != nil {
		return err
	}
	src, err := s.resolve(q, srcBucket, srcKey, false)
	if err != nil {
		return err
	}
	cond := copyConditions(q.r.Header)
	st, err := src.StatStream(q.ctx(), srcKey, cond)
	if err != nil {
		return copyErr(err)
	}
	start, length := int64(0), int64(-1)
	size := st.Size
	if rng := q.r.Header.Get("X-Amz-Copy-Source-Range"); rng != "" {
		spec, ok := strings.CutPrefix(rng, "bytes=")
		a, b, ok2 := strings.Cut(spec, "-")
		from, err1 := strconv.ParseInt(a, 10, 64)
		to, err2 := strconv.ParseInt(b, 10, 64)
		if !ok || !ok2 || err1 != nil || err2 != nil || from < 0 || to < from || to >= st.Size {
			return s3Err(http.StatusBadRequest, "InvalidArgument", "The x-amz-copy-source-range value must be of the form bytes=first-last.")
		}
		start, length = from, to-from+1
		size = length
		cond.Range = rng
	}
	if err := s.checkSize(q.bucket, size); err != nil {
		return err
	}
	var etag string
	if srcBucket == q.bucket {
		etag, err = dst.CopyPart(q.ctx(), srcKey, q.key, uploadID, number, start, length)
	} else {
		var obj *adapter.ObjectBody
		if obj, err = src.GetStream(q.ctx(), srcKey, cond); err != nil {
			return copyErr(err)
		}
		defer obj.Body.Close()
		body := &payloadReader{src: obj.Body, size: obj.Size}
		etag, err = dst.PutPart(q.ctx(), q.key, uploadID, number, body, obj.Size, "")
	}
	if err != nil {
		return err
	}
	return writeXML(q.w, http.StatusOK, copyPartResult{Xmlns: s3Namespace, ETag: quoteETag(etag), LastModified: s3Time(time.Now())})
}

func (s *s3Server) completeUpload(q *s3Request, uploadID string) error {
	ad, err := s.resolve(q, q.bucket, q.key, true)
	if err != nil {
		return err
	}
	var req completeMultipartUpload
	if err := s.readXML(q, &req); err != nil {
		return err
	}
	if len(req.Parts) == 0 || len(req.Parts) > maxPartNumber {
		return s3Err(http.StatusBadRequest, "MalformedXML", "You must specify at least one part.")
	}
	parts := make([]adapter.CompletePart, 0, len(req.Parts))
	wanted := make(map[int]bool, len(req.Parts))
	for _, p := range req.Parts {
		if p.PartNumber < 1 || p.PartNumber > maxPartNumber || p.ETag == "" {
			return s3Err(http.StatusBadRequest, "InvalidPart", "One or more of the specified parts could not be found.")
		}
		parts = append(parts, adapter.CompletePart{PartNumber: p.PartNumber, ETag: p.ETag})
		wanted[p.PartNumber] = true
	}
	if bc, _ := s.h.cfg.GetBucket(q.bucket); bc.MaxUploadBytes > 0 {
		var total int64
		marker := 0
		for {
			page, err := ad.ListParts(q.ctx(), q.key, uploadID, marker, maxListKeys)
			if err != nil {
				return err
			}
			for _, p := range page.Parts {
				if wanted[p.Number] {
					total += p.Size
				}
			}
			if !page.IsTruncated || page.NextMarker <= marker {
				break
			}
			marker = page.NextMarker
		}
		if total > bc.MaxUploadBytes {
			return s3Err(http.StatusBadRequest, "EntityTooLarge", "Object exceeds maxUploadBytes ("+strconv.FormatInt(bc.MaxUploadBytes, 10)+").")
		}
	}
	etag, err := ad.CompleteMultipart(q.ctx(), q.bucket, q.key, uploadID, parts)
	if err != nil {
		if code, _ := adapter.StorageError(err); code == "" && errors.Is(err, adapter.ErrNotFound) {
			return s3Err(http.StatusNotFound, "NoSuchUpload", "The specified upload does not exist.")
		}
		return err
	}
	scheme := "http"
	if q.r.TLS != nil || q.r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return writeXML(q.w, http.StatusOK, completeMultipartUploadResult{
		Xmlns:    s3Namespace,
		Location: scheme + "://" + q.r.Host + "/" + uriEncode(q.bucket+"/"+q.key, false),
		Bucket:   q.bucket,
		Key:      q.key,
		ETag:     quoteETag(etag),
	})
}

func (s *s3Server) listParts(q *s3Request, uploadID string) error {
	if uploadID == "" {
		return s3Err(http.StatusBadRequest, "InvalidArgument", "uploadId is required.")
	}
	enc, encType, err := keyEncoder(q.query)
	if err != nil {
		return err
	}
	maxParts, err := intParam(q.query, "max-parts", maxListKeys, maxListKeys)
	if err != nil {
		return err
	}
	marker, err := intParam(q.query, "part-number-marker", 0, maxPartNumber)
	if err != nil {
		return err
	}
	ad, err := s.resolve(q, q.bucket, q.key, false)
	if err != nil {
		return err
	}
	page, err := ad.ListParts(q.ctx(), q.key, uploadID, marker, max(maxParts, 1))
	if err != nil {
		return err
	}
	res := listPartsResult{
		Xmlns:                s3Namespace,
		Bucket:               q.bucket,
		Key:                  enc(q.key),
		UploadID:             uploadID,
		Initiator:            owner(),
		Owner:                owner(),
		StorageClass:         s3StorageStd,
		PartNumberMarker:     marker,
		NextPartNumberMarker: page.NextMarker,
		MaxParts:             maxParts,
		IsTruncated:          page.IsTruncated,
		EncodingType:         encType,
	}
	for _, p := range page.Parts {
		res.Parts = append(res.Parts, listPart{PartNumber: p.Number, LastModified: s3Time(p.LastModified), ETag: quoteETag(p.ETag), Size: p.Size})
	}
	return writeXML(q.w, http.StatusOK, res)
}

func (s *s3Server) listUploads(q *s3Request) error {
	enc, encType, err := keyEncoder(q.query)
	if err != nil {
		return err
	}
	maxUploads, err := intParam(q.query, "max-uploads", maxListKeys, maxListKeys)
	if err != nil {
		return err
	}
	prefix, delimiter := q.query.Get("prefix"), q.query.Get("delimiter")
	keyMarker, idMarker := q.query.Get("key-marker"), q.query.Get("upload-id-marker")
	ad, err := s.resolve(q, q.bucket, prefix, false)
	if err != nil {
		return err
	}
	page, err := ad.ListUploads(q.ctx(), prefix, delimiter, keyMarker, idMarker, max(maxUploads, 1))
	if err != nil {
		return err
	}
	res := listMultipartUploadsResult{
		Xmlns:              s3Namespace,
		Bucket:             q.bucket,
		KeyMarker:          enc(keyMarker),
		UploadIDMarker:     idMarker,
		NextKeyMarker:      enc(page.NextKeyMarker),
		NextUploadIDMarker: page.NextUploadIDMarker,
		Prefix:             enc(prefix),
		Delimiter:          enc(delimiter),
		MaxUploads:         maxUploads,
		IsTruncated:        page.IsTruncated,
		EncodingType:       encType,
	}
	for _, u := range page.Uploads {
		res.Uploads = append(res.Uploads, uploadEntry{
			Key: enc(u.Key), UploadID: u.UploadID, Initiator: owner(), Owner: owner(),
			StorageClass: s3StorageStd, Initiated: s3Time(u.Initiated),
		})
	}
	for _, p := range page.CommonPrefixes {
		res.CommonPrefixes = append(res.CommonPrefixes, commonPrefix{Prefix: enc(p)})
	}
	return writeXML(q.w, http.StatusOK, res)
}
