package k8sjobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/jobs"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/k8s/k8sconfig"
)

type fakeEngine struct {
	kinds map[string]jobs.HandlerFunc
}

func (f *fakeEngine) Register(kind string, h jobs.HandlerFunc, _ jobs.KindOptions) error {
	if f.kinds[kind] != nil {
		return errors.New("duplicate")
	}
	f.kinds[kind] = h
	return nil
}

func (f *fakeEngine) Enqueue(context.Context, sqlc.DBTX, string, any, jobs.EnqueueOptions) (jobs.Record, error) {
	return jobs.Record{}, nil
}

type fakeRBAC struct{ calls int }

func (f *fakeRBAC) ReconcileAll(_ context.Context, connected func(uuid.UUID) bool) error {
	f.calls++
	if connected == nil {
		return errors.New("no connectivity")
	}
	return nil
}

func TestRegister(t *testing.T) {
	e := &fakeEngine{kinds: map[string]jobs.HandlerFunc{}}
	r := &fakeRBAC{}
	if err := Register(Deps{Engine: e, RBAC: r, Connected: func(uuid.UUID) bool { return true }, Config: k8sconfig.Default()}); err != nil {
		t.Fatal(err)
	}
	if e.kinds[KindRBACReconcile] == nil || e.kinds[KindTokenCleanup] == nil {
		t.Fatalf("kinds %v", e.kinds)
	}
	if _, err := e.kinds[KindRBACReconcile](context.Background(), &jobs.Job{}); err != nil || r.calls != 1 {
		t.Fatalf("reconcile job: %v (%d)", err, r.calls)
	}
	if _, err := e.kinds[KindTokenCleanup](context.Background(), &jobs.Job{}); err == nil {
		t.Fatal("expected error when cleanup pool is nil")
	}
}

func TestEdgeCases(t *testing.T) {
	e := &fakeEngine{kinds: map[string]jobs.HandlerFunc{}}
	r := &fakeRBAC{}
	if err := Register(Deps{RBAC: r}); err == nil {
		t.Fatal("nil Engine must error")
	}
	if err := Register(Deps{Engine: e}); err == nil {
		t.Fatal("nil RBAC must error")
	}
	if _, err := Cleanup(context.Background(), nil, time.Now().UTC(), 0); err == nil {
		t.Fatal("nil Queries must error")
	}
	if _, err := Cleanup(context.Background(), &sqlc.Queries{}, time.Now().UTC(), -1); err == nil {
		t.Fatal("negative retention must error")
	}
	// Run returns immediately for nil Engine or already-canceled context.
	Run(context.Background(), Deps{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	Run(ctx, Deps{Engine: e, RBAC: r, Config: k8sconfig.Default()})
}
