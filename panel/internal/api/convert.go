package api

import (
	"fmt"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/auth"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// unmarshalOpts tolerates fields written by newer agents.
var unmarshalOpts = protojson.UnmarshalOptions{DiscardUnknown: true}

// decodeJSON converts protojson stored in the database back into msg. Empty
// documents ("", "null", "{}") yield an empty message.
func decodeJSON(data []byte, msg proto.Message) error {
	if len(data) == 0 || string(data) == "null" {
		return nil
	}
	if err := unmarshalOpts.Unmarshal(data, msg); err != nil {
		return fmt.Errorf("decode %s: %w", msg.ProtoReflect().Descriptor().FullName(), err)
	}
	return nil
}

// serverStatus derives the API status. The gateway connection registry of the
// (single) panel instance is authoritative; the database status may be stale after
// a crash, so it only counts as online while the agent is actually connected.
func serverStatus(dbStatus string, connected bool) apiv1.ServerStatus {
	if connected {
		return apiv1.ServerStatus_SERVER_STATUS_ONLINE
	}
	switch dbStatus {
	case "online", "offline":
		return apiv1.ServerStatus_SERVER_STATUS_OFFLINE
	}
	return apiv1.ServerStatus_SERVER_STATUS_UNSPECIFIED
}

// serverToProto converts a database row. liveCaps, if non-nil, are the
// capabilities announced on the current control stream and take precedence over
// the stored ones.
func serverToProto(s sqlc.Server, labels map[string]string, connected bool, liveCaps *agentv1.Capabilities) (*apiv1.Server, error) {
	inv := &agentv1.Inventory{}
	if err := decodeJSON(s.Inventory, inv); err != nil {
		return nil, err
	}
	caps := liveCaps
	if caps == nil {
		caps = &agentv1.Capabilities{}
		if err := decodeJSON(s.Capabilities, caps); err != nil {
			return nil, err
		}
	}
	if labels == nil {
		labels = map[string]string{}
	}
	return &apiv1.Server{
		Id:           s.ID.String(),
		Name:         s.Name,
		Status:       serverStatus(s.Status, connected),
		Labels:       labels,
		AgentVersion: s.AgentVersion,
		LastSeenAt:   timestampOrNil(s.LastSeenAt),
		CreatedAt:    timestamppb.New(s.CreatedAt),
		Inventory:    inv,
		Capabilities: caps,
	}, nil
}

// labelsToMap groups label rows by key.
func labelsToMap(rows []sqlc.ServerLabel) map[string]string {
	m := make(map[string]string, len(rows))
	for _, r := range rows {
		m[r.Key] = r.Value
	}
	return m
}

// matchLabels reports whether have contains every key/value pair of selector.
// An empty selector matches everything.
func matchLabels(have, selector map[string]string) bool {
	for k, v := range selector {
		if got, ok := have[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// userToProto converts a user row.
func userToProto(u sqlc.User) (*apiv1.User, error) {
	role, err := auth.ParseRole(u.Role)
	if err != nil {
		return nil, err
	}
	return &apiv1.User{
		Id:          u.ID.String(),
		Username:    u.Username,
		DisplayName: u.DisplayName,
		Role:        role.Proto(),
		LastLoginAt: timestampOrNil(u.LastLoginAt),
	}, nil
}

func timestampOrNil(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}
