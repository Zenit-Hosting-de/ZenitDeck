package web

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientIPMiddleware(t *testing.T) {
	tests := []struct {
		name    string
		trusted []string
		remote  string
		xffs    []string
		want    string
	}{
		{"direct", nil, "1.2.3.4:5000", nil, "1.2.3.4"},
		{"untrusted proxy ignored", nil, "1.2.3.4:5000", []string{"9.9.9.9"}, "1.2.3.4"},
		{"untrusted proxy ignores multiple headers", nil, "1.2.3.4:5000", []string{"6.6.6.6", "9.9.9.9"}, "1.2.3.4"},
		{"trusted proxy", []string{"10.0.0.1"}, "10.0.0.1:5000", []string{"9.9.9.9"}, "9.9.9.9"},
		{"spoofed left entry", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"6.6.6.6, 9.9.9.9, 10.0.0.2"}, "9.9.9.9"},
		{"spoofed first header overridden by second header", []string{"10.0.0.1"}, "10.0.0.1:5000", []string{"6.6.6.6", "9.9.9.9"}, "9.9.9.9"},
		{"multi-hop trusted proxy chain across headers", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"6.6.6.6", "9.9.9.9", "10.0.0.2"}, "9.9.9.9"},
		{"multi-hop mixed comma and separate headers", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"6.6.6.6, 9.9.9.9", "10.0.0.2, 10.0.0.3"}, "9.9.9.9"},
		{"invalid token in second header stops walk", []string{"10.0.0.1"}, "10.0.0.1:5000", []string{"9.9.9.9", "junk"}, "10.0.0.1"},
		{"empty second header stops walk", []string{"10.0.0.1"}, "10.0.0.1:5000", []string{"9.9.9.9", ""}, "10.0.0.1"},
		{"invalid token in earlier header stops walk at trusted hop", []string{"10.0.0.0/8"}, "10.0.0.1:5000", []string{"9.9.9.9, junk", "10.0.0.2"}, "10.0.0.2"},
		{"ipv6 proxy range", []string{"2001:db8::/32"}, "[2001:db8::1]:5000", []string{"2001:db8:1::5, 9.9.9.9"}, "9.9.9.9"},
		{"mapped peer matches ipv4 entry", []string{"10.0.0.1"}, "[::ffff:10.0.0.1]:5000", []string{"9.9.9.9"}, "9.9.9.9"},
		{"mapped peer reported as ipv4", nil, "[::ffff:1.2.3.4]:5000", nil, "1.2.3.4"},
		{"garbage xff stops walk", []string{"10.0.0.1"}, "10.0.0.1:5000", []string{"9.9.9.9, junk"}, "10.0.0.1"},
		{"invalid entry trusts nobody", []string{"10.0.0.300"}, "10.0.0.1:5000", []string{"9.9.9.9"}, "10.0.0.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			h := ClientIPMiddleware(tt.trusted, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = ClientIP(r.Context())
			}))
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tt.remote
			for _, xff := range tt.xffs {
				r.Header.Add("X-Forwarded-For", xff)
			}
			h.ServeHTTP(httptest.NewRecorder(), r)
			if got != tt.want {
				t.Fatalf("got %q want %q", got, tt.want)
			}
		})
	}
}

func TestParseTrustedProxy(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"10.0.0.1", "10.0.0.1/32", false},
		{" 10.0.0.0/8 ", "10.0.0.0/8", false},
		{"10.1.2.3/8", "10.0.0.0/8", false},
		{"2001:db8::1", "2001:db8::1/128", false},
		{"2001:db8::/32", "2001:db8::/32", false},
		{"::ffff:10.0.0.1", "10.0.0.1/32", false},
		{"::ffff:10.0.0.0/104", "10.0.0.0/8", false},
		{"10.0.0.300", "", true},
		{"foo", "", true},
		{"10.0.0.0/33", "", true},
		{"2001:db8::/129", "", true},
		{"fe80::1%eth0", "", true},
		{"", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseTrustedProxy(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && got.String() != tt.want {
				t.Fatalf("got %s, want %s", got, tt.want)
			}
		})
	}
}

func TestSameOrigin(t *testing.T) {
	h := SameOrigin("https://deck.example.org", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	tests := []struct {
		name   string
		method string
		origin string
		want   int
	}{
		{"same origin post", http.MethodPost, "https://deck.example.org", 200},
		{"foreign origin post", http.MethodPost, "https://evil.example", 403},
		{"no origin post", http.MethodPost, "", 200},
		{"foreign origin get", http.MethodGet, "https://evil.example", 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, "/", nil)
			if tt.origin != "" {
				r.Header.Set("Origin", tt.origin)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tt.want {
				t.Fatalf("got %d", w.Code)
			}
		})
	}
}

func TestSameOriginNormalization(t *testing.T) {
	tests := []struct {
		public string
		origin string
		want   int
	}{
		{"https://deck.example.org:443", "https://deck.example.org", 200},
		{"https://Deck.Example.org/panel/", "https://deck.example.org", 200},
		{"http://deck.example.org:80", "http://deck.example.org", 200},
		{"https://deck.example.org:8443", "https://deck.example.org:8443", 200},
		{"https://deck.example.org:8443", "https://deck.example.org", 403},
		{"https://deck.example.org", "http://deck.example.org", 403},
		{"https://deck.example.org", "https://deck.example.org.evil.example", 403},
		{"https://deck.example.org", "null", 403},
		{"https://[2001:db8::1]:443", "https://[2001:db8::1]", 200},
		{"", "https://deck.example.org", 403},
	}
	for _, tt := range tests {
		t.Run(tt.public+" "+tt.origin, func(t *testing.T) {
			h := SameOrigin(tt.public, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r.Header.Set("Origin", tt.origin)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tt.want {
				t.Fatalf("got %d want %d", w.Code, tt.want)
			}
		})
	}
}

func TestSameOriginFetchMetadata(t *testing.T) {
	h := SameOrigin("https://deck.example.org", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for site, want := range map[string]int{"cross-site": 403, "same-site": 403, "same-origin": 200, "none": 200} {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Header.Set("Sec-Fetch-Site", site)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("Sec-Fetch-Site %s: got %d want %d", site, w.Code, want)
		}
	}
}

func TestSecurityHeaders(t *testing.T) {
	for _, hsts := range []bool{false, true} {
		h := SecurityHeaders(hsts, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		hdr := w.Result().Header
		if got := hdr.Get("Strict-Transport-Security") != ""; got != hsts {
			t.Fatalf("hsts=%v: Strict-Transport-Security present = %v", hsts, got)
		}
		for name, want := range map[string]string{
			"X-Content-Type-Options":            "nosniff",
			"X-Frame-Options":                   "DENY",
			"Referrer-Policy":                   "no-referrer",
			"Cross-Origin-Opener-Policy":        "same-origin",
			"Cross-Origin-Resource-Policy":      "same-origin",
			"X-Permitted-Cross-Domain-Policies": "none",
			"Cache-Control":                     "no-store",
		} {
			if got := hdr.Get(name); got != want {
				t.Fatalf("%s = %q, want %q", name, got, want)
			}
		}
		if hdr.Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("CORS header set")
		}
		csp := hdr.Get("Content-Security-Policy")
		for _, d := range []string{"script-src 'self';", "frame-ancestors 'none'", "object-src 'none'", "base-uri 'self'", "frame-src 'none'"} {
			if !strings.Contains(csp, d) {
				t.Fatalf("CSP %q lacks %q", csp, d)
			}
		}
		if strings.Contains(strings.SplitN(strings.SplitN(csp, "script-src", 2)[1], ";", 2)[0], "unsafe") {
			t.Fatalf("script-src allows unsafe sources: %q", csp)
		}
	}
	// Handlers may replace the default cache policy.
	h := SecurityHeaders(false, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := w.Result().Header.Values("Cache-Control"); len(got) != 1 || got[0] != "public, max-age=3600" {
		t.Fatalf("Cache-Control = %q", got)
	}
}

func TestMaxBody(t *testing.T) {
	h := MaxBody(8, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
		}
	}))
	tests := []struct {
		name   string
		body   string
		header string
		value  string
		want   int
	}{
		{"small", "1234", "", "", 200},
		{"too large", "123456789", "", "", http.StatusRequestEntityTooLarge},
		{"identity", "1234", "Content-Encoding", "identity", 200},
		{"gzip unary", "1234", "Content-Encoding", "gzip", http.StatusUnsupportedMediaType},
		{"gzip connect stream", "1234", "Connect-Content-Encoding", "gzip", http.StatusUnsupportedMediaType},
		{"gzip grpc", "1234", "Grpc-Encoding", "gzip", http.StatusUnsupportedMediaType},
		{"accept-encoding allowed", "1234", "Accept-Encoding", "gzip", 200},
		{"connect accept-encoding allowed", "1234", "Connect-Accept-Encoding", "gzip", 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))
			if tt.header != "" {
				r.Header.Set(tt.header, tt.value)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tt.want {
				t.Fatalf("got %d want %d", w.Code, tt.want)
			}
		})
	}
}
