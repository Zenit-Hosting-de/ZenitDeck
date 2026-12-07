package backups

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestSigV4Vector checks the signer against the example "GET Object" of the
// AWS documentation (Signature Version 4, header-based authentication).
func TestSigV4Vector(t *testing.T) {
	ep, _ := url.Parse("https://s3.amazonaws.com")
	c := NewS3Client(ep, "examplebucket", "us-east-1", "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", false, nil)
	req, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	c.sign(req, emptySHA256, time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC), "range")
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("signature mismatch\n got %s\nwant %s", got, want)
	}
}

func TestAWSEscape(t *testing.T) {
	cases := []struct{ in, slash, noSlash string }{
		{"a/b c", "a/b%20c", "a%2Fb%20c"},
		{"x!*'()~", "x%21%2A%27%28%29~", "x%21%2A%27%28%29~"},
		{"ä", "%C3%A4", "%C3%A4"},
	}
	for _, tc := range cases {
		if got := awsEscape(tc.in, true); got != tc.slash {
			t.Errorf("awsEscape(%q,true) = %q, want %q", tc.in, got, tc.slash)
		}
		if got := awsEscape(tc.in, false); got != tc.noSlash {
			t.Errorf("awsEscape(%q,false) = %q, want %q", tc.in, got, tc.noSlash)
		}
	}
}

func testS3Client(t *testing.T, f *fakeS3) *S3Client {
	ep, err := ParseEndpoint(f.endpoint(), true)
	if err != nil {
		t.Fatal(err)
	}
	return NewS3Client(ep, f.bucket, "", f.accessKey, "very-secret-key", true, nil)
}

func TestS3MultipartRoundtrip(t *testing.T) {
	f := newFakeS3(t)
	c := testS3Client(t, f)
	ctx := context.Background()
	data := make([]byte, 10_000)
	_, _ = rand.Read(data)
	for _, partSize := range []int{1000, 3333, 20000} {
		up, err := c.NewMultipartUpload(ctx, "dir/obj with space", partSize)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := up.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := up.Close(); err != nil {
			t.Fatal(err)
		}
		rc, err := c.GetObject(ctx, "dir/obj with space")
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(rc)
		rc.Close()
		if !bytes.Equal(got, data) {
			t.Fatalf("part size %d: mismatch", partSize)
		}
	}
	if err := c.PutObject(ctx, "dir/a", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := c.PutObject(ctx, "dir/sub/b", []byte("y")); err != nil {
		t.Fatal(err)
	}
	lr, err := c.List(ctx, "dir/", "/", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(lr.Keys) != 2 || len(lr.Prefixes) != 1 || lr.Prefixes[0] != "dir/sub/" {
		t.Fatalf("unexpected list %+v", lr)
	}
	if err := c.DeleteObject(ctx, "dir/a"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetSmall(ctx, "dir/a", 10); !IsNotFound(err) {
		t.Fatalf("expected not found, got %v", err)
	}
	if _, err := c.GetSmall(ctx, "dir/obj with space", 10); err == nil {
		t.Fatal("size limit not enforced")
	}
}

func TestS3ErrorsDoNotLeakSecret(t *testing.T) {
	f := newFakeS3(t)
	c := testS3Client(t, f)
	f.accessKey = "OTHERKEY" // every request is denied
	_, err := c.GetSmall(context.Background(), "x", 10)
	if err == nil || strings.Contains(err.Error(), "very-secret-key") {
		t.Fatalf("unexpected error %v", err)
	}
	if !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("missing S3 code: %v", err)
	}
}

func TestParseEndpoint(t *testing.T) {
	cases := []struct {
		in        string
		allowHTTP bool
		ok        bool
	}{
		{"https://s3.eu-central-1.amazonaws.com", false, true},
		{"https://minio.local:9000", false, true},
		{"https://10.0.0.5:9000/", false, true},
		{"http://minio.local:9000", false, false},
		{"http://minio.local:9000", true, true},
		{"ftp://x", true, false},
		{"https://user:pw@host", false, false},
		{"https://host/path", false, false},
		{"https://host?x=1", false, false},
		{"https://ho_st", false, false},
		{"", false, false},
	}
	for _, tc := range cases {
		_, err := ParseEndpoint(tc.in, tc.allowHTTP)
		if (err == nil) != tc.ok {
			t.Errorf("ParseEndpoint(%q, %v) err=%v, want ok=%v", tc.in, tc.allowHTTP, err, tc.ok)
		}
	}
}
