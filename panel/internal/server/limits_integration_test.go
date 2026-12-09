package server_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
	"github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1/apiv1connect"
)

// TestRequestSizeClasses checks the size classes of the real handler wiring
// with the default limits: ServerService takes http.max_body_bytes (1 MiB),
// PlaybookService (bulk documents) http.max_large_body_bytes (4 MiB).
func TestRequestSizeClasses(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	env := startSecurityEnv(t, ctx)
	playbooks := apiv1connect.NewPlaybookServiceClient(env.admin.http, env.base)

	_, err := env.admin.server.ListServers(ctx, connect.NewRequest(&apiv1.ListServersRequest{ClusterId: strings.Repeat("a", 1536<<10)}))
	wantCode(t, "1.5 MiB ListServers", err, connect.CodeResourceExhausted)

	// Within the bulk limit the request reaches the service, which applies
	// playbooks.max_definition_bytes itself.
	_, err = playbooks.CreatePlaybook(ctx, connect.NewRequest(&apiv1.CreatePlaybookRequest{DefinitionJson: strings.Repeat("a", 1536<<10)}))
	wantCode(t, "1.5 MiB CreatePlaybook", err, connect.CodeInvalidArgument)
	_, err = playbooks.CreatePlaybook(ctx, connect.NewRequest(&apiv1.CreatePlaybookRequest{DefinitionJson: strings.Repeat("a", 5<<20)}))
	wantCode(t, "5 MiB CreatePlaybook", err, connect.CodeResourceExhausted)

	// Header beyond http.max_header_bytes (64 KiB).
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, env.base+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Pad", strings.Repeat("h", 128<<10))
	if res, err := env.admin.http.Do(req); err == nil {
		_ = res.Body.Close()
		if res.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
			t.Fatalf("oversized header: %s", res.Status)
		}
	} else if !strings.Contains(err.Error(), "header") {
		// HTTP/2: the client enforces the advertised
		// SETTINGS_MAX_HEADER_LIST_SIZE; any other error is a failure.
		t.Fatalf("oversized header: %v", err)
	}

	// The session still works.
	if _, err := env.admin.server.ListServers(ctx, connect.NewRequest(&apiv1.ListServersRequest{})); err != nil {
		t.Fatalf("ListServers: %v", err)
	}
}
