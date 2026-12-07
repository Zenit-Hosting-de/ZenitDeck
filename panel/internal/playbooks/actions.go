package playbooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/panel/internal/accounts"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/drift"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/firewall"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/serviceunits"
	"github.com/zenit-hosting-de/zenitdeck/panel/internal/updates"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ActionKind names the typed action of a step. Every kind maps to exactly one
// existing ActionEnvelope action (proto/zenitdeck/agent/v1); firewall is
// applied through panel/internal/firewall (rollback timer and confirmation
// over a new connection).
type ActionKind string

// Action kinds.
const (
	KindPackages       ActionKind = "packages"        // PackageStateAction.Ensure
	KindPackageUpgrade ActionKind = "package_upgrade" // PackageAction.Upgrade
	KindService        ActionKind = "service"         // ServiceAction.Control
	KindSysctl         ActionKind = "sysctl"          // SysctlAction.Apply
	KindTimeSync       ActionKind = "time_sync"       // TimeSyncConfigure
	KindUser           ActionKind = "user"            // UserAction.CreateUser
	KindSudo           ActionKind = "sudo"            // UserAction.SetSudo
	KindSSHKeys        ActionKind = "ssh_keys"        // SSHKeyAction.SetManagedKeys
	KindFirewall       ActionKind = "firewall"        // FirewallAction.Apply via firewall.Manager
)

// spec is the typed, validated action of a kind.
type spec interface {
	validate(lim Limits) error
	summary() string
}

var kinds = map[ActionKind]func() spec{
	KindPackages:       func() spec { return &PackagesSpec{} },
	KindPackageUpgrade: func() spec { return &PackageUpgradeSpec{} },
	KindService:        func() spec { return &ServiceSpec{} },
	KindSysctl:         func() spec { return &SysctlSpec{} },
	KindTimeSync:       func() spec { return &TimeSyncSpec{} },
	KindUser:           func() spec { return &UserSpec{} },
	KindSudo:           func() spec { return &SudoSpec{} },
	KindSSHKeys:        func() spec { return &SSHKeysSpec{} },
	KindFirewall:       func() spec { return &FirewallSpec{} },
}

// Kinds returns the supported action kinds (sorted).
func Kinds() []ActionKind {
	out := slices.Collect(maps.Keys(kinds))
	slices.Sort(out)
	return out
}

// Rendered is a step action with parameters substituted, decoded and
// validated.
type Rendered struct {
	Kind ActionKind `json:"kind"`
	// Action is the normalized spec as JSON.
	Action  json.RawMessage `json:"action"`
	Summary string          `json:"summary"`
}

// Render substitutes the parameters into the step action, decodes it strictly
// into the typed spec of its kind and validates it.
func Render(s Step, vals Values, lim Limits) (Rendered, error) {
	mk, ok := kinds[s.Kind]
	if !ok {
		return Rendered{}, invalidf("unknown action kind %q", truncate(string(s.Kind), 30))
	}
	raw, err := substitute(s.Action, vals)
	if err != nil {
		return Rendered{}, err
	}
	sp := mk()
	if err := decodeStrict(raw, sp); err != nil {
		return Rendered{}, invalidf("%s action: %v", s.Kind, err)
	}
	if err := sp.validate(lim); err != nil {
		if errors.Is(err, ErrInvalid) {
			return Rendered{}, err
		}
		return Rendered{}, invalidf("%s action: %v", s.Kind, err)
	}
	out, err := json.Marshal(sp)
	if err != nil {
		return Rendered{}, err
	}
	return Rendered{Kind: s.Kind, Action: out, Summary: sp.summary()}, nil
}

// checkFields decodes an action with unresolved references only far enough to
// reject unknown field names (values are checked at plan time).
func checkFields(k ActionKind, raw json.RawMessage) error {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return invalidf("action must be a JSON object")
	}
	fields := jsonFields(kinds[k]())
	for name := range obj {
		if !slices.Contains(fields, name) {
			return invalidf("%s action: unknown field %q", k, truncate(name, 40))
		}
	}
	return nil
}

// decode returns the typed spec of a rendered action.
func (r Rendered) decode() (spec, error) {
	mk, ok := kinds[r.Kind]
	if !ok {
		return nil, fmt.Errorf("unknown action kind %q", r.Kind)
	}
	sp := mk()
	if err := decodeStrict(r.Action, sp); err != nil {
		return nil, err
	}
	return sp, nil
}

// ---- packages ---------------------------------------------------------------

// PackagesSpec ensures packages are installed/removed.
type PackagesSpec struct {
	Install        []string `json:"install,omitempty"`
	Remove         []string `json:"remove,omitempty"`
	TimeoutSeconds uint32   `json:"timeout_seconds,omitempty"`
}

func (p *PackagesSpec) validate(lim Limits) error {
	if len(p.Install) == 0 && len(p.Remove) == 0 {
		return errors.New("install or remove is required")
	}
	for _, l := range [][]string{p.Install, p.Remove} {
		if len(l) > 0 {
			if err := updates.ValidatePackageNames(l, lim.MaxPackageNames); err != nil {
				return err
			}
		}
	}
	for _, n := range p.Install {
		if slices.Contains(p.Remove, n) {
			return fmt.Errorf("package %q is both installed and removed", n)
		}
	}
	if p.TimeoutSeconds > 7200 {
		return errors.New("timeout_seconds must be at most 7200")
	}
	return nil
}

func (p *PackagesSpec) summary() string {
	var parts []string
	if len(p.Install) > 0 {
		parts = append(parts, "install "+strings.Join(p.Install, ", "))
	}
	if len(p.Remove) > 0 {
		parts = append(parts, "remove "+strings.Join(p.Remove, ", "))
	}
	return strings.Join(parts, "; ")
}

func (p *PackagesSpec) set(e *agentv1.ActionEnvelope) {
	e.Action = &agentv1.ActionEnvelope_PackageState{PackageState: &agentv1.PackageStateAction{
		Op: &agentv1.PackageStateAction_Ensure_{Ensure: &agentv1.PackageStateAction_Ensure{
			Install: p.Install, Remove: p.Remove, TimeoutSeconds: p.TimeoutSeconds}}}}
}

// PackageUpgradeSpec upgrades packages.
type PackageUpgradeSpec struct {
	Mode           string   `json:"mode"` // all | security | names
	Names          []string `json:"names,omitempty"`
	Autoremove     bool     `json:"autoremove,omitempty"`
	TimeoutSeconds uint32   `json:"timeout_seconds,omitempty"`
}

func (p *PackageUpgradeSpec) validate(lim Limits) error {
	switch p.Mode {
	case "all", "security":
		if len(p.Names) > 0 {
			return errors.New("names are only allowed with mode names")
		}
	case "names":
		if err := updates.ValidatePackageNames(p.Names, lim.MaxPackageNames); err != nil {
			return err
		}
	default:
		return errors.New("mode must be all, security or names")
	}
	if p.TimeoutSeconds > 7200 {
		return errors.New("timeout_seconds must be at most 7200")
	}
	return nil
}

func (p *PackageUpgradeSpec) summary() string {
	if p.Mode == "names" {
		return "upgrade " + strings.Join(p.Names, ", ")
	}
	return "upgrade " + p.Mode + " packages"
}

func (p *PackageUpgradeSpec) set(e *agentv1.ActionEnvelope) {
	mode := map[string]agentv1.PackageAction_Upgrade_Mode{
		"all": agentv1.PackageAction_Upgrade_MODE_ALL, "security": agentv1.PackageAction_Upgrade_MODE_SECURITY,
		"names": agentv1.PackageAction_Upgrade_MODE_NAMES}[p.Mode]
	e.Action = &agentv1.ActionEnvelope_Packages{Packages: &agentv1.PackageAction{Op: &agentv1.PackageAction_Upgrade_{
		Upgrade: &agentv1.PackageAction_Upgrade{Mode: mode, Names: p.Names, Autoremove: p.Autoremove, TimeoutSeconds: p.TimeoutSeconds}}}}
}

// ---- service ----------------------------------------------------------------

var unitOps = map[string]agentv1.UnitOperation{
	"start": agentv1.UnitOperation_UNIT_OPERATION_START, "stop": agentv1.UnitOperation_UNIT_OPERATION_STOP,
	"restart": agentv1.UnitOperation_UNIT_OPERATION_RESTART, "reload": agentv1.UnitOperation_UNIT_OPERATION_RELOAD,
	"enable": agentv1.UnitOperation_UNIT_OPERATION_ENABLE, "disable": agentv1.UnitOperation_UNIT_OPERATION_DISABLE,
}

// ServiceSpec controls a systemd unit.
type ServiceSpec struct {
	Unit      string `json:"unit"`
	Operation string `json:"operation"`
}

func (s *ServiceSpec) validate(Limits) error {
	if err := serviceunits.ValidateUnitName(s.Unit); err != nil {
		return err
	}
	if _, ok := unitOps[s.Operation]; !ok {
		return errors.New("operation must be start, stop, restart, reload, enable or disable")
	}
	return nil
}

func (s *ServiceSpec) summary() string { return s.Operation + " " + s.Unit }

func (s *ServiceSpec) set(e *agentv1.ActionEnvelope) {
	e.Action = &agentv1.ActionEnvelope_Service{Service: &agentv1.ServiceAction{Op: &agentv1.ServiceAction_Control{
		Control: &agentv1.ControlUnit{Unit: s.Unit, Op: unitOps[s.Operation]}}}}
}

// ---- sysctl -----------------------------------------------------------------

// SysctlSpec sets kernel parameters.
type SysctlSpec struct {
	Values map[string]string `json:"values"`
	// Persist (default true) writes a sysctl.d drop-in.
	Persist *bool `json:"persist,omitempty"`
}

func (s *SysctlSpec) validate(Limits) error {
	if len(s.Values) == 0 || len(s.Values) > 64 {
		return errors.New("values needs 1 to 64 entries")
	}
	out := make(map[string]string, len(s.Values))
	for k, v := range s.Values {
		nk, err := drift.NormalizeSysctlKey(k)
		if err != nil {
			return err
		}
		nv, err := drift.NormalizeSysctlValue(v)
		if err != nil {
			return fmt.Errorf("%s: %w", nk, err)
		}
		if _, dup := out[nk]; dup {
			return fmt.Errorf("duplicate sysctl key %q", nk)
		}
		out[nk] = nv
	}
	s.Values = out
	if s.Persist == nil {
		t := true
		s.Persist = &t
	}
	return nil
}

func (s *SysctlSpec) summary() string {
	keys := slices.Sorted(maps.Keys(s.Values))
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+s.Values[k])
	}
	return "sysctl " + strings.Join(parts, ", ")
}

func (s *SysctlSpec) set(e *agentv1.ActionEnvelope) {
	e.Action = &agentv1.ActionEnvelope_Sysctl{Sysctl: &agentv1.SysctlAction{Op: &agentv1.SysctlAction_Apply_{
		Apply: &agentv1.SysctlAction_Apply{Values: s.Values, Persist: s.Persist == nil || *s.Persist}}}}
}

// ---- time sync --------------------------------------------------------------

// TimeSyncSpec configures the NTP servers (and enables time sync).
type TimeSyncSpec struct {
	Servers []string `json:"servers"`
}

func (t *TimeSyncSpec) validate(Limits) error {
	if len(t.Servers) == 0 || len(t.Servers) > 16 {
		return errors.New("servers needs 1 to 16 entries")
	}
	seen := map[string]bool{}
	for i, s := range t.Servers {
		n, err := drift.ValidateTimeServer(s)
		if err != nil {
			return err
		}
		if seen[n] {
			return fmt.Errorf("duplicate time server %q", n)
		}
		seen[n] = true
		t.Servers[i] = n
	}
	return nil
}

func (t *TimeSyncSpec) summary() string { return "time sync via " + strings.Join(t.Servers, ", ") }

func (t *TimeSyncSpec) set(e *agentv1.ActionEnvelope) {
	e.Action = &agentv1.ActionEnvelope_TimeSyncConfigure{TimeSyncConfigure: &agentv1.TimeSyncConfigure{Servers: t.Servers}}
}

// ---- users ------------------------------------------------------------------

var shellRe = regexp.MustCompile(`^/[A-Za-z0-9/_.-]{1,63}$`)

// UserSpec creates a local user.
type UserSpec struct {
	Name    string   `json:"name"`
	Groups  []string `json:"groups,omitempty"`
	Shell   string   `json:"shell,omitempty"`
	Comment string   `json:"comment,omitempty"`
	// CreateHome (default true).
	CreateHome *bool `json:"create_home,omitempty"`
}

func (u *UserSpec) validate(lim Limits) error {
	if err := accounts.ValidateUnixName(u.Name); err != nil {
		return err
	}
	if len(u.Groups) > 32 {
		return errors.New("at most 32 groups")
	}
	for _, g := range u.Groups {
		if err := accounts.ValidateUnixName(g); err != nil {
			return err
		}
	}
	if u.Shell != "" {
		if !shellRe.MatchString(u.Shell) || strings.Contains(u.Shell, "..") {
			return fmt.Errorf("invalid shell %q", truncate(u.Shell, 64))
		}
		if len(lim.AllowedShells) > 0 && !slices.Contains(lim.AllowedShells, u.Shell) {
			return fmt.Errorf("shell %q is not allowed", truncate(u.Shell, 64))
		}
	}
	if err := accounts.ValidateGECOS(u.Comment); err != nil {
		return err
	}
	if u.CreateHome == nil {
		t := true
		u.CreateHome = &t
	}
	return nil
}

func (u *UserSpec) summary() string {
	s := "create user " + u.Name
	if len(u.Groups) > 0 {
		s += " (" + strings.Join(u.Groups, ", ") + ")"
	}
	return s
}

func (u *UserSpec) set(e *agentv1.ActionEnvelope) {
	e.Action = &agentv1.ActionEnvelope_Users{Users: &agentv1.UserAction{Op: &agentv1.UserAction_CreateUser_{
		CreateUser: &agentv1.UserAction_CreateUser{Name: u.Name, Groups: u.Groups, Shell: u.Shell, Comment: u.Comment,
			CreateHome: u.CreateHome == nil || *u.CreateHome}}}}
}

var sudoLevels = map[string]agentv1.SudoLevel{
	"none": agentv1.SudoLevel_SUDO_LEVEL_NONE, "full": agentv1.SudoLevel_SUDO_LEVEL_FULL, "nopasswd": agentv1.SudoLevel_SUDO_LEVEL_NOPASSWD,
}

// SudoSpec sets the sudo level of a user.
type SudoSpec struct {
	User  string `json:"user"`
	Level string `json:"level"`
}

func (s *SudoSpec) validate(Limits) error {
	if err := accounts.ValidateUnixName(s.User); err != nil {
		return err
	}
	if _, ok := sudoLevels[s.Level]; !ok {
		return errors.New("level must be none, full or nopasswd")
	}
	return nil
}

func (s *SudoSpec) summary() string { return "sudo " + s.Level + " for " + s.User }

func (s *SudoSpec) set(e *agentv1.ActionEnvelope) {
	e.Action = &agentv1.ActionEnvelope_Users{Users: &agentv1.UserAction{Op: &agentv1.UserAction_SetSudo_{
		SetSudo: &agentv1.UserAction_SetSudo{Name: s.User, Level: sudoLevels[s.Level]}}}}
}

// SSHKeysSpec sets the panel managed authorized keys of a user (replaces the
// managed block; keys outside it are kept by the agent).
type SSHKeysSpec struct {
	User string `json:"user"`
	// Keys are authorized_keys lines ("ssh-ed25519 AAAA... comment"); options
	// are not supported.
	Keys []string `json:"keys"`
}

func (s *SSHKeysSpec) validate(lim Limits) error {
	if err := accounts.ValidateUnixName(s.User); err != nil {
		return err
	}
	if len(s.Keys) == 0 || len(s.Keys) > 64 {
		return errors.New("keys needs 1 to 64 entries")
	}
	seen := map[string]bool{}
	for i, k := range s.Keys {
		pk, err := accounts.ParsePublicKey(k, lim.KeyPolicy)
		if err != nil {
			return fmt.Errorf("key %d: %w", i+1, err)
		}
		if seen[pk.Fingerprint] {
			return fmt.Errorf("key %d: duplicate key", i+1)
		}
		seen[pk.Fingerprint] = true
		s.Keys[i] = accounts.KeyLine(pk.Type+" "+pk.Base64, pk.Comment)
	}
	return nil
}

func (s *SSHKeysSpec) summary() string {
	return "set " + strconv.Itoa(len(s.Keys)) + " SSH key(s) for " + s.User
}

func (s *SSHKeysSpec) set(e *agentv1.ActionEnvelope) {
	keys := make([]*agentv1.AuthorizedKey, 0, len(s.Keys))
	for _, line := range s.Keys {
		f := strings.SplitN(line, " ", 3)
		k := &agentv1.AuthorizedKey{Type: f[0]}
		if len(f) > 1 {
			k.Key = f[1]
		}
		if len(f) > 2 {
			k.Comment = f[2]
		}
		keys = append(keys, k)
	}
	e.Action = &agentv1.ActionEnvelope_SshKeys{SshKeys: &agentv1.SSHKeyAction{Op: &agentv1.SSHKeyAction_SetManagedKeys_{
		SetManagedKeys: &agentv1.SSHKeyAction_SetManagedKeys{User: s.User, Keys: keys}}}}
}

// ---- firewall ---------------------------------------------------------------

// Port is a port or a range: a JSON number (22) or string ("22", "8000-8080").
type Port struct {
	From uint16
	To   uint16
}

// UnmarshalJSON implements json.Unmarshaler.
func (p *Port) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	from, to, isRange := strings.Cut(s, "-")
	f, err := strconv.ParseUint(from, 10, 16)
	if err != nil || f == 0 {
		return fmt.Errorf("invalid port %q", truncate(s, 20))
	}
	p.From = uint16(f)
	if isRange {
		t, err := strconv.ParseUint(to, 10, 16)
		if err != nil || t < f {
			return fmt.Errorf("invalid port range %q", truncate(s, 20))
		}
		p.To = uint16(t)
	}
	return nil
}

// MarshalJSON implements json.Marshaler.
func (p Port) MarshalJSON() ([]byte, error) {
	if p.To == 0 || p.To == p.From {
		return []byte(strconv.Itoa(int(p.From))), nil
	}
	return json.Marshal(fmt.Sprintf("%d-%d", p.From, p.To))
}

// FirewallRule is one rule of a FirewallSpec.
type FirewallRule struct {
	Direction    string   `json:"direction,omitempty"` // in (default) | out
	Action       string   `json:"action"`              // accept | drop | reject
	Protocol     string   `json:"protocol"`            // tcp | udp | icmp | any
	Ports        []Port   `json:"ports,omitempty"`
	Sources      []string `json:"sources,omitempty"`
	Destinations []string `json:"destinations,omitempty"`
	Comment      string   `json:"comment,omitempty"`
}

// FirewallSpec is the complete managed ruleset of a server (replaces it).
type FirewallSpec struct {
	InputPolicy string         `json:"input_policy"` // accept | drop
	Rules       []FirewallRule `json:"rules,omitempty"`
	// RollbackAfterSeconds of the apply (0 = firewall default).
	RollbackAfterSeconds uint32 `json:"rollback_after_seconds,omitempty"`
}

// Ruleset converts the spec to the normalized firewall ruleset.
func (f *FirewallSpec) Ruleset(lim firewall.Limits) (firewall.Ruleset, error) {
	rs := firewall.Ruleset{InputPolicy: firewall.Policy(f.InputPolicy)}
	for _, r := range f.Rules {
		dir := r.Direction
		if dir == "" {
			dir = string(firewall.DirectionIn)
		}
		fr := firewall.Rule{Direction: firewall.Direction(dir), Action: firewall.Verdict(r.Action),
			Protocol: firewall.Protocol(r.Protocol), Sources: r.Sources, Destinations: r.Destinations, Comment: r.Comment}
		for _, p := range r.Ports {
			fr.Ports = append(fr.Ports, firewall.PortRange{From: p.From, To: p.To})
		}
		rs.Rules = append(rs.Rules, fr)
	}
	return firewall.Normalize(rs, lim)
}

func (f *FirewallSpec) validate(lim Limits) error {
	if f.RollbackAfterSeconds != 0 && (f.RollbackAfterSeconds < 10 || f.RollbackAfterSeconds > 3600) {
		return errors.New("rollback_after_seconds must be 0 or between 10 and 3600")
	}
	_, err := f.Ruleset(lim.Firewall)
	return err
}

func (f *FirewallSpec) summary() string {
	var allow []string
	for _, r := range f.Rules {
		if r.Action != "accept" {
			continue
		}
		var ports []string
		for _, p := range r.Ports {
			b, _ := p.MarshalJSON()
			ports = append(ports, strings.Trim(string(b), `"`))
		}
		sort.Strings(ports)
		desc := r.Protocol
		if len(ports) > 0 {
			desc += "/" + strings.Join(ports, ",")
		}
		allow = append(allow, desc)
	}
	s := "firewall policy " + f.InputPolicy
	if len(allow) > 0 {
		s += ", allow " + strings.Join(allow, " ")
	}
	return s
}

// agentAction is implemented by the specs sent directly to the agent.
type agentAction interface {
	set(e *agentv1.ActionEnvelope)
}

var (
	_ agentAction = (*PackagesSpec)(nil)
	_ agentAction = (*PackageUpgradeSpec)(nil)
	_ agentAction = (*ServiceSpec)(nil)
	_ agentAction = (*SysctlSpec)(nil)
	_ agentAction = (*TimeSyncSpec)(nil)
	_ agentAction = (*UserSpec)(nil)
	_ agentAction = (*SudoSpec)(nil)
	_ agentAction = (*SSHKeysSpec)(nil)
)
