package backups

import (
	"context"
	"errors"
	"testing"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
)

func TestIsCanceledCauses(t *testing.T) {
	t.Run("shutdown cause is failure", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(jobs.ErrShutdown)
		if isCanceled(ctx, context.Canceled) {
			t.Fatal("jobs.ErrShutdown must not be treated as canceled")
		}
	})

	t.Run("lease lost cause is failure", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(jobs.ErrLeaseLost)
		if isCanceled(ctx, context.Canceled) {
			t.Fatal("jobs.ErrLeaseLost must not be treated as canceled")
		}
	})

	t.Run("job canceled cause is canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(jobs.ErrCanceled)
		if !isCanceled(ctx, context.Canceled) {
			t.Fatal("jobs.ErrCanceled must be treated as canceled")
		}
	})

	t.Run("plain context cancel is canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if !isCanceled(ctx, errors.New("aborted")) {
			t.Fatal("plain context.Canceled must be treated as canceled")
		}
	})

	t.Run("active context with canceled error", func(t *testing.T) {
		if !isCanceled(context.Background(), context.Canceled) {
			t.Fatal("context.Canceled error must be treated as canceled")
		}
	})

	t.Run("active context with regular error", func(t *testing.T) {
		if isCanceled(context.Background(), errors.New("boom")) {
			t.Fatal("regular error must not be treated as canceled")
		}
	})
}
