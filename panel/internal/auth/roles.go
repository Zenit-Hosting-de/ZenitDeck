// Package auth implements panel authentication (password + TOTP), sessions and
// role based authorization for the Connect API.
package auth

import (
	"fmt"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// Role is a global panel role. Higher values include lower ones.
type Role int

// Roles.
const (
	RoleNone Role = iota
	RoleReadonly
	RoleOperator
	RoleAdmin
)

// ParseRole converts the database representation.
func ParseRole(s string) (Role, error) {
	switch s {
	case "readonly":
		return RoleReadonly, nil
	case "operator":
		return RoleOperator, nil
	case "admin":
		return RoleAdmin, nil
	}
	return RoleNone, fmt.Errorf("unknown role %q", s)
}

func (r Role) String() string {
	switch r {
	case RoleReadonly:
		return "readonly"
	case RoleOperator:
		return "operator"
	case RoleAdmin:
		return "admin"
	}
	return "none"
}

// Proto converts to the API enum.
func (r Role) Proto() apiv1.Role {
	switch r {
	case RoleReadonly:
		return apiv1.Role_ROLE_READONLY
	case RoleOperator:
		return apiv1.Role_ROLE_OPERATOR
	case RoleAdmin:
		return apiv1.Role_ROLE_ADMIN
	}
	return apiv1.Role_ROLE_UNSPECIFIED
}
