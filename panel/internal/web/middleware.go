// Package web contains HTTP middleware and static handlers of the panel.
package web

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

type ctxKey int

const clientIPKey ctxKey = 0

// ClientIP returns the client address determined by ClientIPMiddleware.
func ClientIP(ctx context.Context) string {
	ip, _ := ctx.Value(clientIPKey).(string)
	return ip
}

// WithClientIP stores ip in ctx.
func WithClientIP(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, clientIPKey, ip)
}

// ParseTrustedProxy parses an entry of http.trusted_proxies: a single IP
// address (without zone) or a CIDR range. IPv4-mapped IPv6 addresses are
// treated as IPv4.
func ParseTrustedProxy(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, err
		}
		if p.Addr().Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	if a.Zone() != "" {
		return netip.Prefix{}, fmt.Errorf("address %q must not have a zone", s)
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// parseIP parses a peer or X-Forwarded-For address; IPv4-mapped addresses
// become IPv4 and zones are dropped.
func parseIP(s string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return netip.Addr{}, false
	}
	return a.Unmap().WithZone(""), true
}

// ClientIPMiddleware determines the client IP. X-Forwarded-For is only honored when
// the direct peer is a trusted proxy. trusted must have been validated with
// ParseTrustedProxy (the configuration does); invalid entries trust nobody.
func ClientIPMiddleware(trusted []string, next http.Handler) http.Handler {
	var nets []netip.Prefix
	for _, t := range trusted {
		if p, err := ParseTrustedProxy(t); err == nil {
			nets = append(nets, p)
		}
	}
	isTrusted := func(ip netip.Addr) bool {
		for _, n := range nets {
			if n.Contains(ip) {
				return true
			}
		}
		return false
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			host = r.RemoteAddr
		}
		client := host
		if ip, ok := parseIP(host); ok {
			client = ip.String()
			if isTrusted(ip) {
				if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
					parts := strings.Split(xff, ",")
					// Walk from the right, skipping trusted proxies.
					for i := len(parts) - 1; i >= 0; i-- {
						cip, ok := parseIP(parts[i])
						if !ok {
							break
						}
						client = cip.String()
						if !isTrusted(cip) {
							break
						}
					}
				}
			}
		}
		next.ServeHTTP(w, r.WithContext(WithClientIP(r.Context(), client)))
	})
}

// SecurityHeaders sets the security headers for every response.
func SecurityHeaders(hsts bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		if hsts {
			h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		}
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'; object-src 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
		next.ServeHTTP(w, r)
	})
}

// SameOrigin rejects state changing browser requests whose Origin does not match the
// panel's public origin (CSRF defense in depth next to SameSite=Strict cookies).
// Requests without Origin header (agents, CLI, curl) are passed through; they cannot
// carry the browser session cookie cross-site.
func SameOrigin(publicURL string, next http.Handler) http.Handler {
	u, _ := url.Parse(publicURL)
	want := u.Scheme + "://" + u.Host
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if o := r.Header.Get("Origin"); o != "" && o != want {
				http.Error(w, "cross-origin request rejected", http.StatusForbidden)
				return
			}
			if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				http.Error(w, "cross-site request rejected", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// MaxBody limits request bodies.
func MaxBody(n int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, n)
		next.ServeHTTP(w, r)
	})
}
