package clustertypes

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"sync"
)

// Registry holds the compiled-in providers.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
}

var typeRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// NewRegistry returns a registry with the given providers.
func NewRegistry(ps ...Provider) (*Registry, error) {
	r := &Registry{providers: map[string]Provider{}}
	for _, p := range ps {
		if err := r.Register(p); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// Register adds a provider.
func (r *Registry) Register(p Provider) error {
	if p == nil || !typeRe.MatchString(p.Type()) {
		return errors.New("clustertypes: invalid provider")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.providers[p.Type()]; dup {
		return fmt.Errorf("clustertypes: type %q registered twice", p.Type())
	}
	r.providers[p.Type()] = p
	return nil
}

// Get returns the provider of a type.
func (r *Registry) Get(typ string) (Provider, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[typ]
	return p, ok
}

// Providers returns all providers sorted by type.
func (r *Registry) Providers() []Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Provider, 0, len(r.providers))
	for _, p := range r.providers {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Type() < out[j].Type() })
	return out
}
