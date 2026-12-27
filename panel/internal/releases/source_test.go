package releases

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/textutil"
)

func TestCheckRedirect(t *testing.T) {
	mustReq := func(raw string, hdrs map[string]string) *http.Request {
		t.Helper()
		r, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range hdrs {
			r.Header.Set(k, v)
		}
		return r
	}
	sensHdrs := map[string]string{
		"Authorization":       "Bearer secret",
		"Proxy-Authorization": "Basic secret",
		"Cookie":              "sid=secret",
		"Cookie2":             "old=secret",
		"X-Api-Key":           "key",
		"X-Auth-Token":        "tok",
		"Private-Token":       "priv",
		"Accept":              "application/octet-stream",
		"User-Agent":          "test",
	}

	t.Run("https to http downgrade refused", func(t *testing.T) {
		err := checkRedirect(
			mustReq("http://example.com/file.tar.gz", nil),
			[]*http.Request{mustReq("https://example.com/start", nil)},
		)
		if err == nil || !strings.Contains(err.Error(), "downgrade") || !strings.Contains(err.Error(), "non-https") {
			t.Fatalf("err = %v, want downgrade/non-https error", err)
		}
	})

	for _, raw := range []string{"ftp://example.com/a", "file:///etc/passwd", "gopher://example.com/", "https:///no-host"} {
		t.Run("reject "+raw, func(t *testing.T) {
			err := checkRedirect(mustReq(raw, nil), []*http.Request{mustReq("https://example.com/start", nil)})
			if err == nil {
				t.Fatalf("expected error for %s", raw)
			}
		})
	}

	t.Run("cap at maxRedirects", func(t *testing.T) {
		via5 := make([]*http.Request, maxRedirects)
		for i := range via5 {
			via5[i] = mustReq(fmt.Sprintf("https://example.com/%d", i), nil)
		}
		if err := checkRedirect(mustReq("https://example.com/5", nil), via5); err != nil {
			t.Fatalf("5th redirect rejected: %v", err)
		}
		via6 := append(append([]*http.Request(nil), via5...), mustReq("https://example.com/5", nil))
		if err := checkRedirect(mustReq("https://example.com/6", nil), via6); err == nil || !strings.Contains(err.Error(), "too many redirects") {
			t.Fatalf("6th redirect err = %v, want too many redirects", err)
		}
	})

	t.Run("same origin preserves headers", func(t *testing.T) {
		req := mustReq("https://example.com:443/next", sensHdrs)
		err := checkRedirect(req, []*http.Request{mustReq("https://example.com/start", nil)})
		if err != nil {
			t.Fatal(err)
		}
		for k, want := range sensHdrs {
			if got := req.Header.Get(k); got != want {
				t.Errorf("header %s = %q, want %q", k, got, want)
			}
		}
	})

	for _, target := range []string{
		"https://cdn.example.com/file",
		"https://example.com:8443/file",
		"https://other.example/file",
	} {
		t.Run("cross origin strips sensitive headers "+target, func(t *testing.T) {
			req := mustReq(target, sensHdrs)
			// Include a non-canonical header key directly in the map as well.
			req.Header["authorization"] = []string{"Bearer raw"}
			err := checkRedirect(req, []*http.Request{mustReq("https://example.com/start", nil)})
			if err != nil {
				t.Fatal(err)
			}
			for _, k := range sensitiveHeaders {
				if v := req.Header.Get(k); v != "" {
					t.Errorf("sensitive header %s leaked: %q", k, v)
				}
			}
			for k := range req.Header {
				if k == "authorization" {
					t.Errorf("non-canonical authorization header leaked")
				}
			}
			if req.Header.Get("Accept") != "application/octet-stream" || req.Header.Get("User-Agent") != "test" {
				t.Errorf("benign headers lost: %+v", req.Header)
			}
		})
	}

	t.Run("A to B to A strips sensitive headers", func(t *testing.T) {
		req := mustReq("https://a.example/final", sensHdrs)
		via := []*http.Request{
			mustReq("https://a.example/start", nil),
			mustReq("https://b.example/hop", nil),
		}
		if err := checkRedirect(req, via); err != nil {
			t.Fatal(err)
		}
		for _, k := range sensitiveHeaders {
			if v := req.Header.Get(k); v != "" {
				t.Errorf("sensitive header %s leaked on A->B->A: %q", k, v)
			}
		}
	})

	t.Run("nil request url rejected", func(t *testing.T) {
		if err := checkRedirect(&http.Request{}, nil); err == nil {
			t.Fatal("expected error for nil URL")
		}
	})
}

func TestFetchRedirectsAndHeaders(t *testing.T) {
	var gotMu sync.Mutex
	var gotHeaders http.Header
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMu.Lock()
		gotHeaders = r.Header.Clone()
		gotMu.Unlock()
		_, _ = w.Write([]byte("ok"))
	}))
	defer target.Close()

	var sameOriginHeaders http.Header
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cross":
			http.Redirect(w, r, target.URL+"/file", http.StatusFound)
		case "/same":
			http.Redirect(w, r, "/same-final", http.StatusFound)
		case "/same-final":
			gotMu.Lock()
			sameOriginHeaders = r.Header.Clone()
			gotMu.Unlock()
			_, _ = w.Write([]byte("ok"))
		case "/ftp":
			http.Redirect(w, r, "ftp://example.invalid/file", http.StatusFound)
		case "/hop/0", "/hop/1", "/hop/2", "/hop/3", "/hop/4", "/hop/5":
			var n int
			_, _ = fmt.Sscanf(r.URL.Path, "/hop/%d", &n)
			http.Redirect(w, r, fmt.Sprintf("/hop/%d", n+1), http.StatusFound)
		case "/hop/6":
			_, _ = w.Write([]byte("done"))
		case "/five":
			http.Redirect(w, r, "/hop/2", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	// Trust both local test servers explicitly.
	pool := x509.NewCertPool()
	pool.AddCert(origin.Certificate())
	pool.AddCert(target.Certificate())
	tr := origin.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig.RootCAs = pool
	hdrs := http.Header{
		"Authorization":       {"Bearer topsecret"},
		"Proxy-Authorization": {"Basic topsecret"},
		"Cookie":              {"session=topsecret"},
		"Cookie2":             {"old=topsecret"},
		"X-Api-Key":           {"apikey"},
		"X-Auth-Token":        {"authtoken"},
		"Private-Token":       {"privtoken"},
		"Accept":              {"*/*"},
	}

	tmp := t.TempDir()
	path, err := fetch(context.Background(), origin.URL+"/cross", tmp, FetchOptions{
		Client: &http.Client{Transport: tr},
	}, hdrs)
	if err != nil {
		t.Fatalf("cross-origin https redirect failed: %v", err)
	}
	_ = os.Remove(path)

	gotMu.Lock()
	h := gotHeaders
	gotMu.Unlock()
	for _, k := range sensitiveHeaders {
		if v := h.Get(k); v != "" {
			t.Errorf("cross-origin redirect leaked %s: %q", k, v)
		}
	}
	if h.Get("Accept") != "*/*" {
		t.Errorf("expected benign Accept header preserved, got %q", h.Get("Accept"))
	}

	// Same-origin redirect preserves headers end-to-end.
	path, err = fetch(context.Background(), origin.URL+"/same", tmp, FetchOptions{
		Client: &http.Client{Transport: tr},
	}, hdrs)
	if err != nil {
		t.Fatalf("same-origin https redirect failed: %v", err)
	}
	_ = os.Remove(path)
	gotMu.Lock()
	sh := sameOriginHeaders
	gotMu.Unlock()
	if sh.Get("Authorization") != "Bearer topsecret" || sh.Get("Accept") != "*/*" {
		t.Errorf("same-origin redirect did not preserve headers: %+v", sh)
	}

	// 5 redirects succeed (/five -> /hop/2 -> /hop/3 -> /hop/4 -> /hop/5 -> /hop/6).
	if p, err := Fetch(context.Background(), origin.URL+"/five", tmp, FetchOptions{Client: origin.Client()}); err != nil {
		t.Fatalf("5 redirects failed: %v", err)
	} else {
		_ = os.Remove(p)
	}
	// 6 redirects fail (/hop/0 -> ... -> /hop/6).
	if _, err := Fetch(context.Background(), origin.URL+"/hop/0", tmp, FetchOptions{Client: origin.Client()}); err == nil || !strings.Contains(err.Error(), "too many redirects") {
		t.Fatalf("6 redirects err = %v, want too many redirects", err)
	}
	// Unsupported scheme redirect fails.
	if _, err := Fetch(context.Background(), origin.URL+"/ftp", tmp, FetchOptions{Client: origin.Client()}); err == nil || !strings.Contains(err.Error(), "non-https") {
		t.Fatalf("ftp redirect err = %v, want non-https", err)
	}
	// Existing CheckRedirect on injected client is still honored.
	custom := origin.Client()
	custom.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if _, err := Fetch(context.Background(), origin.URL+"/five", tmp, FetchOptions{Client: custom}); err == nil || !strings.Contains(err.Error(), "HTTP 302") {
		t.Fatalf("custom CheckRedirect err = %v, want HTTP 302", err)
	}
	// Client with nil Transport gets the SSRF-safe transport and blocks 127.0.0.1.
	if _, err := Fetch(context.Background(), origin.URL+"/five", tmp, FetchOptions{Client: &http.Client{Timeout: 5 * time.Second}}); err == nil || !strings.Contains(err.Error(), "non-public address") {
		t.Fatalf("nil transport fetch to loopback err = %v, want non-public address", err)
	}
}

func TestIsBlockedIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "127.255.255.254", "::1", "::1%lo",
		"169.254.169.254", "169.254.0.1", "fe80::1", "fe80::1%eth0",
		"10.0.0.1", "172.16.0.1", "172.31.255.254", "192.168.1.1",
		"fc00::1", "fd12:3456:789a::1",
		"100.64.0.1", "100.127.255.254",
		"0.0.0.0", "0.1.2.3", "::",
		"224.0.0.1", "239.255.255.250", "ff01::1", "ff02::1", "ff05::1",
		"240.0.0.1", "255.255.255.255",
		"192.0.0.1", "198.18.0.1",
		"::ffff:127.0.0.1", "::ffff:10.0.0.1", "::ffff:169.254.169.254",
		"::ffff:192.168.1.1", "::ffff:100.64.0.1", "::ffff:93.184.216.34",
		"::127.0.0.1",
		"64:ff9b::127.0.0.1", "64:ff9b::169.254.169.254", "64:ff9b:1::1",
	}
	for _, s := range blocked {
		if !isBlockedIP(netip.MustParseAddr(s)) {
			t.Errorf("isBlockedIP(%s) = false, want true", s)
		}
	}
	if !isBlockedIP(netip.Addr{}) {
		t.Error("isBlockedIP(invalid) = false, want true")
	}

	allowed := []string{
		"1.1.1.1", "8.8.8.8", "93.184.216.34",
		"100.63.255.255", "100.128.0.0",
		"2606:2800:220:1:248:1893:25c8:1946",
		"64:ff9b::93.184.216.34",
	}
	for _, s := range allowed {
		if isBlockedIP(netip.MustParseAddr(s)) {
			t.Errorf("isBlockedIP(%s) = true, want false", s)
		}
	}
}

func TestSafeDialContext(t *testing.T) {
	baseDialer := &net.Dialer{Timeout: time.Second}

	t.Run("literal blocked without lookup", func(t *testing.T) {
		called := false
		dial := safeDialContext(baseDialer, func(context.Context, string, string) ([]netip.Addr, error) {
			called = true
			return nil, errors.New("should not be called")
		})
		for _, addr := range []string{"127.0.0.1:443", "[::1]:443", "[::ffff:127.0.0.1]:443", "169.254.169.254:443"} {
			if _, err := dial(context.Background(), "tcp", addr); err == nil || !strings.Contains(err.Error(), "non-public address") {
				t.Errorf("dial(%s) err = %v, want non-public address", addr, err)
			}
		}
		if called {
			t.Fatal("lookup called for IP literals")
		}
	})

	t.Run("mixed public and private DNS answer rejected", func(t *testing.T) {
		dial := safeDialContext(baseDialer, func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("10.0.0.1")}, nil
		})
		if _, err := dial(context.Background(), "tcp", "mixed.example:443"); err == nil || !strings.Contains(err.Error(), "non-public address") {
			t.Fatalf("err = %v, want non-public address", err)
		}
	})

	t.Run("empty DNS answer rejected", func(t *testing.T) {
		dial := safeDialContext(baseDialer, func(context.Context, string, string) ([]netip.Addr, error) {
			return nil, nil
		})
		if _, err := dial(context.Background(), "tcp", "empty.example:443"); err == nil || !strings.Contains(err.Error(), "no addresses") {
			t.Fatalf("err = %v, want no addresses", err)
		}
	})

	t.Run("lookup error propagated", func(t *testing.T) {
		sentinel := errors.New("dns boom")
		dial := safeDialContext(baseDialer, func(context.Context, string, string) ([]netip.Addr, error) {
			return nil, sentinel
		})
		if _, err := dial(context.Background(), "tcp", "err.example:443"); !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want dns boom", err)
		}
	})

	t.Run("public IP reaches dialer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		dial := safeDialContext(baseDialer, func(_ context.Context, network, host string) ([]netip.Addr, error) {
			if network != "ip4" || host != "pub.example" {
				t.Errorf("unexpected lookup(%q, %q)", network, host)
			}
			cancel() // stop DialContext immediately without network I/O
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		})
		if _, err := dial(ctx, "tcp4", "pub.example:443"); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled from dialer", err)
		}
	})
}

func TestFetchBoundedReadAndCleanup(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/chunked":
			flusher, _ := w.(http.Flusher)
			for range 10 {
				_, _ = w.Write(bytes.Repeat([]byte("a"), 1024))
				if flusher != nil {
					flusher.Flush()
				}
			}
		case "/fixed":
			w.Header().Set("Content-Length", "4096")
			_, _ = w.Write(bytes.Repeat([]byte("b"), 4096))
		case "/cancel":
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write(bytes.Repeat([]byte("c"), 512))
			if flusher != nil {
				flusher.Flush()
			}
			<-r.Context().Done()
		case "/badgz":
			_, _ = w.Write([]byte("not gzip data"))
		}
	}))
	defer srv.Close()

	for _, tt := range []struct {
		name    string
		path    string
		max     int64
		cancel  bool
		wantErr string
	}{
		{"chunked exceeds max", "/chunked", 2048, false, "exceeds 2048"},
		{"fixed content-length exceeds max", "/fixed", 2048, false, "exceeds 2048"},
		{"canceled mid-stream", "/cancel", 1 << 20, true, "canceled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancel {
				time.AfterFunc(20*time.Millisecond, cancel)
			}
			_, err := Fetch(ctx, srv.URL+tt.path, dir, FetchOptions{Client: srv.Client(), MaxBytes: tt.max})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if ents, _ := os.ReadDir(dir); len(ents) != 0 {
				t.Fatalf("temp file leaked: %v", ents)
			}
		})
	}

	// PrepareSource removes temp dirs automatically on error even without calling cleanup.
	for _, src := range []string{
		strings.Replace(srv.URL, "https://", "HTTP://", 1) + "/badgz",
		strings.Replace(srv.URL, "https://", "HTTPS://", 1) + "/badgz",
		srv.URL + "/missing",
		srv.URL + "/badgz",
	} {
		t.Run("PrepareSource auto-cleanup "+src, func(t *testing.T) {
			tmp := t.TempDir()
			_, _, err := PrepareSource(context.Background(), src, tmp, FetchOptions{Client: srv.Client()})
			if err == nil {
				t.Fatal("expected error")
			}
			if ents, _ := os.ReadDir(tmp); len(ents) != 0 {
				t.Fatalf("temp dir leaked: %v", ents)
			}
		})
	}

	// Local corrupt archive auto-cleans temp dir too.
	badFile := filepath.Join(t.TempDir(), "bad.tar.gz")
	writeFile(t, badFile, []byte("not gzip"))
	tmp := t.TempDir()
	if _, _, err := PrepareSource(context.Background(), badFile, tmp, FetchOptions{}); err == nil {
		t.Fatal("expected error for bad local archive")
	}
	if ents, _ := os.ReadDir(tmp); len(ents) != 0 {
		t.Fatalf("local archive temp dir leaked: %v", ents)
	}
}

func TestExtractArchiveBounds(t *testing.T) {
	t.Run("too many entries", func(t *testing.T) {
		data := makeTarGz(t, []tarEntry{
			{name: "a", typ: tar.TypeReg, body: "1"},
			{name: "b", typ: tar.TypeReg, body: "2"},
			{name: "c", typ: tar.TypeReg, body: "3"},
		})
		if err := extractArchive(bytes.NewReader(data), t.TempDir(), 2, 100, 100, 1<<20); err == nil || !strings.Contains(err.Error(), "more than 2 entries") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("single file too large", func(t *testing.T) {
		data := makeTarGz(t, []tarEntry{{name: "a", typ: tar.TypeReg, body: "123456"}})
		if err := extractArchive(bytes.NewReader(data), t.TempDir(), 10, 100, 5, 1<<20); err == nil || !strings.Contains(err.Error(), "out of range") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("total size exceeded", func(t *testing.T) {
		data := makeTarGz(t, []tarEntry{
			{name: "a", typ: tar.TypeReg, body: "12345"},
			{name: "b", typ: tar.TypeReg, body: "12345"},
		})
		if err := extractArchive(bytes.NewReader(data), t.TempDir(), 10, 8, 10, 1<<20); err == nil || !strings.Contains(err.Error(), "exceeds 8 bytes") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("decompressed gzip limit exceeded", func(t *testing.T) {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		body := bytes.Repeat([]byte{0}, 8192)
		_ = tw.WriteHeader(&tar.Header{Name: "a", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))})
		_, _ = tw.Write(body)
		_ = tw.Close()
		_ = gz.Close()
		dir := t.TempDir()
		if err := extractArchive(bytes.NewReader(buf.Bytes()), dir, 10, 1<<20, 1<<20, 2048); err == nil || !strings.Contains(err.Error(), "decompressed bytes") {
			t.Fatalf("err = %v", err)
		}
		if ents, _ := os.ReadDir(dir); len(ents) != 0 {
			t.Fatalf("partial file left after failed extract: %v", ents)
		}
	})
}

func TestSanitizedErrorsAndMetadata(t *testing.T) {
	dirty := "v1\x00\xff\xfe" + strings.Repeat("x", 300)
	checkClean := func(t *testing.T, label, s string) {
		t.Helper()
		if !textutil.IsClean(s) || !utf8.ValidString(s) {
			t.Errorf("%s is not clean UTF-8 without NUL: %q", label, s)
		}
	}

	if _, err := NormalizeFingerprint(dirty); err == nil {
		t.Fatal("expected fingerprint error")
	} else {
		checkClean(t, "NormalizeFingerprint", err.Error())
	}

	sumsLine := strings.Repeat("ab", 32) + "  bad\x00\xffname\n"
	if _, err := ParseSums([]byte(sumsLine)); err == nil {
		t.Fatal("expected ParseSums error")
	} else {
		checkClean(t, "ParseSums", err.Error())
	}

	if _, err := Fetch(context.Background(), "https://user:supersecret@example.invalid/\xff\xfe", t.TempDir(), FetchOptions{}); err == nil {
		t.Fatal("expected Fetch error")
	} else {
		checkClean(t, "Fetch", err.Error())
		if strings.Contains(err.Error(), "supersecret") {
			t.Errorf("Fetch error leaked password: %v", err)
		}
	}
	if got := cleanURL(&url.URL{Scheme: "https", User: url.UserPassword("u", "pw"), Host: "example.invalid", Path: "/\xff"}); !textutil.IsClean(got) || strings.Contains(got, "pw") {
		t.Errorf("cleanURL = %q", got)
	}

	dir := t.TempDir()
	k := newKey(t)
	makeRelease(t, dir, k, "v1.0.0", "a")
	writeFile(t, filepath.Join(dir, AgentDir, LatestFile), []byte("v1.0.0\x00\xff\xfe"+strings.Repeat("z", 300)))
	if _, err := ResolveAgentVersion(dir, ""); err == nil {
		t.Fatal("expected ResolveAgentVersion to reject dirty agent/latest")
	} else {
		checkClean(t, "ResolveAgentVersion", err.Error())
	}
	if _, err := ResolveAgentVersion(dir, "v1\x00.0"); err == nil {
		t.Fatal("expected ResolveAgentVersion to reject NUL version")
	} else {
		checkClean(t, "ResolveAgentVersion arg", err.Error())
	}
	st, err := Inspect(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.LatestErr == nil {
		t.Fatal("expected Inspect LatestErr for dirty agent/latest")
	}
	checkClean(t, "Inspect LatestErr", st.LatestErr.Error())
	checkClean(t, "Inspect String", st.String())

	src := t.TempDir()
	makeRelease(t, src, k, "v1.1.0", "b")
	res, err := Import(src, ImportOptions{Dest: dir, Latest: LatestKeep})
	if err != nil {
		t.Fatal(err)
	}
	checkClean(t, "ImportResult.Latest", res.Latest)
	if len(res.Latest) > maxErrValueLen {
		t.Errorf("ImportResult.Latest not bounded: len=%d", len(res.Latest))
	}
	if _, err := Import(src, ImportOptions{Dest: dir, Versions: []string{dirty}}); err == nil {
		t.Fatal("expected Import Versions error")
	} else {
		checkClean(t, "Import Versions", err.Error())
	}
	if _, err := Import(src, ImportOptions{Dest: dir, Latest: dirty}); err == nil {
		t.Fatal("expected Import Latest error")
	} else {
		checkClean(t, "Import Latest", err.Error())
	}

	tarData := makeTarGz(t, []tarEntry{{name: "/abs\xff\xfe", typ: tar.TypeReg, body: "x"}})
	if err := ExtractArchive(bytes.NewReader(tarData), t.TempDir()); err == nil {
		t.Fatal("expected ExtractArchive error")
	} else {
		checkClean(t, "ExtractArchive", err.Error())
	}
}

func TestHelpersConcurrentRace(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				_ = isBlockedIP(netip.MustParseAddr("127.0.0.1"))
				_ = isBlockedIP(netip.MustParseAddr("93.184.216.34"))
				_ = isBlockedIP(netip.MustParseAddr("::ffff:10.0.0.1"))
				p, err := Fetch(context.Background(), srv.URL, t.TempDir(), FetchOptions{Client: srv.Client(), MaxBytes: 64})
				if err != nil {
					t.Errorf("Fetch: %v", err)
					return
				}
				_ = os.Remove(p)
			}
		}()
	}
	wg.Wait()
}

func TestNewSafeTransportDisablesProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:8888")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:8888")
	tr := newSafeTransport()
	if tr.Proxy != nil {
		t.Fatal("newSafeTransport must set Proxy to nil so env proxies cannot bypass safeDialContext")
	}
}
