package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientIPMiddleware(t *testing.T) {
	tests := []struct {
		name    string
		trusted []string
		remote  string
		xff     string
		want    string
	}{
		{"direct", nil, "1.2.3.4:5000", "", "1.2.3.4"},
		{"untrusted proxy ignored", nil, "1.2.3.4:5000", "9.9.9.9", "1.2.3.4"},
		{"trusted proxy", []string{"10.0.0.1"}, "10.0.0.1:5000", "9.9.9.9", "9.9.9.9"},
		{"spoofed left entry", []string{"10.0.0.0/8"}, "10.0.0.1:5000", "6.6.6.6, 9.9.9.9, 10.0.0.2", "9.9.9.9"},
		{"ipv6 proxy range", []string{"2001:db8::/32"}, "[2001:db8::1]:5000", "2001:db8:1::5, 9.9.9.9", "9.9.9.9"},
		{"mapped peer matches ipv4 entry", []string{"10.0.0.1"}, "[::ffff:10.0.0.1]:5000", "9.9.9.9", "9.9.9.9"},
		{"mapped peer reported as ipv4", nil, "[::ffff:1.2.3.4]:5000", "", "1.2.3.4"},
		{"garbage xff stops walk", []string{"10.0.0.1"}, "10.0.0.1:5000", "9.9.9.9, junk", "10.0.0.1"},
		{"invalid entry trusts nobody", []string{"10.0.0.300"}, "10.0.0.1:5000", "9.9.9.9", "10.0.0.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			h := ClientIPMiddleware(tt.trusted, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = ClientIP(r.Context())
			}))
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tt.remote
			if tt.xff != "" {
				r.Header.Set("X-Forwarded-For", tt.xff)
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
