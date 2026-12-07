package updates

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
	apiv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/api/v1"
)

// Job kinds.
const (
	KindRefresh = "updates.refresh"
	KindInstall = "updates.install"
	KindReboot  = "updates.reboot"
)

// Install modes and reboot policies as stored in job payloads.
const (
	ModeAll      = "all"
	ModeSecurity = "security"
	ModeNames    = "names"

	RebootNever      = "never"
	RebootIfRequired = "if_required"
	RebootAlways     = "always"
)

// RefreshPayload is the payload of updates.refresh.
type RefreshPayload struct {
	ServerID uuid.UUID `json:"server_id"`
}

// InstallPayload is the payload of updates.install.
type InstallPayload struct {
	ServerID     uuid.UUID `json:"server_id"`
	Mode         string    `json:"mode"`
	Names        []string  `json:"names,omitempty"`
	Autoremove   bool      `json:"autoremove"`
	RebootPolicy string    `json:"reboot_policy"`
	RequestedBy  string    `json:"requested_by"`
}

// RebootPayload is the payload of updates.reboot.
type RebootPayload struct {
	ServerID     uuid.UUID `json:"server_id"`
	DelaySeconds uint32    `json:"delay_seconds"`
	RequestedBy  string    `json:"requested_by"`
}

// packageNameRe accepts Debian, RPM and Arch package names with an optional
// ":arch" qualifier. It is deliberately strict (SECURITY.md 4.3); the agent
// validates again.
var packageNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+._@-]{0,127}(:[a-z0-9_]{1,16})?$`)

// ValidatePackageNames checks names for INSTALL_MODE_NAMES.
func ValidatePackageNames(names []string, limit int) error {
	if len(names) == 0 {
		return errors.New("names must not be empty for mode NAMES")
	}
	if len(names) > limit {
		return fmt.Errorf("at most %d package names allowed", limit)
	}
	seen := make(map[string]struct{}, len(names))
	for _, n := range names {
		if !packageNameRe.MatchString(n) {
			return fmt.Errorf("invalid package name %q", truncate(n, 64))
		}
		if _, dup := seen[n]; dup {
			return fmt.Errorf("duplicate package name %q", n)
		}
		seen[n] = struct{}{}
	}
	return nil
}

func (p InstallPayload) validate(maxNames int) error {
	if p.ServerID == uuid.Nil {
		return errors.New("server_id missing")
	}
	switch p.Mode {
	case ModeAll, ModeSecurity:
		if len(p.Names) > 0 {
			return errors.New("names are only allowed with mode NAMES")
		}
	case ModeNames:
		if err := ValidatePackageNames(p.Names, maxNames); err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid mode %q", p.Mode)
	}
	switch p.RebootPolicy {
	case RebootNever, RebootIfRequired, RebootAlways:
	default:
		return fmt.Errorf("invalid reboot policy %q", p.RebootPolicy)
	}
	return nil
}

func modeFromProto(m apiv1.InstallMode) (string, bool) {
	switch m {
	case apiv1.InstallMode_INSTALL_MODE_ALL:
		return ModeAll, true
	case apiv1.InstallMode_INSTALL_MODE_SECURITY:
		return ModeSecurity, true
	case apiv1.InstallMode_INSTALL_MODE_NAMES:
		return ModeNames, true
	}
	return "", false
}

func modeToAgent(m string) agentv1.PackageAction_Upgrade_Mode {
	switch m {
	case ModeAll:
		return agentv1.PackageAction_Upgrade_MODE_ALL
	case ModeSecurity:
		return agentv1.PackageAction_Upgrade_MODE_SECURITY
	case ModeNames:
		return agentv1.PackageAction_Upgrade_MODE_NAMES
	}
	return agentv1.PackageAction_Upgrade_MODE_UNSPECIFIED
}

func rebootPolicyFromProto(p apiv1.RebootPolicy) (string, bool) {
	switch p {
	case apiv1.RebootPolicy_REBOOT_POLICY_NEVER:
		return RebootNever, true
	case apiv1.RebootPolicy_REBOOT_POLICY_IF_REQUIRED:
		return RebootIfRequired, true
	case apiv1.RebootPolicy_REBOOT_POLICY_ALWAYS:
		return RebootAlways, true
	}
	return "", false
}

// storedUpdate is one entry of server_updates.updates.
type storedUpdate struct {
	Name     string `json:"name"`
	Arch     string `json:"arch,omitempty"`
	Current  string `json:"current,omitempty"`
	New      string `json:"new"`
	Origin   string `json:"origin,omitempty"`
	Security bool   `json:"security,omitempty"`
	Severity string `json:"severity,omitempty"`
}

// fromAgentUpgrades converts and sanitizes the agent's list (the agent is not
// fully trusted: sizes and strings are bounded). Security updates come first.
func fromAgentUpgrades(in []*agentv1.PackageUpgrade, limit int) (out []storedUpdate, security int) {
	out = make([]storedUpdate, 0, min(len(in), limit))
	for _, u := range in {
		if u.GetName() == "" {
			continue
		}
		if len(out) >= limit {
			break
		}
		su := storedUpdate{
			Name: clean(u.GetName(), 128), Arch: clean(u.GetArch(), 32), Current: clean(u.GetCurrentVersion(), 128),
			New: clean(u.GetCandidateVersion(), 128), Origin: clean(u.GetRepository(), 128), Security: u.GetSecurity(),
			Severity: clean(u.GetSeverity(), 32),
		}
		if su.Security {
			security++
		}
		out = append(out, su)
	}
	// Stable partition: security first, otherwise keep the agent's order.
	sorted := make([]storedUpdate, 0, len(out))
	for _, u := range out {
		if u.Security {
			sorted = append(sorted, u)
		}
	}
	for _, u := range out {
		if !u.Security {
			sorted = append(sorted, u)
		}
	}
	return sorted, security
}

func (u storedUpdate) proto() *apiv1.PackageUpdate {
	return &apiv1.PackageUpdate{Name: u.Name, Arch: u.Arch, CurrentVersion: u.Current, NewVersion: u.New,
		Origin: u.Origin, Security: u.Security, Severity: u.Severity}
}

// lastUpgrade is server_updates.last_upgrade and the result of updates.install.
type lastUpgrade struct {
	JobID          string    `json:"job_id"`
	Status         string    `json:"status"` // succeeded | failed | canceled | unknown
	StartedAt      time.Time `json:"started_at"`
	FinishedAt     time.Time `json:"finished_at"`
	Mode           string    `json:"mode"`
	UpgradedCount  int       `json:"upgraded_count"`
	Upgraded       []string  `json:"upgraded,omitempty"`
	Failed         []string  `json:"failed,omitempty"`
	Error          string    `json:"error,omitempty"`
	RebootRequired bool      `json:"reboot_required"`
	Rebooted       bool      `json:"rebooted"`
	RequestedBy    string    `json:"requested_by,omitempty"`
}

const maxListedPackages = 500

func (l lastUpgrade) proto() *apiv1.UpgradeSummary {
	st := apiv1.UpgradeStatus_UPGRADE_STATUS_UNSPECIFIED
	switch l.Status {
	case "succeeded":
		st = apiv1.UpgradeStatus_UPGRADE_STATUS_SUCCEEDED
	case "failed":
		st = apiv1.UpgradeStatus_UPGRADE_STATUS_FAILED
	case "canceled":
		st = apiv1.UpgradeStatus_UPGRADE_STATUS_CANCELED
	}
	// "unknown" (interrupted upgrade) has no enum value of its own and is
	// reported as UNSPECIFIED; Error explains it.
	return &apiv1.UpgradeSummary{
		JobId: l.JobID, Status: st, StartedAt: ts(l.StartedAt), FinishedAt: ts(l.FinishedAt),
		UpgradedCount: uint32(l.UpgradedCount),
		Upgraded:      l.Upgraded, Failed: l.Failed, Error: l.Error, RebootRequired: l.RebootRequired, Rebooted: l.Rebooted,
		RequestedBy: l.RequestedBy,
	}
}

func cleanList(in []string, maxItems, maxLen int) []string {
	out := make([]string, 0, min(len(in), maxItems))
	for _, s := range in {
		if len(out) >= maxItems {
			break
		}
		if s = clean(s, maxLen); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// clean removes control characters and bounds the length.
func clean(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == utf8.RuneError {
			return -1
		}
		return r
	}, s)
	return truncate(s, n)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

func ts(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

func tsPtr(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only called with plain structs/slices
	}
	return b
}
