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
