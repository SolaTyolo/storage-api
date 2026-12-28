package handler

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/SolaTyolo/storage-api/internal/auth"
)

const (
	sigV4Algorithm       = "AWS4-HMAC-SHA256"
	amzDateFormat        = "20060102T150405Z"
	maxClockSkew         = 15 * time.Minute
	unsignedPayload      = "UNSIGNED-PAYLOAD"
	streamingSigned      = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	streamingSignedTrail = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	streamingUnsigned    = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	emptySHA256          = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

type s3Credential struct {
	secret string
	claims *auth.Claims
}

// s3Auth is the verified signature context of one request.
type s3Auth struct {
	claims     *auth.Claims
	payload    string
	signingKey []byte
	signature  string
	amzDate    string
	scope      string
	presigned  bool
}

func isSigV4Request(r *http.Request) bool {
	if strings.HasPrefix(r.Header.Get("Authorization"), sigV4Algorithm) {
		return true
	}
	return strings.Contains(r.URL.RawQuery, "X-Amz-Signature=") || strings.Contains(r.URL.RawQuery, "X-Amz-Credential=")
}

func (s *s3Server) authenticate(r *http.Request, query url.Values) (*s3Auth, error) {
	var credential, signedHeaders, signature, amzDate, payload string
	presigned := false
	var expires time.Duration

	if h := r.Header.Get("Authorization"); h != "" {
		rest, ok := strings.CutPrefix(h, sigV4Algorithm+" ")
		if !ok {
			return nil, s3Err(http.StatusBadRequest, "InvalidArgument", "Only AWS4-HMAC-SHA256 signatures are supported.")
		}
		for _, part := range strings.Split(rest, ",") {
			k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
			switch k {
			case "Credential":
				credential = v
			case "SignedHeaders":
				signedHeaders = v
			case "Signature":
				signature = v
			}
		}
		amzDate = r.Header.Get("X-Amz-Date")
		if amzDate == "" {
			if t, err := http.ParseTime(r.Header.Get("Date")); err == nil {
				amzDate = t.UTC().Format(amzDateFormat)
			}
		}
		payload = r.Header.Get("X-Amz-Content-Sha256")
		if payload == "" {
			return nil, s3Err(http.StatusBadRequest, "InvalidRequest", "Missing required header for this request: x-amz-content-sha256")
		}
	} else if query.Get("X-Amz-Algorithm") != "" || query.Get("X-Amz-Signature") != "" {
		presigned = true
		if query.Get("X-Amz-Algorithm") != sigV4Algorithm {
			return nil, s3Err(http.StatusBadRequest, "AuthorizationQueryParametersError", "X-Amz-Algorithm only supports AWS4-HMAC-SHA256.")
		}
		credential = query.Get("X-Amz-Credential")
		signedHeaders = query.Get("X-Amz-SignedHeaders")
		signature = query.Get("X-Amz-Signature")
		amzDate = query.Get("X-Amz-Date")
		payload = query.Get("X-Amz-Content-Sha256")
		if payload == "" {
			payload = unsignedPayload
		}
		n, err := strconv.Atoi(query.Get("X-Amz-Expires"))
		if err != nil || n <= 0 {
			return nil, s3Err(http.StatusBadRequest, "AuthorizationQueryParametersError", "X-Amz-Expires must be a positive number.")
		}
		expires = time.Duration(n) * time.Second
		if expires > s.h.cfg.MaxExpire {
			return nil, s3Err(http.StatusBadRequest, "AuthorizationQueryParametersError",
				"X-Amz-Expires must be less than or equal to "+strconv.Itoa(int(s.h.cfg.MaxExpire.Seconds()))+".")
		}
	} else {
		return nil, s3Err(http.StatusForbidden, "AccessDenied", "Access Denied.")
	}

	scopeParts := strings.Split(credential, "/")
	if len(scopeParts) != 5 || scopeParts[3] != "s3" || scopeParts[4] != "aws4_request" || signedHeaders == "" || signature == "" {
		return nil, s3Err(http.StatusBadRequest, "AuthorizationHeaderMalformed", "The authorization header is malformed.")
	}
	accessKey, day, region := scopeParts[0], scopeParts[1], scopeParts[2]
	cred, ok := s.creds[accessKey]
	if !ok {
		return nil, s3Err(http.StatusForbidden, "InvalidAccessKeyId", "The AWS Access Key Id you provided does not exist in our records.")
	}

	t, err := time.Parse(amzDateFormat, amzDate)
	if err != nil || amzDate[:8] != day {
		return nil, s3Err(http.StatusForbidden, "AccessDenied", "AWS authentication requires a valid Date or x-amz-date header.")
	}
	now := time.Now()
	if presigned {
		if t.After(now.Add(maxClockSkew)) {
			return nil, s3Err(http.StatusForbidden, "AccessDenied", "Request is not valid yet.")
		}
		if now.After(t.Add(expires)) {
			return nil, s3Err(http.StatusForbidden, "AccessDenied", "Request has expired.")
		}
	} else if d := now.Sub(t); d > maxClockSkew || d < -maxClockSkew {
		return nil, s3Err(http.StatusForbidden, "RequestTimeTooSkewed", "The difference between the request time and the current time is too large.")
	}

	headers := strings.Split(signedHeaders, ";")
	signed := make(map[string]bool, len(headers))
	var canon strings.Builder
	for _, name := range headers {
		signed[name] = true
		canon.WriteString(name)
		canon.WriteByte(':')
		canon.WriteString(canonicalHeaderValue(r, name))
		canon.WriteByte('\n')
	}
	if !signed["host"] {
		return nil, s3Err(http.StatusForbidden, "AccessDenied", "The host header must be signed.")
	}
	for name := range r.Header {
		lname := strings.ToLower(name)
		if strings.HasPrefix(lname, "x-amz-") && lname != "x-amz-content-sha256" && !signed[lname] {
			return nil, s3Err(http.StatusForbidden, "AccessDenied", "There were headers present in the request which were not signed: "+lname)
		}
	}

	scope := strings.Join(scopeParts[1:], "/")
	canonical := strings.Join([]string{
		r.Method,
		uriEncode(r.URL.Path, false),
		canonicalQuery(query, presigned),
		canon.String(),
		signedHeaders,
		payload,
	}, "\n")
	stringToSign := strings.Join([]string{sigV4Algorithm, amzDate, scope, sha256Hex([]byte(canonical))}, "\n")

	key := hmacSHA256([]byte("AWS4"+cred.secret), day)
	key = hmacSHA256(key, region)
	key = hmacSHA256(key, "s3")
	key = hmacSHA256(key, "aws4_request")
	want := hex.EncodeToString(hmacSHA256(key, stringToSign))
	if !hmac.Equal([]byte(want), []byte(signature)) {
		return nil, errSignatureMismatch()
	}
	return &s3Auth{claims: cred.claims, payload: payload, signingKey: key, signature: want, amzDate: amzDate, scope: scope, presigned: presigned}, nil
}

func errSignatureMismatch() error {
	return s3Err(http.StatusForbidden, "SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided.")
}

func canonicalHeaderValue(r *http.Request, name string) string {
	switch name {
	case "host":
		return r.Host
	case "content-length":
		if v := r.Header.Get("Content-Length"); v != "" {
			return v
		}
		return strconv.FormatInt(r.ContentLength, 10)
	case "transfer-encoding":
		if len(r.TransferEncoding) > 0 {
			return strings.Join(r.TransferEncoding, ",")
		}
	}
	vals := r.Header.Values(name)
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = strings.Join(strings.Fields(v), " ")
	}
	return strings.Join(out, ",")
}

func canonicalQuery(query url.Values, presigned bool) string {
	type kv struct{ k, v string }
	var pairs []kv
	for k, vals := range query {
		if presigned && k == "X-Amz-Signature" {
			continue
		}
		ek := uriEncode(k, true)
		for _, v := range vals {
			pairs = append(pairs, kv{ek, uriEncode(v, true)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return b.String()
}

// uriEncode applies the RFC 3986 encoding SigV4 expects.
func uriEncode(s string, encodeSlash bool) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&15])
		}
	}
	return b.String()
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
