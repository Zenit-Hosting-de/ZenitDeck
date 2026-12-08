package auth

import (
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
)

func TestPrincipalFreshMFA(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	const window = 10 * time.Minute
	tests := []struct {
		name string
		p    Principal
		want bool
	}{
		{"no mfa", Principal{MFAAt: now}, false},
		{"zero time", Principal{MFA: true}, false},
		{"just verified", Principal{MFA: true, MFAAt: now}, true},
		{"inside window", Principal{MFA: true, MFAAt: now.Add(-window + time.Second)}, true},
		{"at window edge", Principal{MFA: true, MFAAt: now.Add(-window)}, true},
		{"expired", Principal{MFA: true, MFAAt: now.Add(-window - time.Second)}, false},
		{"small future skew", Principal{MFA: true, MFAAt: now.Add(30 * time.Second)}, true},
		{"skew limit", Principal{MFA: true, MFAAt: now.Add(MaxMFAClockSkew)}, true},
		{"beyond skew", Principal{MFA: true, MFAAt: now.Add(MaxMFAClockSkew + time.Second)}, false},
		{"far future", Principal{MFA: true, MFAAt: now.Add(24 * time.Hour)}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.p.FreshMFA(now, window); got != tc.want {
				t.Fatalf("FreshMFA = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestFreshMFAError(t *testing.T) {
	err := FreshMFAError()
	if err.Code() != connect.CodePermissionDenied {
		t.Fatalf("code %v", err.Code())
	}
	// The web UI's step-up handler matches this exact message.
	const want = "fresh second factor required: verify your TOTP code again"
	if err.Message() != want || FreshMFAMessage != want {
		t.Fatalf("message %q", err.Message())
	}
	if !errors.Is(err, ErrFreshMFARequired) {
		t.Fatal("errors.Is(ErrFreshMFARequired) = false")
	}
	if FreshMFAError() == err {
		t.Fatal("FreshMFAError must return a new error each call")
	}
}
