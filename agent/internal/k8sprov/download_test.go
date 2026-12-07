package k8sprov

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPDownloader(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.EscapedPath() {
		case "/rel/v1.31.4%2Bk3s1/k3s":
			_, _ = w.Write([]byte("binary"))
		case "/rel/big":
			_, _ = w.Write(bytes.Repeat([]byte("x"), 100))
		case "/rel/redirect-http":
			http.Redirect(w, r, "http://example.invalid/x", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	d, err := NewHTTPDownloader("")
	if err != nil {
		t.Fatal(err)
	}
	d.Client.Transport = srv.Client().Transport
	ctx := context.Background()
	base := srv.URL + "/rel/{version}"
	tests := []struct {
		name    string
		url     string
		max     int64
		want    string
		wantErr string
	}{
		{"ok", artifactURL(base, "v1.31.4+k3s1", "k3s"), 1 << 20, "binary", ""},
		{"404", srv.URL + "/rel/missing", 1 << 20, "", "HTTP 404"},
		{"too large", srv.URL + "/rel/big", 10, "", "too large"},
		{"http redirect", srv.URL + "/rel/redirect-http", 1 << 20, "", "non-https"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			_, err := d.Fetch(ctx, tt.url, &buf, tt.max)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil || buf.String() != tt.want {
				t.Fatalf("got %q, %v", buf.String(), err)
			}
		})
	}
	if _, err := NewHTTPDownloader("/nonexistent/ca.pem"); err == nil {
		t.Error("missing CA bundle accepted")
	}
}
