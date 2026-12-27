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
				xffs := r.Header.Values("X-Forwarded-For")
			walk:
				for h := len(xffs) - 1; h >= 0; h-- {
					parts := strings.Split(xffs[h], ",")
					// Walk from the right, skipping trusted proxies.
					for i := len(parts) - 1; i >= 0; i-- {
						cip, ok := parseIP(parts[i])
						if !ok {
							break walk
						}
						client = cip.String()
						if !isTrusted(cip) {
							break walk
						}
					}
				}
			}
		}
		next.ServeHTTP(w, r.WithContext(WithClientIP(r.Context(), client)))
	})
}

// ContentSecurityPolicy is the CSP of every panel response. Scripts are
// same-origin files only (no inline script, no eval; theme-init.js exists for
// that reason). style-src keeps 'unsafe-inline' because Angular injects its
// component styles as <style> elements at runtime; dropping it would need a
// per-response nonce (ngCspNonce) in index.html. frame-src 'none': the UI never
// embeds frames.
const ContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; font-src 'self' data:; connect-src 'self'; frame-src 'none'; " +
	"frame-ancestors 'none'; base-uri 'self'; form-action 'self'; object-src 'none'"

// SecurityHeaders sets the security headers for every response. Responses
// default to Cache-Control: no-store.
func SecurityHeaders(hsts bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		if hsts {
			h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		}
		h.Set("Content-Security-Policy", ContentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Permitted-Cross-Domain-Policies", "none")
		// API responses carry secrets and must not end up in any cache.
		// Static handlers replace this with their own policy.
		h.Set("Cache-Control", "no-store")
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
	want := originOf(publicURL)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if o := r.Header.Get("Origin"); o != "" && (want == "" || originOf(o) != want) {
				http.Error(w, "cross-origin request rejected", http.StatusForbidden)
				return
			}
			// same-site is rejected too: a sibling subdomain is a different
			// origin, and SameSite=Strict cookies still reach us from it.
			if s := r.Header.Get("Sec-Fetch-Site"); s == "cross-site" || s == "same-site" {
				http.Error(w, "cross-site request rejected", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// originOf returns the serialized origin (scheme://host[:port]) of a URL in
// the form browsers send it: lower case, default ports (80 for http, 443 for
// https) omitted. It returns "" for anything that is not an absolute http(s)
// URL, including the opaque origin "null".
func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host
}

// compressionHeaders are the request headers with which Connect, gRPC and
// gRPC-Web announce compressed request messages.
var compressionHeaders = []string{"Content-Encoding", "Connect-Content-Encoding", "Grpc-Encoding"}

// MaxBody limits request bodies to n bytes. Compressed request bodies are
// rejected with 415: the limit applies to the bytes on the wire, and a small
// gzip body can expand to gigabytes when the handler decompresses it (Connect
// handlers have no read limit of their own). No panel client compresses
// requests.
func MaxBody(n int64, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, name := range compressionHeaders {
			for _, v := range r.Header.Values(name) {
				if enc := strings.TrimSpace(v); enc != "" && !strings.EqualFold(enc, "identity") {
					http.Error(w, "compressed request bodies are not accepted", http.StatusUnsupportedMediaType)
					return
				}
			}
		}
		r.Body = http.MaxBytesReader(w, r.Body, n)
		next.ServeHTTP(w, r)
	})
}
