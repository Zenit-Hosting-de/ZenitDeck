package auth

import (
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
)

func TestDecide(t *testing.T) {
	admin := &Principal{Role: RoleAdmin, MFA: true}
	readonly := &Principal{Role: RoleReadonly, MFA: true}
	pending := &Principal{Role: RoleAdmin}
	tests := []struct {
		name   string
		access Access
		known  bool
		p      *Principal
		want   connect.Code // 0 = allowed
	}{
		{"unknown procedure is denied", Access{Public: true}, false, admin, connect.CodePermissionDenied},
		{"public without session", Access{Public: true}, true, nil, 0},
		{"no session", Access{MinRole: RoleReadonly}, true, nil, connect.CodeUnauthenticated},
		{"pending denied", Access{MinRole: RoleReadonly}, true, pending, connect.CodeUnauthenticated},
		{"pending allowed", Access{AllowPending: true, MinRole: RoleReadonly}, true, pending, 0},
		{"role sufficient", Access{MinRole: RoleOperator}, true, admin, 0},
		{"role insufficient", Access{MinRole: RoleOperator}, true, readonly, connect.CodePermissionDenied},
		{"entry without role is denied", Access{}, true, admin, connect.CodePermissionDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Decide(tt.access, tt.known, tt.p)
			if tt.want == 0 && err != nil || tt.want != 0 && connect.CodeOf(err) != tt.want {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestSessionCookieHeader(t *testing.T) {
	tests := []struct {
		name   string
		token  string
		maxAge int
		want   []string
	}{
		{"set", "abc", 300, []string{SessionCookie + "=abc", "Max-Age=300", "HttpOnly", "Secure", "SameSite=Strict", "Path=/"}},
		{"delete", "", -1, []string{SessionCookie + "=", "Max-Age=0"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := SessionCookieHeader(tt.token, tt.maxAge)
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("%q does not contain %q", got, w)
				}
			}
			if strings.Contains(got, "Domain=") {
				t.Errorf("__Host- cookie must not have a Domain: %q", got)
			}
		})
	}
	h := http.Header{}
	h.Add("Cookie", SessionCookie+"=tok; other=1")
	if v := cookieValue(h, SessionCookie); v != "tok" {
		t.Fatalf("cookieValue = %q", v)
	}
}
