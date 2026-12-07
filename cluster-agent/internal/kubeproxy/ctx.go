package kubeproxy

import (
	"context"
	"net/http"
)

func contextWith(ctx context.Context, a *upstreamAuth) context.Context {
	return context.WithValue(ctx, ctxKey{}, a)
}

func authFrom(r *http.Request) *upstreamAuth {
	a, _ := r.Context().Value(ctxKey{}).(*upstreamAuth)
	return a
}
