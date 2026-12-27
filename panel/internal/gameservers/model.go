package gameservers

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/db/sqlc"
	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// Instance states (gameserver_instances.state).
const (
	StateInstalling      = "installing"
	StateInstalled       = "installed"
	StateInstallFailed   = "install_failed"
	StateUpdating        = "updating"
	StateUpdateFailed    = "update_failed"
	StateUninstalling    = "uninstalling"
	StateUninstallFailed = "uninstall_failed"
)

// Run status values (gameserver_instances.status).
const (
	StatusUnknown      = "unknown"
	StatusRunning      = "running"
	StatusStopped      = "stopped"
	StatusStarting     = "starting"
	StatusStopping     = "stopping"
	StatusFailed       = "failed"
	StatusNotInstalled = "not_installed"
)

// Job kinds.
const (
	JobInstall     = "gameservers.install"
	JobUpdate      = "gameservers.update"
	JobUninstall   = "gameservers.uninstall"
	JobUpdateCheck = "gameservers.update_check"
)

// Port is a resolved port of an instance (gameserver_instances.ports).
type Port struct {
	Name     string `json:"name"`
	Protocol string `json:"protocol"`
	Port     uint32 `json:"port"`
}

// Instance is a gameserver_instances row with decoded JSON columns.
type Instance struct {
	sqlc.GameserverInstance
	SettingsMap map[string]string
	PortList    []Port
}

// Operable reports whether the game is installed (start/stop/settings).
func (i Instance) Operable() bool {
	return i.State == StateInstalled || i.State == StateUpdateFailed
}

func decodeInstance(r sqlc.GameserverInstance) (Instance, error) {
	inst := Instance{GameserverInstance: r, SettingsMap: map[string]string{}}
	if len(r.Settings) > 0 {
		if err := json.Unmarshal(r.Settings, &inst.SettingsMap); err != nil {
			return Instance{}, fmt.Errorf("instance %s: settings: %w", r.ID, err)
		}
	}
	if len(r.Ports) > 0 {
		if err := json.Unmarshal(r.Ports, &inst.PortList); err != nil {
			return Instance{}, fmt.Errorf("instance %s: ports: %w", r.ID, err)
		}
	}
	return inst, nil
}

func decodeInstances(rows []sqlc.GameserverInstance) ([]Instance, error) {
	out := make([]Instance, 0, len(rows))
	for _, r := range rows {
		i, err := decodeInstance(r)
		if err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, nil
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func portsJSON(ps []Port) []byte {
	if ps == nil {
		ps = []Port{}
	}
	return mustJSON(ps)
}

func settingsJSON(m map[string]string) []byte {
	if m == nil {
		m = map[string]string{}
	}
	return mustJSON(m)
}

func portsFromCatalog(ps []gamecatalog.ResolvedPort) []Port {
	out := make([]Port, 0, len(ps))
	for _, p := range ps {
		out = append(out, Port{Name: p.Name, Protocol: p.Protocol, Port: p.Port})
	}
	return out
}

func portsFromAgent(ps []*agentv1.GameserverPort) []Port {
	out := make([]Port, 0, len(ps))
	for _, p := range ps {
		out = append(out, Port{Name: stripNUL(p.GetName()), Protocol: stripNUL(p.GetProtocol()), Port: p.GetPort()})
	}
	return out
}

// StatusOf maps the agent run state.
func StatusOf(s agentv1.GameserverRunState) string {
	switch s {
	case agentv1.GameserverRunState_GAMESERVER_RUN_STATE_RUNNING:
		return StatusRunning
	case agentv1.GameserverRunState_GAMESERVER_RUN_STATE_STOPPED:
		return StatusStopped
	case agentv1.GameserverRunState_GAMESERVER_RUN_STATE_STARTING:
		return StatusStarting
	case agentv1.GameserverRunState_GAMESERVER_RUN_STATE_STOPPING:
		return StatusStopping
	case agentv1.GameserverRunState_GAMESERVER_RUN_STATE_FAILED:
		return StatusFailed
	case agentv1.GameserverRunState_GAMESERVER_RUN_STATE_NOT_INSTALLED:
		return StatusNotInstalled
	}
	return StatusUnknown
}

func playersOf(a *agentv1.GameserverInstance) (pgtype.Int4, pgtype.Int4) {
	if !a.GetPlayersKnown() {
		return pgtype.Int4{}, pgtype.Int4{}
	}
	return pgtype.Int4{Int32: int32(min(a.GetPlayersOnline(), 1<<30)), Valid: true},
		pgtype.Int4{Int32: int32(min(a.GetPlayersMax(), 1<<30)), Valid: true}
}

// publicFromAgent returns the non-secret settings reported by the agent,
// filtered through the template (defense in depth: a secret key reported in
// settings is dropped).
func publicFromAgent(t *gamecatalog.Template, a *agentv1.GameserverInstance) (map[string]string, []string) {
	pub := map[string]string{}
	for k, v := range a.GetSettings() {
		if s, ok := t.Setting(k); ok && s.Type != gamecatalog.TypeSecret {
			pub[stripNUL(k)] = stripNUL(v)
		}
	}
	var keys []string
	for _, k := range a.GetSecretKeys() {
		if s, ok := t.Setting(k); ok && s.Type == gamecatalog.TypeSecret {
			keys = append(keys, stripNUL(k))
		}
	}
	sort.Strings(keys)
	if keys == nil {
		keys = []string{}
	}
	return pub, keys
}
