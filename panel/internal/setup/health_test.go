package setup

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/config"
)

func TestHealthURL(t *testing.T) {
	tests := []struct {
		listen   string
		insecure bool
		want     string
		wantErr  bool
	}{
		{":8080", false, "https://127.0.0.1:8080/healthz", false},
		{"0.0.0.0:8080", true, "http://127.0.0.1:8080/healthz", false},
		{"[::]:8080", false, "https://127.0.0.1:8080/healthz", false},
		{"127.0.0.1:9000", true, "http://127.0.0.1:9000/healthz", false},
		{"[::1]:8080", true, "http://[::1]:8080/healthz", false},
		{"192.0.2.10:443", false, "https://192.0.2.10:443/healthz", false},
		{"8080", false, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.listen, func(t *testing.T) {
			cfg := config.Default()
			cfg.HTTP.Listen, cfg.HTTP.Insecure = tt.listen, tt.insecure
			got, err := HealthURL(cfg)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("HealthURL = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestProbe(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			_, _ = w.Write([]byte("ok\n"))
		case "/down":
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		default:
			http.Redirect(w, r, "/healthz", http.StatusFound)
		}
	})
	plain := httptest.NewServer(handler)
	defer plain.Close()
	tlsSrv := httptest.NewTLSServer(handler)
	defer tlsSrv.Close()

	tests := []struct {
		name    string
		url     string
		opts    ProbeOptions
		wantErr string
	}{
		{"healthy", plain.URL + "/healthz", ProbeOptions{}, ""},
		{"database down", plain.URL + "/down", ProbeOptions{}, "503 database unavailable"},
		{"no redirects", plain.URL + "/other", ProbeOptions{}, "redirect"},
		{"tls own listener", tlsSrv.URL + "/healthz", ProbeOptions{SkipVerify: true}, ""},
		{"tls verified by default", tlsSrv.URL + "/healthz", ProbeOptions{}, "certificate"},
		{"connection refused", "http://127.0.0.1:1/healthz", ProbeOptions{}, "refused"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Probe(context.Background(), tt.url, tt.opts)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}

	t.Run("scrubs credentials and secrets", func(t *testing.T) {
		secretSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "connect failed postgres://owner:bodySecret@db/zenitdeck", http.StatusServiceUnavailable)
		}))
		defer secretSrv.Close()
		withCreds := strings.Replace(secretSrv.URL, "http://", "http://admin:urlSecret@", 1) + "/down"
		err := Probe(context.Background(), withCreds, ProbeOptions{})
		if err == nil {
			t.Fatal("expected error")
		}
		if strings.Contains(err.Error(), "urlSecret") || strings.Contains(err.Error(), "bodySecret") {
			t.Fatalf("Probe leaked secret: %v", err)
		}
	})
}
