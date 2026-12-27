package metrics

import (
	"context"
	"testing"
)

func TestRunCleanupGuards(t *testing.T) {
	t.Run("canceled context returns immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		// nil db verifies Cleanup is never called.
		RunCleanup(ctx, nil, DefaultConfig(), nil)
	})

	t.Run("non-positive interval returns without ticker panic", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.CleanupInterval = Duration{}
		RunCleanup(context.Background(), nil, cfg, nil)
		cfg.CleanupInterval = Duration{-1}
		RunCleanup(context.Background(), nil, cfg, nil)
	})
}
