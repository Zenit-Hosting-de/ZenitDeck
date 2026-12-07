package gameserversapi

import (
	"context"
	"sort"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/gameservers"
	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"

	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

var settingTypes = map[gamecatalog.SettingType]apiv1.GameserverSettingType{
	gamecatalog.TypeString: apiv1.GameserverSettingType_GAMESERVER_SETTING_TYPE_STRING,
	gamecatalog.TypeInt:    apiv1.GameserverSettingType_GAMESERVER_SETTING_TYPE_INT,
	gamecatalog.TypeBool:   apiv1.GameserverSettingType_GAMESERVER_SETTING_TYPE_BOOL,
	gamecatalog.TypeEnum:   apiv1.GameserverSettingType_GAMESERVER_SETTING_TYPE_ENUM,
	gamecatalog.TypePort:   apiv1.GameserverSettingType_GAMESERVER_SETTING_TYPE_PORT,
	gamecatalog.TypeSecret: apiv1.GameserverSettingType_GAMESERVER_SETTING_TYPE_SECRET,
}

func templateToProto(t *gamecatalog.Template) *apiv1.GameserverTemplate {
	out := &apiv1.GameserverTemplate{
		Id: t.ID, Name: t.Name, Description: t.Description, Installer: t.Installer, Console: t.Console.Type,
		PlayersSupported: t.Console.PlayersCommand != "", DefaultVersion: t.DefaultVersion, VersionLabel: t.VersionLabel,
		Revision: t.Revision, MinMemoryMb: t.MinMemoryMB,
	}
	if t.Steam != nil {
		out.SteamAppId = t.Steam.AppID
	}
	for _, s := range t.Settings {
		out.Settings = append(out.Settings, &apiv1.GameserverSettingSchema{
			Key: s.Key, Label: s.Label, Description: s.Description, Type: settingTypes[s.Type], DefaultValue: s.Default,
			Required: s.Required, Min: s.Min, Max: s.Max, MinLength: uint32(s.MinLength), MaxLength: uint32(s.MaxLength),
			Pattern: s.Pattern, Options: s.Options, Immutable: s.Immutable,
		})
	}
	for _, p := range t.Ports {
		out.Ports = append(out.Ports, &apiv1.GameserverTemplatePort{Name: p.Name, Protocol: p.Protocol, Setting: p.Setting})
	}
	return out
}

var states = map[string]apiv1.GameserverInstanceState{
	gameservers.StateInstalling:      apiv1.GameserverInstanceState_GAMESERVER_INSTANCE_STATE_INSTALLING,
	gameservers.StateInstalled:       apiv1.GameserverInstanceState_GAMESERVER_INSTANCE_STATE_INSTALLED,
	gameservers.StateInstallFailed:   apiv1.GameserverInstanceState_GAMESERVER_INSTANCE_STATE_INSTALL_FAILED,
	gameservers.StateUpdating:        apiv1.GameserverInstanceState_GAMESERVER_INSTANCE_STATE_UPDATING,
	gameservers.StateUpdateFailed:    apiv1.GameserverInstanceState_GAMESERVER_INSTANCE_STATE_UPDATE_FAILED,
	gameservers.StateUninstalling:    apiv1.GameserverInstanceState_GAMESERVER_INSTANCE_STATE_UNINSTALLING,
	gameservers.StateUninstallFailed: apiv1.GameserverInstanceState_GAMESERVER_INSTANCE_STATE_UNINSTALL_FAILED,
}

var statuses = map[string]apiv1.GameserverRunStatus{
	gameservers.StatusRunning:      apiv1.GameserverRunStatus_GAMESERVER_RUN_STATUS_RUNNING,
	gameservers.StatusStopped:      apiv1.GameserverRunStatus_GAMESERVER_RUN_STATUS_STOPPED,
	gameservers.StatusStarting:     apiv1.GameserverRunStatus_GAMESERVER_RUN_STATUS_STARTING,
	gameservers.StatusStopping:     apiv1.GameserverRunStatus_GAMESERVER_RUN_STATUS_STOPPING,
	gameservers.StatusFailed:       apiv1.GameserverRunStatus_GAMESERVER_RUN_STATUS_FAILED,
	gameservers.StatusNotInstalled: apiv1.GameserverRunStatus_GAMESERVER_RUN_STATUS_NOT_INSTALLED,
}

// serverNames caches server names within one request.
type serverNames struct {
	s     *Service
	names map[uuid.UUID]string
}

func (n *serverNames) get(ctx context.Context, id uuid.UUID) string {
	if n.names == nil {
		n.names = map[uuid.UUID]string{}
	}
	if v, ok := n.names[id]; ok {
		return v
	}
	name := ""
	if srv, err := n.s.o.Servers.GetServer(ctx, id); err == nil {
		name = srv.Name
	}
	n.names[id] = name
	return name
}

func (s *Service) instanceToProto(ctx context.Context, names *serverNames, i gameservers.Instance) *apiv1.GameserverInstance {
	out := &apiv1.GameserverInstance{
		Id: i.ID.String(), ServerId: i.ServerID.String(), ServerName: names.get(ctx, i.ServerID), Name: i.Name,
		TemplateId: i.TemplateID, GameVersion: i.GameVersion, State: states[i.State], Status: statuses[i.Status],
		Settings: i.SettingsMap, SecretKeys: i.SecretKeys, InstalledBuild: i.InstalledBuild, LatestBuild: i.LatestBuild,
		UpdateAvailable: i.UpdateAvailable, Error: i.Error, Version: i.Version, ServerConnected: s.o.Service.IsConnected(i.ServerID),
		CreatedBy: i.CreatedBy, CreatedAt: timestamppb.New(i.CreatedAt), UpdatedAt: timestamppb.New(i.UpdatedAt),
	}
	if t, err := s.o.Service.Template(i.TemplateID); err == nil {
		out.TemplateName = t.Name
	}
	if i.StatusAt != nil {
		out.StatusAt = timestamppb.New(*i.StatusAt)
	}
	if i.UpdateCheckedAt != nil {
		out.UpdateCheckedAt = timestamppb.New(*i.UpdateCheckedAt)
	}
	if i.JobID.Valid {
		out.JobId = i.JobID.UUID.String()
	}
	if i.PlayersOnline.Valid {
		out.PlayersKnown, out.PlayersOnline = true, uint32(max(i.PlayersOnline.Int32, 0))
		if i.PlayersMax.Valid {
			out.PlayersMax = uint32(max(i.PlayersMax.Int32, 0))
		}
	}
	for _, p := range i.PortList {
		out.Ports = append(out.Ports, &apiv1.GameserverInstancePort{Name: p.Name, Protocol: p.Protocol, Port: p.Port})
	}
	return out
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
