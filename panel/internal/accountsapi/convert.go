package accountsapi

import (
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/accounts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

func sudoFromProto(m apiv1.SudoMode) accounts.SudoMode {
	switch m {
	case apiv1.SudoMode_SUDO_MODE_NONE:
		return accounts.SudoNone
	case apiv1.SudoMode_SUDO_MODE_PASSWORD:
		return accounts.SudoPassword
	case apiv1.SudoMode_SUDO_MODE_NOPASSWD:
		return accounts.SudoNopasswd
	case apiv1.SudoMode_SUDO_MODE_UNSPECIFIED:
		return accounts.SudoUnspecified
	}
	return accounts.SudoMode(-1) // invalid, rejected by validation
}

func sudoToProto(m accounts.SudoMode) apiv1.SudoMode {
	switch m {
	case accounts.SudoNone:
		return apiv1.SudoMode_SUDO_MODE_NONE
	case accounts.SudoPassword:
		return apiv1.SudoMode_SUDO_MODE_PASSWORD
	case accounts.SudoNopasswd:
		return apiv1.SudoMode_SUDO_MODE_NOPASSWD
	}
	return apiv1.SudoMode_SUDO_MODE_UNSPECIFIED
}

func userToProto(u accounts.LocalUser, cfg accounts.Config) *apiv1.ServerUser {
	return &apiv1.ServerUser{
		Name: u.Name, Uid: u.UID, Gid: u.GID, PrimaryGroup: u.PrimaryGroup, Groups: u.Groups,
		Home: u.Home, Shell: u.Shell, Comment: u.Comment, Locked: u.Locked, System: u.System,
		Sudo: sudoToProto(u.Sudo), ManagedKeyCount: uint32(max(u.ManagedKeyCount, 0)),
		Protected: cfg.IsProtectedUser(u.Name),
	}
}

func groupToProto(g accounts.LocalGroup) *apiv1.ServerGroup {
	return &apiv1.ServerGroup{Name: g.Name, Gid: g.GID, Members: g.Members, System: g.System}
}

func tsOrNil(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}

func keyToProto(k sqlc.SshKey, ownerName string, assignments int, now time.Time) *apiv1.SSHKey {
	out := &apiv1.SSHKey{
		Id: k.ID.String(), Name: k.Name, OwnerUsername: ownerName, Type: k.Type, PublicKey: k.PublicKey,
		Fingerprint: k.Fingerprint, Comment: k.Comment, ExpiresAt: tsOrNil(k.ExpiresAt),
		Expired: k.ExpiresAt != nil && !k.ExpiresAt.After(now), CreatedBy: k.CreatedBy,
		CreatedAt: timestamppb.New(k.CreatedAt), UpdatedAt: timestamppb.New(k.UpdatedAt),
		AssignmentCount: uint32(max(assignments, 0)), Bits: uint32(max(k.Bits, 0)),
	}
	if k.OwnerUserID.Valid {
		out.OwnerUserId = k.OwnerUserID.UUID.String()
	}
	return out
}

func targetToProto(kind string, id uuid.UUID) *apiv1.SSHKeyTarget {
	if kind == accounts.TargetCluster {
		return &apiv1.SSHKeyTarget{Target: &apiv1.SSHKeyTarget_LogicalClusterId{LogicalClusterId: id.String()}}
	}
	return &apiv1.SSHKeyTarget{Target: &apiv1.SSHKeyTarget_ServerId{ServerId: id.String()}}
}

// targetFromProto converts a target; required=false accepts an empty target
// (zero accounts.Target).
func targetFromProto(t *apiv1.SSHKeyTarget, required bool) (accounts.Target, error) {
	switch v := t.GetTarget().(type) {
	case *apiv1.SSHKeyTarget_ServerId:
		id, err := parseID(v.ServerId, "server id")
		return accounts.Target{Kind: accounts.TargetServer, ID: id}, err
	case *apiv1.SSHKeyTarget_LogicalClusterId:
		id, err := parseID(v.LogicalClusterId, "logical cluster id")
		return accounts.Target{Kind: accounts.TargetCluster, ID: id}, err
	}
	if required {
		return accounts.Target{}, invalidArg(errMissingTarget)
	}
	return accounts.Target{}, nil
}

func assignmentToProto(r sqlc.ListSSHKeyAssignmentsFilteredRow, now time.Time) *apiv1.SSHKeyAssignment {
	return &apiv1.SSHKeyAssignment{
		KeyId: r.KeyID.String(), KeyName: r.KeyName, Fingerprint: r.Fingerprint,
		Target: targetToProto(r.TargetKind, r.TargetID), TargetName: r.TargetName, UnixUser: r.UnixUser,
		CreatedBy: r.CreatedBy, CreatedAt: timestamppb.New(r.CreatedAt),
		KeyExpired: r.ExpiresAt != nil && !r.ExpiresAt.After(now),
	}
}

func sourceToProto(s accounts.Source) apiv1.KeySource {
	switch s {
	case accounts.SourceServer:
		return apiv1.KeySource_KEY_SOURCE_SERVER
	case accounts.SourceCluster:
		return apiv1.KeySource_KEY_SOURCE_CLUSTER
	case accounts.SourceInline:
		return apiv1.KeySource_KEY_SOURCE_INLINE
	}
	return apiv1.KeySource_KEY_SOURCE_UNSPECIFIED
}

func desiredToProto(keys []accounts.EffectiveKey) []*apiv1.DesiredKey {
	out := make([]*apiv1.DesiredKey, 0, len(keys))
	for _, k := range keys {
		d := &apiv1.DesiredKey{Key: &apiv1.AuthorizedKey{
			Fingerprint: k.Fingerprint, Type: k.Type, Comment: k.Comment, PublicKey: k.Line(), KeyName: k.Name,
		}}
		if k.ID != uuid.Nil {
			d.Key.KeyId = k.ID.String()
		}
		for _, s := range k.Sources {
			d.Sources = append(d.Sources, sourceToProto(s))
		}
		for _, c := range k.ClusterIDs {
			d.ClusterIds = append(d.ClusterIds, c.String())
		}
		out = append(out, d)
	}
	return out
}

func idStrings(ids []uuid.UUID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}

func jobIDString(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}
