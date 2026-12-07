package tunnel

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Kubernetes identities used for impersonation (ARCHITECTURE.md 5.3, 5.4).
const (
	// UserPrefix + ZenitDeck username is the impersonated Kubernetes user.
	UserPrefix = "zenitdeck:user:"
	// RolePrefix + ZenitDeck role (admin, operator, readonly) is the
	// impersonated Kubernetes group of a user.
	RolePrefix = "zenitdeck:role:"
	// RBACManagerGroup is added to the impersonated identity of RBAC
	// reconciles (panel/internal/k8s/rbac). The import YAML binds it (full
	// mode only) to the ClusterRole zenitdeck-rbac-manager, which may manage
	// ClusterRoleBindings/RoleBindings and bind ClusterRoles. Writes thus stay
	// impersonated and appear under the acting user in the Kubernetes audit log.
	RBACManagerGroup = "zenitdeck:rbac-manager"
	// PanelUser is the impersonated user of reconciles without a human actor
	// (the periodic drift correction).
	PanelUser = UserPrefix + "zenitdeck-panel"
)

// Roles are the ZenitDeck roles that map to Kubernetes groups.
var Roles = []string{"admin", "operator", "readonly"}

// Identity is what a tunnel authorizes: either the background identity (the
// cluster agent's ServiceAccount, reads only) or an impersonated user.
type Identity struct {
	// Background selects the panel internal read-only access without
	// impersonation (informers, health, node listing).
	Background bool
	// User and Groups are the impersonated Kubernetes user and groups.
	User   string
	Groups []string
	// RequestedBy and AuditID are informational (cluster agent log).
	RequestedBy string
	AuditID     string
}

// BackgroundIdentity is the panel internal read-only identity.
func BackgroundIdentity() Identity {
	return Identity{Background: true, RequestedBy: "zenitdeck-panel"}
}

// UserIdentity maps a ZenitDeck user and its roles to the impersonated
// Kubernetes identity: user "zenitdeck:user:<username>", groups
// "zenitdeck:role:<role>".
func UserIdentity(username string, roles []string) (Identity, error) {
	if err := ValidateUsername(username); err != nil {
		return Identity{}, err
	}
	id := Identity{User: UserPrefix + username, RequestedBy: username}
	for _, r := range roles {
		if !slices.Contains(Roles, r) {
			return Identity{}, fmt.Errorf("unknown role %q", r)
		}
		g := RolePrefix + r
		if !slices.Contains(id.Groups, g) {
			id.Groups = append(id.Groups, g)
		}
	}
	slices.Sort(id.Groups)
	return id, nil
}

// RBACManagerIdentity is the identity of RBAC reconciles: the acting user
// (or PanelUser when actor is empty) plus RBACManagerGroup.
func RBACManagerIdentity(actor string) (Identity, error) {
	if actor == "" {
		return Identity{User: PanelUser, Groups: []string{RBACManagerGroup}, RequestedBy: "zenitdeck-panel"}, nil
	}
	if err := ValidateUsername(actor); err != nil {
		return Identity{}, err
	}
	return Identity{User: UserPrefix + actor, Groups: []string{RBACManagerGroup}, RequestedBy: actor}, nil
}

// usernameRe is the subset of ZenitDeck usernames usable in Kubernetes
// identities; it matches the check of the cluster agent
// (cluster-agent/internal/tunnelauth: "zenitdeck:user:" + this pattern).
var usernameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@+-]{0,63}$`)

// reservedUser is the user part of PanelUser; no ZenitDeck user may act under it.
const reservedUser = "zenitdeck-panel"

// ValidateUsername checks that a ZenitDeck username can be used in a
// Kubernetes identity: letters, digits and ._@+- (starting with a letter or
// digit), at most 64 characters, not the reserved "zenitdeck-panel".
func ValidateUsername(u string) error {
	if !usernameRe.MatchString(u) {
		return errors.New("username cannot be used for Kubernetes (allowed: letters, digits and ._@+-)")
	}
	if strings.EqualFold(u, reservedUser) {
		return errors.New("username is reserved")
	}
	return nil
}

// Validate checks an identity before it is signed into a tunnel header.
func (id Identity) Validate() error {
	if id.Background {
		if id.User != "" || len(id.Groups) > 0 {
			return errors.New("background identity must not impersonate")
		}
		return nil
	}
	if !strings.HasPrefix(id.User, UserPrefix) {
		return fmt.Errorf("impersonated user must start with %q", UserPrefix)
	}
	if u := strings.TrimPrefix(id.User, UserPrefix); id.User != PanelUser {
		if err := ValidateUsername(u); err != nil {
			return err
		}
	}
	if len(id.Groups) > 8 {
		return errors.New("too many impersonated groups")
	}
	for _, g := range id.Groups {
		isRoleGroup := strings.HasPrefix(g, RolePrefix) && slices.Contains(Roles, strings.TrimPrefix(g, RolePrefix))
		if g != RBACManagerGroup && !isRoleGroup {
			return fmt.Errorf("group %q may not be impersonated", g)
		}
	}
	return nil
}
