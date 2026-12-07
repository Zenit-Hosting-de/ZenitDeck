package backups

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeS3 is a minimal path-style S3 server (one bucket) for tests: PUT/GET/
// DELETE objects, multipart uploads and ListObjectsV2 with delimiter. It
// checks that every request carries a SigV4 Authorization header with the
// expected access key (signatures themselves are covered by the AWS test
// vector in s3_test.go).
type fakeS3 struct {
	t         *testing.T
	bucket    string
	accessKey string
	mu        sync.Mutex
	objects   map[string][]byte
	uploads   map[string]map[int][]byte
	nextID    int
	srv       *httptest.Server
	seenAuth  []string
}

func newFakeS3(t *testing.T) *fakeS3 {
	f := &fakeS3{t: t, bucket: "backups", accessKey: "AKIDEXAMPLE", objects: map[string][]byte{}, uploads: map[string]map[int][]byte{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeS3) endpoint() string { return f.srv.URL }

func (f *fakeS3) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k := range f.objects {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (f *fakeS3) get(k string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.objects[k]
}

func (f *fakeS3) set(k string, v []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[k] = v
}

func s3err(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
}

func (f *fakeS3) serve(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential="+f.accessKey+"/") || r.Header.Get("x-amz-content-sha256") == "" {
		s3err(w, 403, "AccessDenied")
		return
	}
	f.mu.Lock()
	f.seenAuth = append(f.seenAuth, auth)
	f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(p, "/")
	if bucket != f.bucket {
		s3err(w, 404, "NoSuchBucket")
		return
	}
	q := r.URL.Query()
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && key == "" && q.Get("list-type") == "2":
		f.list(w, q.Get("prefix"), q.Get("delimiter"))
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.nextID++
		id := "up" + strconv.Itoa(f.nextID)
		f.uploads[id] = map[int][]byte{}
		fmt.Fprintf(w, "<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>", id)
	case r.Method == http.MethodPut && q.Has("uploadId"):
		parts, ok := f.uploads[q.Get("uploadId")]
		if !ok {
			s3err(w, 404, "NoSuchUpload")
			return
		}
		n, _ := strconv.Atoi(q.Get("partNumber"))
		parts[n] = body
		w.Header().Set("ETag", fmt.Sprintf(`"etag-%d"`, n))
	case r.Method == http.MethodPost && q.Has("uploadId"):
		parts, ok := f.uploads[q.Get("uploadId")]
		if !ok {
			s3err(w, 404, "NoSuchUpload")
			return
		}
		var c struct {
			Parts []struct {
				N int `xml:"PartNumber"`
			} `xml:"Part"`
		}
		if err := xml.Unmarshal(body, &c); err != nil {
			s3err(w, 400, "MalformedXML")
			return
		}
		var all []byte
		for i, p := range c.Parts {
			if p.N != i+1 {
				s3err(w, 400, "InvalidPartOrder")
				return
			}
			all = append(all, parts[p.N]...)
		}
		f.objects[key] = all
		delete(f.uploads, q.Get("uploadId"))
		fmt.Fprint(w, "<CompleteMultipartUploadResult></CompleteMultipartUploadResult>")
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		delete(f.uploads, q.Get("uploadId"))
		w.WriteHeader(204)
	case r.Method == http.MethodPut:
		f.objects[key] = body
	case r.Method == http.MethodGet:
		v, ok := f.objects[key]
		if !ok {
			s3err(w, 404, "NoSuchKey")
			return
		}
		w.Write(v)
	case r.Method == http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(204)
	default:
		s3err(w, 400, "Unsupported")
	}
}

func (f *fakeS3) list(w http.ResponseWriter, prefix, delim string) {
	var keys []string
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	type content struct {
		Key  string `xml:"Key"`
		Size int    `xml:"Size"`
	}
	type cp struct {
		Prefix string `xml:"Prefix"`
	}
	var res struct {
		XMLName        xml.Name  `xml:"ListBucketResult"`
		Contents       []content `xml:"Contents"`
		CommonPrefixes []cp      `xml:"CommonPrefixes"`
		IsTruncated    bool      `xml:"IsTruncated"`
	}
	seen := map[string]bool{}
	for _, k := range keys {
		rest := strings.TrimPrefix(k, prefix)
		if delim != "" {
			if i := strings.Index(rest, delim); i >= 0 {
				p := prefix + rest[:i+len(delim)]
				if !seen[p] {
					seen[p] = true
					res.CommonPrefixes = append(res.CommonPrefixes, cp{Prefix: p})
				}
				continue
			}
		}
		res.Contents = append(res.Contents, content{Key: k, Size: len(f.objects[k])})
	}
	out, _ := xml.Marshal(res)
	w.Write(out)
}

var _ = url.Values{}
