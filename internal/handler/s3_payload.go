package handler

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"hash"
	"hash/crc32"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/minio/crc64nvme"
)

const maxChunkSize = 16 << 20

var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

func newChecksum(name string) hash.Hash {
	switch name {
	case "x-amz-checksum-crc32":
		return crc32.NewIEEE()
	case "x-amz-checksum-crc32c":
		return crc32.New(crc32cTable)
	case "x-amz-checksum-crc64nvme":
		return crc64nvme.New()
	case "x-amz-checksum-sha1":
		return sha1.New()
	case "x-amz-checksum-sha256":
		return sha256.New()
	}
	return nil
}

type checksum struct {
	name string
	h    hash.Hash
	want string
}

// payloadReader streams a request body and verifies its length, signature and
// checksums before releasing the final byte, so storage never commits a
// body that failed verification.
type payloadReader struct {
	mu        sync.Mutex
	src       io.Reader
	chunks    *chunkReader
	size      int64
	read      int64
	sha       hash.Hash
	wantSHA   string
	checksums []*checksum
	done      bool
	err       error
}

func newPayloadReader(r *http.Request, a *s3Auth) (*payloadReader, error) {
	p := &payloadReader{src: r.Body, size: r.ContentLength}
	mode := a.payload
	if mode == unsignedPayload && strings.Contains(strings.ToLower(r.Header.Get("Content-Encoding")), "aws-chunked") {
		mode = streamingUnsigned
	}
	switch mode {
	case unsignedPayload:
	case streamingSigned, streamingSignedTrail, streamingUnsigned:
		n, err := strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64)
		if err != nil || n < 0 {
			return nil, s3Err(http.StatusLengthRequired, "MissingContentLength", "x-amz-decoded-content-length is required.")
		}
		p.size = n
		p.chunks = &chunkReader{
			r:       bufio.NewReaderSize(r.Body, 64<<10),
			auth:    a,
			prev:    a.signature,
			signed:  mode != streamingUnsigned,
			trailer: mode != streamingSigned,
		}
		p.src = p.chunks
	default:
		if b, err := hex.DecodeString(a.payload); err != nil || len(b) != sha256.Size {
			return nil, s3Err(http.StatusBadRequest, "InvalidArgument", "Unsupported x-amz-content-sha256 value.")
		}
		p.sha = sha256.New()
		p.wantSHA = strings.ToLower(a.payload)
	}
	if p.size < 0 {
		return nil, s3Err(http.StatusLengthRequired, "MissingContentLength", "You must provide the Content-Length HTTP header.")
	}
	for name, vals := range r.Header {
		lname := strings.ToLower(name)
		if h := newChecksum(lname); h != nil && len(vals) > 0 {
			p.checksums = append(p.checksums, &checksum{name: lname, h: h, want: vals[0]})
		}
	}
	if p.chunks != nil && p.chunks.trailer {
		for _, v := range r.Header.Values("X-Amz-Trailer") {
			for _, name := range strings.Split(v, ",") {
				name = strings.ToLower(strings.TrimSpace(name))
				if h := newChecksum(name); h != nil {
					p.checksums = append(p.checksums, &checksum{name: name, h: h})
				}
			}
		}
	}
	if p.size == 0 {
		if err := p.finish(); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *payloadReader) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return 0, p.err
	}
	if p.done {
		return 0, io.EOF
	}
	remaining := p.size - p.read
	if int64(len(b)) > remaining {
		b = b[:remaining]
	}
	n, err := p.src.Read(b)
	if n > 0 {
		p.read += int64(n)
		if p.sha != nil {
			p.sha.Write(b[:n])
		}
		for _, c := range p.checksums {
			c.h.Write(b[:n])
		}
	}
	if p.read == p.size && (err == nil || err == io.EOF) {
		if ferr := p.finish(); ferr != nil {
			p.err = ferr
			return 0, ferr
		}
		return n, nil
	}
	if err != nil {
		var se *s3Error
		if !errors.As(err, &se) {
			err = errIncompleteBody()
		}
		p.err = err
		return 0, err
	}
	return n, nil
}

// Seek lets the storage client start the upload but refuses to replay a
// stream that has already been consumed.
func (p *payloadReader) Seek(offset int64, whence int) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if offset == 0 && whence == io.SeekStart && p.read == 0 && p.err == nil {
		return 0, nil
	}
	if p.err != nil {
		return 0, p.err
	}
	return 0, errors.New("request body cannot be replayed")
}

func (p *payloadReader) failure() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func (p *payloadReader) finish() error {
	var one [1]byte
	n, err := io.ReadFull(p.src, one[:])
	if n > 0 {
		return s3Err(http.StatusBadRequest, "IncompleteBody", "Request body is longer than declared.")
	}
	if err != io.EOF {
		var se *s3Error
		if errors.As(err, &se) {
			return err
		}
		return errIncompleteBody()
	}
	if p.sha != nil && hex.EncodeToString(p.sha.Sum(nil)) != p.wantSHA {
		return s3Err(http.StatusBadRequest, "XAmzContentSHA256Mismatch", "The provided 'x-amz-content-sha256' header does not match what was computed.")
	}
	for _, c := range p.checksums {
		if c.want == "" && p.chunks != nil {
			c.want = p.chunks.trailers[c.name]
		}
		if got := base64.StdEncoding.EncodeToString(c.h.Sum(nil)); got != c.want {
			return s3Err(http.StatusBadRequest, "BadDigest", "The "+c.name+" you specified did not match the calculated checksum.")
		}
	}
	p.done = true
	return nil
}

func (p *payloadReader) writeChecksums(h http.Header) {
	for _, c := range p.checksums {
		h.Set(c.name, c.want)
	}
}

func errIncompleteBody() error {
	return s3Err(http.StatusBadRequest, "IncompleteBody", "You did not provide the number of bytes specified by the Content-Length HTTP header.")
}

// chunkReader decodes aws-chunked bodies.
type chunkReader struct {
	r        *bufio.Reader
	auth     *s3Auth
	prev     string
	signed   bool
	trailer  bool
	buf      []byte
	pending  []byte
	trailers map[string]string
	eof      bool
}

func (c *chunkReader) Read(b []byte) (int, error) {
	for len(c.pending) == 0 {
		if c.eof {
			return 0, io.EOF
		}
		if err := c.next(); err != nil {
			return 0, err
		}
	}
	n := copy(b, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

func (c *chunkReader) line() (string, error) {
	s, err := c.r.ReadSlice('\n')
	if err != nil {
		return "", errIncompleteBody()
	}
	return strings.TrimRight(string(s), "\r\n"), nil
}

func (c *chunkReader) next() error {
	header, err := c.line()
	if err != nil {
		return err
	}
	sizeHex, ext, _ := strings.Cut(header, ";")
	size, err := strconv.ParseInt(strings.TrimSpace(sizeHex), 16, 64)
	if err != nil || size < 0 || size > maxChunkSize {
		return s3Err(http.StatusBadRequest, "InvalidRequest", "Invalid aws-chunked chunk size.")
	}
	if int64(cap(c.buf)) < size {
		c.buf = make([]byte, size)
	}
	data := c.buf[:size]
	if _, err := io.ReadFull(c.r, data); err != nil {
		return errIncompleteBody()
	}
	if c.signed {
		sig, ok := strings.CutPrefix(strings.TrimSpace(ext), "chunk-signature=")
		if !ok {
			return errSignatureMismatch()
		}
		want := c.sign("AWS4-HMAC-SHA256-PAYLOAD", emptySHA256, sha256Hex(data))
		if !hmac.Equal([]byte(want), []byte(sig)) {
			return errSignatureMismatch()
		}
		c.prev = want
	}
	if size > 0 {
		if l, err := c.line(); err != nil || l != "" {
			return errIncompleteBody()
		}
		c.pending = data
		return nil
	}
	c.eof = true
	if c.trailer {
		return c.readTrailers()
	}
	return nil
}

func (c *chunkReader) sign(algorithm string, parts ...string) string {
	s := strings.Join(append([]string{algorithm, c.auth.amzDate, c.auth.scope, c.prev}, parts...), "\n")
	return hex.EncodeToString(hmacSHA256(c.auth.signingKey, s))
}

func (c *chunkReader) readTrailers() error {
	c.trailers = map[string]string{}
	var names []string
	signature := ""
	for i := 0; i < 32; i++ {
		l, err := c.line()
		if err != nil {
			return err
		}
		if l == "" {
			// Some clients emit an empty line before the trailer signature.
			if c.signed && signature == "" && i < 31 {
				if peek, _ := c.r.Peek(len("x-amz-trailer-signature")); bytes.EqualFold(peek, []byte("x-amz-trailer-signature")) {
					continue
				}
			}
			break
		}
		k, v, ok := strings.Cut(l, ":")
		if !ok {
			return s3Err(http.StatusBadRequest, "InvalidRequest", "Malformed aws-chunked trailer.")
		}
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		if k == "x-amz-trailer-signature" {
			signature = v
			continue
		}
		if _, dup := c.trailers[k]; !dup {
			names = append(names, k)
		}
		c.trailers[k] = v
	}
	if !c.signed {
		return nil
	}
	sort.Strings(names)
	var canon strings.Builder
	for _, k := range names {
		canon.WriteString(k + ":" + c.trailers[k] + "\n")
	}
	want := c.sign("AWS4-HMAC-SHA256-TRAILER", sha256Hex([]byte(canon.String())))
	if !hmac.Equal([]byte(want), []byte(signature)) {
		return errSignatureMismatch()
	}
	return nil
}
