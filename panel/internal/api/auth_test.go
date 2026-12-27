package api

import (
	"errors"
	"fmt"
	"testing"

	"connectrpc.com/connect"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/audit"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
)

func TestVerifyTOTPError(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantResult string
		wantReason string
		wantCode   connect.Code
		wantCause  error
		wantMsg    string
	}{
		{
			name:       "unauthenticated",
			err:        auth.ErrUnauthenticated,
			wantResult: audit.ResultDenied,
			wantReason: "not authenticated",
			wantCode:   connect.CodeUnauthenticated,
			wantCause:  auth.ErrUnauthenticated,
			wantMsg:    auth.ErrUnauthenticated.Error(),
		},
		{
			name:       "wrapped unauthenticated",
			err:        fmt.Errorf("session expired: %w", auth.ErrUnauthenticated),
			wantResult: audit.ResultDenied,
			wantReason: "not authenticated",
			wantCode:   connect.CodeUnauthenticated,
			wantCause:  auth.ErrUnauthenticated,
			wantMsg:    auth.ErrUnauthenticated.Error(),
		},
		{
			name:       "invalid credentials",
			err:        auth.ErrInvalidCredentials,
			wantResult: audit.ResultDenied,
			wantReason: "invalid code",
			wantCode:   connect.CodeUnauthenticated,
			wantCause:  auth.ErrInvalidCredentials,
			wantMsg:    auth.ErrInvalidCredentials.Error(),
		},
		{
			name:       "wrapped invalid credentials",
			err:        fmt.Errorf("bad totp: %w", auth.ErrInvalidCredentials),
			wantResult: audit.ResultDenied,
			wantReason: "invalid code",
			wantCode:   connect.CodeUnauthenticated,
			wantCause:  auth.ErrInvalidCredentials,
			wantMsg:    auth.ErrInvalidCredentials.Error(),
		},
		{
			name:       "internal error",
			err:        errors.New("db down"),
			wantResult: audit.ResultError,
			wantReason: "internal error",
			wantCode:   connect.CodeInternal,
			wantMsg:    "verification failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, reason, cerr := verifyTOTPError(tt.err)
			if result != tt.wantResult {
				t.Errorf("result = %q, want %q", result, tt.wantResult)
			}
			if reason != tt.wantReason {
				t.Errorf("reason = %q, want %q", reason, tt.wantReason)
			}
			if got := connect.CodeOf(cerr); got != tt.wantCode {
				t.Errorf("code = %v, want %v", got, tt.wantCode)
			}
			if tt.wantCause != nil && !errors.Is(cerr, tt.wantCause) {
				t.Errorf("error %v does not wrap %v", cerr, tt.wantCause)
			}
			if cerr.Message() != tt.wantMsg {
				t.Errorf("message = %q, want %q", cerr.Message(), tt.wantMsg)
			}
		})
	}
}
