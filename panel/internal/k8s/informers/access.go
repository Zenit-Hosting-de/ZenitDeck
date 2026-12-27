package informers

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// ErrAccessDenied is returned when Kubernetes RBAC refuses the user.
var ErrAccessDenied = errors.New("access denied by Kubernetes RBAC")

// AccessRequest is what a user wants to do.
type AccessRequest struct {
	ClusterID uuid.UUID
	User      User
	Verb      string
	GVR       schema.GroupVersionResource
	// Subresource ("log", "exec", "scale") may be empty.
	Subresource string
	// Namespace empty: all namespaces / cluster-scoped.
	Namespace string
	// Name empty: all objects.
	Name string
}

func (r AccessRequest) key() string {
	roles := slices.Clone(r.User.Roles)
	slices.Sort(roles)
	return strings.Join([]string{r.ClusterID.String(), r.User.Name, strings.Join(roles, ","), r.Verb,
		r.GVR.Group, r.GVR.Version, r.GVR.Resource, r.Subresource, r.Namespace, r.Name}, "\x00")
}

// AccessChecker asks Kubernetes (SelfSubjectAccessReview, impersonated as
// the user) whether a request is allowed and caches the answer for
// Config.AccessCacheTTL.
//
// Cluster agents in readonly mode refuse every POST, SelfSubjectAccessReviews
// included. For the read verbs (get, list, watch) the checker then probes
// with an impersonated GET of the resource (limit 1): the API server's RBAC
// answers it the same way.
type AccessChecker struct {
	clients UserClients
	ttl     time.Duration
	max     int
	timeout time.Duration
	now     func() time.Time

	mu      sync.Mutex
	entries map[string]accessEntry
	gen     uint64
}

type accessEntry struct {
	allowed bool
	reason  string
	expires time.Time
}

// NewAccessChecker returns a checker (cfg must be valid).
func NewAccessChecker(cfg Config, clients UserClients) *AccessChecker {
	return &AccessChecker{clients: clients, ttl: cfg.AccessCacheTTL.Duration, max: cfg.AccessCacheMaxEntries,
		timeout: cfg.RequestTimeout.Duration, now: time.Now, entries: map[string]accessEntry{}}
}

// Check returns nil when the request is allowed, an error wrapping
// ErrAccessDenied when Kubernetes refuses it, or another error when the
// question could not be answered (fail closed).
func (a *AccessChecker) Check(ctx context.Context, r AccessRequest) error {
	allowed, reason, err := a.Allowed(ctx, r)
	if err != nil {
		return err
	}
	if !allowed {
		msg := fmt.Sprintf("%s %s", r.Verb, r.GVR.Resource)
		if r.Subresource != "" {
			msg += "/" + r.Subresource
		}
		if r.Namespace != "" {
			msg += " in namespace " + r.Namespace
		} else {
			msg += " (all namespaces)"
		}
		if reason != "" {
			msg += ": " + reason
		}
		return fmt.Errorf("%w: %s", ErrAccessDenied, msg)
	}
	return nil
}

// CheckAll checks several verbs (all must be allowed).
func (a *AccessChecker) CheckAll(ctx context.Context, r AccessRequest, verbs ...string) error {
	for _, v := range verbs {
		r.Verb = v
		if err := a.Check(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// Allowed answers a request (cached).
func (a *AccessChecker) Allowed(ctx context.Context, r AccessRequest) (bool, string, error) {
	key := r.key()
	now := a.now()
	a.mu.Lock()
	startGen := a.gen
	if e, ok := a.entries[key]; ok && now.Before(e.expires) {
		a.mu.Unlock()
		return e.allowed, e.reason, nil
	}
	a.mu.Unlock()

	allowed, reason, err := a.review(ctx, r)
	if err != nil {
		return false, "", err
	}
	if a.ttl > 0 {
		a.mu.Lock()
		if a.gen == startGen {
			if len(a.entries) >= a.max {
				a.evictLocked(now)
			}
			a.entries[key] = accessEntry{allowed: allowed, reason: reason, expires: now.Add(a.ttl)}
		}
		a.mu.Unlock()
	}
	return allowed, reason, nil
}

// evictLocked drops expired entries, or everything if none expired.
func (a *AccessChecker) evictLocked(now time.Time) {
	for k, e := range a.entries {
		if !now.Before(e.expires) {
			delete(a.entries, k)
		}
	}
	if len(a.entries) >= a.max {
		clear(a.entries)
	}
}

// Forget drops the cached answers of a user (e.g. after a role change).
func (a *AccessChecker) Forget(username string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.gen++
	for k := range a.entries {
		if parts := strings.SplitN(k, "\x00", 3); len(parts) > 1 && parts[1] == username {
			delete(a.entries, k)
		}
	}
}

// ForgetCluster drops the cached answers of a cluster (e.g. after deletion).
func (a *AccessChecker) ForgetCluster(clusterID uuid.UUID) {
	prefix := clusterID.String() + "\x00"
	a.mu.Lock()
	defer a.mu.Unlock()
	a.gen++
	for k := range a.entries {
		if strings.HasPrefix(k, prefix) {
			delete(a.entries, k)
		}
	}
}

func (a *AccessChecker) review(ctx context.Context, r AccessRequest) (bool, string, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	cs, err := a.clients.UserKube(r.ClusterID, r.User)
	if err != nil {
		return false, "", err
	}
	ssar := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: r.Namespace, Verb: r.Verb, Group: r.GVR.Group, Version: r.GVR.Version,
			Resource: r.GVR.Resource, Subresource: r.Subresource, Name: r.Name,
		},
	}}
	res, err := cs.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, ssar, metav1.CreateOptions{})
	if err == nil {
		return res.Status.Allowed && !res.Status.Denied, res.Status.Reason, nil
	}
	if isReadonlyAgentRefusal(err) && r.Subresource == "" && (r.Verb == "list" || r.Verb == "watch" || r.Verb == "get") {
		return a.probe(ctx, r)
	}
	return false, "", fmt.Errorf("access review: %w", err)
}

// isReadonlyAgentRefusal recognizes the cluster agent's refusal of a POST in
// readonly mode (403 with the agent's message, not an RBAC answer).
func isReadonlyAgentRefusal(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "readonly mode")
}

// probe answers a read verb with an impersonated read of the resource.
func (a *AccessChecker) probe(ctx context.Context, r AccessRequest) (bool, string, error) {
	dyn, err := a.clients.UserDynamic(r.ClusterID, r.User)
	if err != nil {
		return false, "", err
	}
	ri := dyn.Resource(r.GVR).Namespace(r.Namespace)
	if r.Name != "" {
		_, err = ri.Get(ctx, r.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			err = nil // allowed to look, object missing
		}
	} else {
		_, err = ri.List(ctx, metav1.ListOptions{Limit: 1})
	}
	switch {
	case err == nil:
		return true, "", nil
	case apierrors.IsForbidden(err):
		return false, "", nil
	}
	return false, "", fmt.Errorf("access probe: %w", err)
}
