package backups

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// A minimal S3 client (AWS Signature Version 4) for the builtin engine:
// multipart uploads, GET, list (v2) and delete. Standard library only. The
// secret key is only used to derive the signing key; it never appears in
// errors (S3 error bodies are reduced to code and message).

// S3Client talks to one bucket.
type S3Client struct {
	Endpoint  *url.URL
	Bucket    string
	Region    string
	AccessKey string
	secretKey string
	PathStyle bool
	HTTP      *http.Client
	// RequestTimeout bounds every request (0: none).
	RequestTimeout time.Duration
	Now            func() time.Time
}

const maxS3Redirects = 5

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	if strings.EqualFold(u.Scheme, "http") {
		return "80"
	}
	return ""
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func stripAuthHeaders(h http.Header) {
	for k := range h {
		lk := strings.ToLower(k)
		if lk == "authorization" || strings.HasPrefix(lk, "x-amz-") {
			delete(h, k)
		}
	}
}

// s3CheckRedirect enforces strict redirect safety for SigV4-signed S3 calls:
// caps redirect hops, blocks unsupported schemes and HTTPS->HTTP downgrades,
// strips Authorization/SigV4 headers on cross-origin redirects, and rejects
// cross-origin redirects.
func s3CheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxS3Redirects {
		return fmt.Errorf("s3: stopped after %d redirects", maxS3Redirects)
	}
	if len(via) == 0 {
		return nil
	}
	if !strings.EqualFold(req.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "http") {
		stripAuthHeaders(req.Header)
		return fmt.Errorf("s3: refusing redirect to unsupported scheme %q", req.URL.Scheme)
	}
	prev := via[len(via)-1]
	if strings.EqualFold(prev.URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
		stripAuthHeaders(req.Header)
		return errors.New("s3: refusing HTTPS to HTTP redirect downgrade")
	}
	if !sameOrigin(via[0].URL, req.URL) {
		stripAuthHeaders(req.Header)
		return errors.New("s3: refusing cross-origin redirect")
	}
	return nil
}

func newDefaultS3HTTPClient() *http.Client {
	return &http.Client{
		Transport:     http.DefaultTransport.(*http.Transport).Clone(),
		CheckRedirect: s3CheckRedirect,
	}
}

func wrapS3HTTPClient(hc *http.Client) *http.Client {
	if hc == nil {
		return newDefaultS3HTTPClient()
	}
	cp := *hc
	orig := cp.CheckRedirect
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := s3CheckRedirect(req, via); err != nil {
			return err
		}
		if orig != nil {
			return orig(req, via)
		}
		return nil
	}
	return &cp
}

// NewS3Client returns a client. endpoint must have been validated
// (ParseEndpoint).
func NewS3Client(endpoint *url.URL, bucket, region, accessKey, secretKey string, pathStyle bool, hc *http.Client) *S3Client {
	if region == "" {
		region = "us-east-1"
	}
	hc = wrapS3HTTPClient(hc)
	return &S3Client{Endpoint: endpoint, Bucket: bucket, Region: region, AccessKey: accessKey, secretKey: secretKey, PathStyle: pathStyle, HTTP: hc, Now: time.Now}
}

// S3Error is an error response of the object storage.
type S3Error struct {
	Status  int
	Code    string
	Message string
}

func (e *S3Error) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("s3: HTTP %d", e.Status)
	}
	return fmt.Sprintf("s3: %s (HTTP %d): %s", e.Code, e.Status, e.Message)
}

// IsNotFound reports whether err is a 404 / NoSuchKey.
func IsNotFound(err error) bool {
	var se *S3Error
	return errors.As(err, &se) && (se.Status == http.StatusNotFound || se.Code == "NoSuchKey")
}

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// awsEscape encodes s as required by SigV4 (RFC 3986 unreserved characters
// stay, everything else %XX; "/" stays when keepSlash).
func awsEscape(s string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && keepSlash:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, awsEscape(k, false)+"="+awsEscape(v, false))
		}
	}
	return strings.Join(parts, "&")
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// sign adds the SigV4 Authorization header. Signed headers: host, every
// x-amz-* header and the extra headers given in signExtra (lowercase).
func (c *S3Client) sign(req *http.Request, payloadHash string, t time.Time, signExtra ...string) {
	amzDate := t.UTC().Format("20060102T150405Z")
	day := amzDate[:8]
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	host := req.URL.Host
	if req.Host != "" {
		host = req.Host
	}
	headers := map[string]string{"host": host}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") {
			headers[lk] = strings.TrimSpace(strings.Join(v, ","))
		}
	}
	for _, h := range signExtra {
		headers[h] = strings.TrimSpace(req.Header.Get(h))
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var ch strings.Builder
	for _, n := range names {
		ch.WriteString(n + ":" + headers[n] + "\n")
	}
	signed := strings.Join(names, ";")
	uri := awsEscape(req.URL.Path, true)
	if uri == "" {
		uri = "/"
	}
	creq := strings.Join([]string{req.Method, uri, canonicalQuery(req.URL.Query()), ch.String(), signed, payloadHash}, "\n")
	h := sha256.Sum256([]byte(creq))
	scope := day + "/" + c.Region + "/s3/aws4_request"
	sts := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(h[:])
	k := hmacSHA256([]byte("AWS4"+c.secretKey), day)
	k = hmacSHA256(k, c.Region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, sts))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+c.AccessKey+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
}

func (c *S3Client) objectURL(key string, q url.Values) *url.URL {
	u := *c.Endpoint
	p := "/" + key
	if c.PathStyle {
		p = "/" + c.Bucket + p
	} else {
		u.Host = c.Bucket + "." + u.Host
	}
	if key == "" && !c.PathStyle {
		p = "/"
	}
	u.Path = p
	u.RawQuery = canonicalQuery(q)
	return &u
}

func (c *S3Client) do(ctx context.Context, method, key string, q url.Values, body []byte, hdr http.Header) (*http.Response, context.CancelFunc, error) {
	cancel := context.CancelFunc(func() {})
	if c.RequestTimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, c.RequestTimeout)
	}
	var rd io.Reader
	hash := emptySHA256
	if body != nil {
		rd = bytes.NewReader(body)
		s := sha256.Sum256(body)
		hash = hex.EncodeToString(s[:])
	}
	// The endpoint is the backup target from the signed action (HTTPS
	// unless backups.allow_http_endpoints), not free user input.
	req, err := http.NewRequestWithContext(ctx, method, c.objectURL(key, q).String(), rd) //nolint:gosec // G704: endpoint from the signed action
	if err != nil {
		cancel()
		return nil, nil, err
	}
	req.URL.RawPath = awsEscape(req.URL.Path, true)
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	c.sign(req, hash, c.Now())
	resp, err := c.HTTP.Do(req) //nolint:gosec // G704: endpoint from the signed action
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("s3 %s: %w", method, scrubURLError(err))
	}
	if resp.StatusCode >= 300 {
		defer cancel()
		defer resp.Body.Close()
		return nil, nil, readS3Error(resp)
	}
	return resp, cancel, nil
}

// scrubURLError drops the URL from *url.Error (the URL holds no secrets,
// but long upload ids clutter the panel's error display).
func scrubURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func readS3Error(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	var e struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	_ = xml.Unmarshal(data, &e)
	return &S3Error{Status: resp.StatusCode, Code: truncateStr(e.Code, 64), Message: truncateStr(e.Message, 256)}
}

func truncateStr(s string, n int) string {
	if len(s) > n {
		return s[:runeCut(s, n)]
	}
	return s
}

// runeCut returns the largest cut position <= n that does not split a
// UTF-8 sequence (the text ends up in proto string fields).
func runeCut(s string, n int) int {
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}

// PutObject uploads a small object in one request.
func (c *S3Client) PutObject(ctx context.Context, key string, data []byte) error {
	resp, cancel, err := c.do(ctx, http.MethodPut, key, nil, data, nil)
	if err != nil {
		return err
	}
	defer cancel()
	resp.Body.Close()
	return nil
}

// GetObject returns the body of an object; the caller closes it.
func (c *S3Client) GetObject(ctx context.Context, key string) (io.ReadCloser, error) {
	resp, cancel, err := c.doStream(ctx, http.MethodGet, key) //nolint:bodyclose // the caller closes the returned cancelBody
	if err != nil {
		return nil, err
	}
	return &cancelBody{ReadCloser: resp.Body, cancel: cancel}, nil
}

// doStream is do without the request timeout: downloads may take long; the
// caller's context bounds them.
func (c *S3Client) doStream(ctx context.Context, method, key string) (*http.Response, context.CancelFunc, error) {
	cc := *c
	cc.RequestTimeout = 0
	return cc.do(ctx, method, key, nil, nil, nil)
}

type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// GetSmall reads a whole object of at most limit bytes.
func (c *S3Client) GetSmall(ctx context.Context, key string, limit int) ([]byte, error) {
	rc, err := c.GetObject(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("object %s exceeds %d bytes", key, limit)
	}
	return data, nil
}

// DeleteObject removes an object (missing objects are not an error).
func (c *S3Client) DeleteObject(ctx context.Context, key string) error {
	resp, cancel, err := c.do(ctx, http.MethodDelete, key, nil, nil, nil)
	if IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer cancel()
	resp.Body.Close()
	return nil
}

// ListResult is one ListObjectsV2 page set.
type ListResult struct {
	Keys     []ObjectInfo
	Prefixes []string
}

// ObjectInfo describes a listed object.
type ObjectInfo struct {
	Key  string
	Size int64
}

// List lists keys below prefix (all pages, at most maxKeys entries).
// With delimiter "/" common prefixes are returned instead of nested keys.
func (c *S3Client) List(ctx context.Context, prefix, delimiter string, maxKeys int) (ListResult, error) {
	var out ListResult
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if delimiter != "" {
			q.Set("delimiter", delimiter)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, cancel, err := c.do(ctx, http.MethodGet, "", q, nil, nil)
		if err != nil {
			return out, err
		}
		var page struct {
			Contents []struct {
				Key  string `xml:"Key"`
				Size int64  `xml:"Size"`
			} `xml:"Contents"`
			CommonPrefixes []struct {
				Prefix string `xml:"Prefix"`
			} `xml:"CommonPrefixes"`
			IsTruncated           bool   `xml:"IsTruncated"`
			NextContinuationToken string `xml:"NextContinuationToken"`
		}
		err = xml.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&page)
		resp.Body.Close()
		cancel()
		if err != nil {
			return out, fmt.Errorf("s3 list: %w", err)
		}
		for _, o := range page.Contents {
			out.Keys = append(out.Keys, ObjectInfo{Key: o.Key, Size: o.Size})
		}
		for _, p := range page.CommonPrefixes {
			out.Prefixes = append(out.Prefixes, p.Prefix)
		}
		if len(out.Keys)+len(out.Prefixes) >= maxKeys {
			return out, nil
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return out, nil
		}
		token = page.NextContinuationToken
	}
}

// MultipartUpload is an io.WriteCloser that uploads parts of PartSize bytes.
// Close completes the upload; Abort discards it.
type MultipartUpload struct {
	c        *S3Client
	ctx      context.Context
	key      string
	uploadID string
	partSize int
	buf      []byte
	parts    []completedPart
	written  int64
	err      error
	done     bool
}

type completedPart struct {
	XMLName    xml.Name `xml:"Part"`
	PartNumber int      `xml:"PartNumber"`
	ETag       string   `xml:"ETag"`
}

// NewMultipartUpload starts a multipart upload.
func (c *S3Client) NewMultipartUpload(ctx context.Context, key string, partSize int) (*MultipartUpload, error) {
	resp, cancel, err := c.do(ctx, http.MethodPost, key, url.Values{"uploads": {""}}, nil, nil)
	if err != nil {
		return nil, err
	}
	defer cancel()
	defer resp.Body.Close()
	var r struct {
		UploadID string `xml:"UploadId"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&r); err != nil || r.UploadID == "" {
		return nil, fmt.Errorf("s3 initiate multipart upload: invalid response")
	}
	return &MultipartUpload{c: c, ctx: ctx, key: key, uploadID: r.UploadID, partSize: partSize, buf: make([]byte, 0, partSize)}, nil
}

// Written returns the number of bytes written so far.
func (m *MultipartUpload) Written() int64 { return m.written }

// Write implements io.Writer.
func (m *MultipartUpload) Write(p []byte) (int, error) {
	if m.err != nil {
		return 0, m.err
	}
	n := 0
	for len(p) > 0 {
		k := copy(m.buf[len(m.buf):m.partSize], p)
		m.buf = m.buf[:len(m.buf)+k]
		p = p[k:]
		n += k
		if len(m.buf) == m.partSize {
			if err := m.uploadPart(); err != nil {
				m.err = err
				return n, err
			}
		}
	}
	m.written += int64(n)
	return n, nil
}

func (m *MultipartUpload) uploadPart() error {
	num := len(m.parts) + 1
	if num > 10000 {
		return errors.New("s3: more than 10000 parts; increase backups.part_size")
	}
	q := url.Values{"partNumber": {strconv.Itoa(num)}, "uploadId": {m.uploadID}}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		resp, cancel, err := m.c.do(m.ctx, http.MethodPut, m.key, q, m.buf, nil)
		if err == nil {
			etag := resp.Header.Get("ETag")
			resp.Body.Close()
			cancel()
			m.parts = append(m.parts, completedPart{PartNumber: num, ETag: etag})
			m.buf = m.buf[:0]
			return nil
		}
		lastErr = err
		if m.ctx.Err() != nil {
			return m.ctx.Err()
		}
		var se *S3Error
		if errors.As(err, &se) && se.Status < 500 {
			break
		}
		time.Sleep(time.Duration(attempt+1) * time.Second)
	}
	return lastErr
}

// Close uploads the last part and completes the upload.
func (m *MultipartUpload) Close() error {
	if m.done {
		return m.err
	}
	m.done = true
	if m.err != nil {
		m.Abort()
		return m.err
	}
	if len(m.buf) > 0 || len(m.parts) == 0 {
		if err := m.uploadPart(); err != nil {
			m.err = err
			m.Abort()
			return err
		}
	}
	type complete struct {
		XMLName xml.Name        `xml:"CompleteMultipartUpload"`
		Parts   []completedPart `xml:"Part"`
	}
	body, _ := xml.Marshal(complete{Parts: m.parts})
	resp, cancel, err := m.c.do(m.ctx, http.MethodPost, m.key, url.Values{"uploadId": {m.uploadID}}, body, http.Header{"Content-Type": {"application/xml"}})
	if err != nil {
		m.err = err
		m.Abort()
		return err
	}
	defer cancel()
	defer resp.Body.Close()
	// S3 may answer 200 with an error document.
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if bytes.Contains(data, []byte("<Error>")) {
		var e struct {
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		}
		_ = xml.Unmarshal(data, &e)
		m.err = &S3Error{Status: resp.StatusCode, Code: e.Code, Message: truncateStr(e.Message, 256)}
		return m.err
	}
	return nil
}

// Abort discards the upload (best effort, independent of the caller's
// possibly canceled context).
func (m *MultipartUpload) Abort() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, c2, err := m.c.do(ctx, http.MethodDelete, m.key, url.Values{"uploadId": {m.uploadID}}, nil, nil)
	if err == nil {
		resp.Body.Close()
		c2()
	}
	m.done = true
}
