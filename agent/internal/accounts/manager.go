package accounts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// ErrProtected is returned for changes to protected accounts or groups.
var ErrProtected = errors.New("protected by the local agent policy")

// Options are the host bindings of a Manager (replaced in tests).
type Options struct {
	// Root is the file system root ("/" in production, a temp dir in tests).
	// It prefixes every file the agent reads or writes; command arguments
	// always carry the real paths.
	Root string
	// Runner executes commands; nil uses ExecRunner.
	Runner Runner
	// Now returns the current time; nil uses time.Now.
	Now func() time.Time
}

// Manager implements the user, group, sudo and SSH key operations.
// Changing operations are serialized.
type Manager struct {
	cfg         Config
	root        string
	runner      Runner
	now         func() time.Time
	sudoersStat func(string) (unix.Stat_t, error)
	distro      string
	progs       map[string]string
	mu          sync.Mutex
}

// New returns a Manager. With distro "auto" the distribution is read from
// /etc/os-release (unknown distributions use the search path).
func New(cfg Config, opts Options) (*Manager, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	m := &Manager{cfg: cfg, root: opts.Root, runner: opts.Runner, now: opts.Now}
	if m.root == "" {
		m.root = "/"
	}
	if m.runner == nil {
		m.runner = ExecRunner{}
	}
	if m.now == nil {
		m.now = time.Now
	}
	m.distro = cfg.Distro
	if m.distro == DistroAuto {
		m.distro = ""
		for _, p := range []string{"/etc/os-release", "/usr/lib/os-release"} {
			if data, err := readLimited(m.path(p)); err == nil {
				m.distro = ParseOSRelease(data)
				break
			}
		}
	}
	m.progs = resolvePrograms(cfg, m.distro, m.root)
	return m, nil
}

// Distro returns the detected distribution ("" if unknown).
func (m *Manager) Distro() string { return m.distro }

// Program returns the resolved path of a program ("" if unavailable).
func (m *Manager) Program(name string) string { return m.progs[name] }

func (m *Manager) path(p string) string { return filepath.Join(m.root, p) }

func (m *Manager) run(ctx context.Context, prog string, args ...string) error {
	p := m.progs[prog]
	if p == "" {
		return fmt.Errorf("program %s not available on this system", prog)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(m.cfg.CommandTimeoutSeconds)*time.Second)
	defer cancel()
	c := Command{Path: p, Args: args}
	res, err := m.runner.Run(ctx, c)
	if err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(p), err)
	}
	if res.ExitCode != 0 {
		return commandError(c, res)
	}
	return nil
}

// snapshot is a consistent read of the account databases.
type snapshot struct {
	users  []PasswdEntry
	groups []GroupEntry
	shadow map[string]ShadowEntry
	defs   LoginDefs
	shells []string
}

func (m *Manager) readOptional(p string) ([]byte, error) {
	data, err := readLimited(m.path(p))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

func (m *Manager) load() (*snapshot, error) {
	passwd, err := readLimited(m.path("/etc/passwd"))
	if err != nil {
		return nil, fmt.Errorf("read passwd: %w", err)
	}
	group, err := readLimited(m.path("/etc/group"))
	if err != nil {
		return nil, fmt.Errorf("read group: %w", err)
	}
	shadow, err := m.readOptional("/etc/shadow")
	if err != nil {
		return nil, fmt.Errorf("read shadow: %w", err)
	}
	defs, err := m.readOptional("/etc/login.defs")
	if err != nil {
		return nil, fmt.Errorf("read login.defs: %w", err)
	}
	shells, err := m.readOptional("/etc/shells")
	if err != nil {
		return nil, fmt.Errorf("read shells: %w", err)
	}
	return &snapshot{
		users: ParsePasswd(passwd), groups: ParseGroup(group), shadow: ParseShadow(shadow),
		defs: ParseLoginDefs(defs), shells: ParseShells(shells),
	}, nil
}

func (s *snapshot) user(name string) (PasswdEntry, bool) {
	for _, u := range s.users {
		if u.Name == name {
			return u, true
		}
	}
	return PasswdEntry{}, false
}

func (s *snapshot) uidUsed(uid uint32) bool {
	return slices.ContainsFunc(s.users, func(u PasswdEntry) bool { return u.UID == uid })
}

func (s *snapshot) group(name string) (GroupEntry, bool) {
	for _, g := range s.groups {
		if g.Name == name {
			return g, true
		}
	}
	return GroupEntry{}, false
}

func (s *snapshot) groupName(gid uint32) string {
	for _, g := range s.groups {
		if g.GID == gid {
			return g.Name
		}
	}
	return ""
}

func (s *snapshot) supplementary(user string) []string {
	var out []string
	for _, g := range s.groups {
		if slices.Contains(g.Members, user) {
			out = append(out, g.Name)
		}
	}
	sort.Strings(out)
	return out
}

func (m *Manager) protectedName(name string) bool {
	return name == "root" || slices.Contains(m.cfg.ProtectedUsers, name) || (m.cfg.ServiceUser != "" && name == m.cfg.ServiceUser)
}

func (m *Manager) protectedUser(u PasswdEntry) bool { return u.UID == 0 || m.protectedName(u.Name) }

func (m *Manager) protectedGroup(g GroupEntry) bool {
	return g.GID == 0 || g.Name == "root" || slices.Contains(m.cfg.ProtectedGroups, g.Name)
}

// checkSystem enforces the double opt-in for system accounts and groups.
func (m *Manager) checkSystem(what string, systemFlag bool) error {
	if !systemFlag {
		return fmt.Errorf("%s is a system account or group; set system to confirm", what)
	}
	if !m.cfg.AllowSystemAccounts {
		return fmt.Errorf("%s: system accounts and groups are not allowed by the local agent policy (accounts.allow_system_accounts)", what)
	}
	return nil
}

// checkTarget returns the user to change and enforces the protection rules.
func (m *Manager) checkTarget(s *snapshot, name string, systemFlag bool) (PasswdEntry, error) {
	if err := ValidateName(name); err != nil {
		return PasswdEntry{}, err
	}
	u, ok := s.user(name)
	if !ok {
		return PasswdEntry{}, fmt.Errorf("user %q does not exist", name)
	}
	if m.protectedUser(u) {
		return PasswdEntry{}, fmt.Errorf("user %q: %w", name, ErrProtected)
	}
	if !s.defs.RegularUID(u.UID) {
		if err := m.checkSystem("user "+name, systemFlag); err != nil {
			return PasswdEntry{}, err
		}
	}
	return u, nil
}

// checkMemberGroups checks that groups exist and may be assigned.
func (m *Manager) checkMemberGroups(s *snapshot, field string, groups []string) error {
	if err := validateNames(field, groups, MaxGroups); err != nil {
		return err
	}
	for _, g := range groups {
		if slices.Contains(m.cfg.DenyMemberGroups, g) {
			return fmt.Errorf("%s: group %q: %w", field, g, ErrProtected)
		}
		if _, ok := s.group(g); !ok {
			return fmt.Errorf("%s: group %q does not exist", field, g)
		}
	}
	return nil
}

func (m *Manager) checkShell(s *snapshot, shell string) error {
	if err := validatePath("shell", shell); err != nil {
		return err
	}
	if !slices.Contains(s.shells, shell) && !slices.Contains(m.cfg.ExtraShells, shell) {
		return fmt.Errorf("shell %q is neither listed in /etc/shells nor in accounts.extra_shells", shell)
	}
	return nil
}

// createParams are the derived values of CreateUser.
type createParams struct{ home, shell string }

func (m *Manager) checkCreateUser(s *snapshot, c *agentv1.UserAction_CreateUser) (createParams, error) {
	var p createParams
	name := c.GetName()
	if err := ValidateName(name); err != nil {
		return p, err
	}
	if m.protectedName(name) {
		return p, fmt.Errorf("user %q: %w", name, ErrProtected)
	}
	if _, ok := s.user(name); ok {
		return p, fmt.Errorf("user %q already exists", name)
	}
	if c.GetSystem() {
		if err := m.checkSystem("user "+name, true); err != nil {
			return p, err
		}
	}
	if c.Uid != nil {
		uid := c.GetUid()
		inRange := s.defs.RegularUID(uid)
		if c.GetSystem() {
			inRange = uid >= s.defs.SysUIDMin && uid <= s.defs.SysUIDMax
		}
		if uid == 0 || !inRange {
			return p, fmt.Errorf("uid %d is outside the allowed range", uid)
		}
		if s.uidUsed(uid) {
			return p, fmt.Errorf("uid %d is already in use", uid)
		}
	}
	if pg := c.GetPrimaryGroup(); pg != "" {
		if err := m.checkMemberGroups(s, "primary_group", []string{pg}); err != nil {
			return p, err
		}
	} else if _, ok := s.group(name); ok {
		return p, fmt.Errorf("group %q already exists; set primary_group", name)
	}
	if err := m.checkMemberGroups(s, "groups", c.GetGroups()); err != nil {
		return p, err
	}
	p.home = c.GetHome()
	if p.home == "" {
		p.home = filepath.Join(m.cfg.HomeRoots[0], name)
	}
	if err := validateHome(p.home, m.cfg.HomeRoots); err != nil {
		return p, err
	}
	p.shell = c.GetShell()
	if p.shell == "" {
		p.shell = m.cfg.DefaultShell
	}
	if err := m.checkShell(s, p.shell); err != nil {
		return p, err
	}
	return p, ValidateComment(c.GetComment())
}

// modifyPlan is the derived plan of ModifyUser.
type modifyPlan struct {
	user      PasswdEntry
	groups    []string
	setGroups bool
}

func (m *Manager) checkModifyUser(s *snapshot, c *agentv1.UserAction_ModifyUser) (modifyPlan, error) {
	var p modifyPlan
	u, err := m.checkTarget(s, c.GetName(), c.GetSystem())
	if err != nil {
		return p, err
	}
	p.user = u
	if c.GetLock() && c.GetUnlock() {
		return p, errors.New("lock and unlock are mutually exclusive")
	}
	if c.GetLock() && c.ExpireDate != nil {
		return p, errors.New("lock and expire_date are mutually exclusive")
	}
	if c.GetReplaceGroups() && (len(c.GetAddGroups()) > 0 || len(c.GetRemoveGroups()) > 0) {
		return p, errors.New("replace_groups excludes add_groups and remove_groups")
	}
	if !c.GetReplaceGroups() && len(c.GetGroups()) > 0 {
		return p, errors.New("groups requires replace_groups")
	}
	if err := m.checkMemberGroups(s, "groups", c.GetGroups()); err != nil {
		return p, err
	}
	if err := m.checkMemberGroups(s, "add_groups", c.GetAddGroups()); err != nil {
		return p, err
	}
	if err := validateNames("remove_groups", c.GetRemoveGroups(), MaxGroups); err != nil {
		return p, err
	}
	for _, g := range c.GetAddGroups() {
		if slices.Contains(c.GetRemoveGroups(), g) {
			return p, fmt.Errorf("group %q is both added and removed", g)
		}
	}
	if c.Shell != nil {
		if err := m.checkShell(s, c.GetShell()); err != nil {
			return p, err
		}
	}
	if c.Comment != nil {
		if err := ValidateComment(c.GetComment()); err != nil {
			return p, err
		}
	}
	if c.ExpireDate != nil {
		if err := ValidateExpireDate(c.GetExpireDate()); err != nil {
			return p, err
		}
	}
	current := s.supplementary(u.Name)
	var final []string
	switch {
	case c.GetReplaceGroups():
		final = slices.Clone(c.GetGroups())
	case len(c.GetAddGroups()) > 0 || len(c.GetRemoveGroups()) > 0:
		for _, g := range current {
			if !slices.Contains(c.GetRemoveGroups(), g) {
				final = append(final, g)
			}
		}
		for _, g := range c.GetAddGroups() {
			if !slices.Contains(final, g) {
				final = append(final, g)
			}
		}
	default:
		return p, nil
	}
	sort.Strings(final)
	if !slices.Equal(final, current) {
		p.groups, p.setGroups = final, true
	}
	return p, nil
}

func (m *Manager) checkSetSudo(s *snapshot, c *agentv1.UserAction_SetSudo) error {
	if _, err := m.checkTarget(s, c.GetName(), c.GetSystem()); err != nil {
		return err
	}
	switch c.GetLevel() {
	case agentv1.SudoLevel_SUDO_LEVEL_NONE:
		if len(c.GetCommands()) > 0 {
			return errors.New("commands are not allowed with SUDO_LEVEL_NONE")
		}
	case agentv1.SudoLevel_SUDO_LEVEL_FULL, agentv1.SudoLevel_SUDO_LEVEL_NOPASSWD:
	default:
		return fmt.Errorf("invalid sudo level %v", c.GetLevel())
	}
	return ValidateSudoCommands(c.GetCommands())
}

func (m *Manager) checkCreateGroup(s *snapshot, c *agentv1.UserAction_CreateGroup) error {
	name := c.GetName()
	if err := ValidateName(name); err != nil {
		return err
	}
	if _, ok := s.group(name); ok {
		return fmt.Errorf("group %q already exists", name)
	}
	if c.GetSystem() {
		if err := m.checkSystem("group "+name, true); err != nil {
			return err
		}
	}
	if c.Gid != nil {
		gid := c.GetGid()
		inRange := s.defs.RegularGID(gid)
		if c.GetSystem() {
			inRange = gid >= s.defs.SysGIDMin && gid <= s.defs.SysGIDMax
		}
		if gid == 0 || !inRange {
			return fmt.Errorf("gid %d is outside the allowed range", gid)
		}
		if s.groupName(gid) != "" {
			return fmt.Errorf("gid %d is already in use", gid)
		}
	}
	return nil
}

func (m *Manager) checkDeleteGroup(s *snapshot, c *agentv1.UserAction_DeleteGroup) error {
	name := c.GetName()
	if err := ValidateName(name); err != nil {
		return err
	}
	g, ok := s.group(name)
	if !ok {
		return fmt.Errorf("group %q does not exist", name)
	}
	if m.protectedGroup(g) {
		return fmt.Errorf("group %q: %w", name, ErrProtected)
	}
	if !s.defs.RegularGID(g.GID) {
		if err := m.checkSystem("group "+name, c.GetSystem()); err != nil {
			return err
		}
	}
	for _, u := range s.users {
		if u.GID == g.GID {
			return fmt.Errorf("group %q is the primary group of user %q", name, u.Name)
		}
	}
	return nil
}

func (m *Manager) checkUserAction(s *snapshot, a *agentv1.UserAction) error {
	switch op := a.GetOp().(type) {
	case *agentv1.UserAction_ListUsers_, *agentv1.UserAction_ListGroups_:
		return nil
	case *agentv1.UserAction_CreateUser_:
		_, err := m.checkCreateUser(s, op.CreateUser)
		return err
	case *agentv1.UserAction_ModifyUser_:
		_, err := m.checkModifyUser(s, op.ModifyUser)
		return err
	case *agentv1.UserAction_DeleteUser_:
		_, err := m.checkTarget(s, op.DeleteUser.GetName(), op.DeleteUser.GetSystem())
		return err
	case *agentv1.UserAction_SetSudo_:
		return m.checkSetSudo(s, op.SetSudo)
	case *agentv1.UserAction_CreateGroup_:
		return m.checkCreateGroup(s, op.CreateGroup)
	case *agentv1.UserAction_DeleteGroup_:
		return m.checkDeleteGroup(s, op.DeleteGroup)
	}
	return errors.New("user action without operation")
}

// ValidateUserAction checks a UserAction without side effects (it reads the
// account databases).
func (m *Manager) ValidateUserAction(a *agentv1.UserAction) error {
	s, err := m.load()
	if err != nil {
		return err
	}
	return m.checkUserAction(s, a)
}

// UserActionResult is either a *agentv1.UserList or a *agentv1.GroupList.
type UserActionResult interface{ isUserActionResult() }

type userListResult struct{ *agentv1.UserList }
type groupListResult struct{ *agentv1.GroupList }

func (userListResult) isUserActionResult()  {}
func (groupListResult) isUserActionResult() {}

// AsUserList returns the user list of a result (nil if it is a group list).
func AsUserList(r UserActionResult) *agentv1.UserList {
	if u, ok := r.(userListResult); ok {
		return u.UserList
	}
	return nil
}

// AsGroupList returns the group list of a result (nil if it is a user list).
func AsGroupList(r UserActionResult) *agentv1.GroupList {
	if g, ok := r.(groupListResult); ok {
		return g.GroupList
	}
	return nil
}

// DoUserAction validates (again, under the lock) and executes a UserAction.
func (m *Manager) DoUserAction(ctx context.Context, a *agentv1.UserAction) (UserActionResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.load()
	if err != nil {
		return nil, err
	}
	if err := m.checkUserAction(s, a); err != nil {
		return nil, err
	}
	switch op := a.GetOp().(type) {
	case *agentv1.UserAction_ListUsers_:
		return userListResult{m.userList(s, op.ListUsers.GetIncludeSystem(), "")}, nil
	case *agentv1.UserAction_ListGroups_:
		return groupListResult{m.groupList(s, "")}, nil
	case *agentv1.UserAction_CreateUser_:
		p, _ := m.checkCreateUser(s, op.CreateUser)
		if err := m.run(ctx, CmdUseradd, useraddArgs(op.CreateUser, p.home, p.shell)...); err != nil {
			return nil, err
		}
		return m.reloadUser(op.CreateUser.GetName())
	case *agentv1.UserAction_ModifyUser_:
		p, _ := m.checkModifyUser(s, op.ModifyUser)
		if err := m.modifyUser(ctx, s, p, op.ModifyUser); err != nil {
			return nil, err
		}
		return m.reloadUser(op.ModifyUser.GetName())
	case *agentv1.UserAction_DeleteUser_:
		d := op.DeleteUser
		if err := m.run(ctx, CmdUserdel, userdelArgs(d.GetName(), d.GetRemoveHome())...); err != nil {
			return nil, err
		}
		if err := m.installSudo(ctx, d.GetName(), ""); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("user deleted, but the sudo drop-in could not be removed: %w", err)
		}
		return userListResult{&agentv1.UserList{}}, nil
	case *agentv1.UserAction_SetSudo_:
		c := op.SetSudo
		content, err := RenderSudoers(c.GetName(), c.GetLevel(), c.GetCommands())
		if err != nil {
			return nil, err
		}
		if err := m.installSudo(ctx, c.GetName(), content); err != nil {
			return nil, err
		}
		return m.reloadUser(c.GetName())
	case *agentv1.UserAction_CreateGroup_:
		if err := m.run(ctx, CmdGroupadd, groupaddArgs(op.CreateGroup)...); err != nil {
			return nil, err
		}
		s, err := m.load()
		if err != nil {
			return nil, err
		}
		return groupListResult{m.groupList(s, op.CreateGroup.GetName())}, nil
	case *agentv1.UserAction_DeleteGroup_:
		if err := m.run(ctx, CmdGroupdel, op.DeleteGroup.GetName()); err != nil {
			return nil, err
		}
		return groupListResult{&agentv1.GroupList{}}, nil
	}
	return nil, errors.New("user action without operation")
}

func (m *Manager) modifyUser(ctx context.Context, s *snapshot, p modifyPlan, c *agentv1.UserAction_ModifyUser) error {
	name := p.user.Name
	if args := usermodArgs(name, p.groups, p.setGroups, c.Shell, c.Comment); args != nil {
		if err := m.run(ctx, CmdUsermod, args...); err != nil {
			return err
		}
	}
	sh, hasShadow := s.shadow[name]
	switch {
	case c.GetLock():
		if !hasShadow || !sh.Locked {
			if err := m.run(ctx, CmdPasswd, "-l", name); err != nil {
				return err
			}
		}
		if m.cfg.LockExpiresAccount {
			// A locked password does not stop SSH key logins; an expired
			// account does.
			if err := m.run(ctx, CmdChage, chageExpireArgs(name, "0")...); err != nil {
				return err
			}
		}
	case c.GetUnlock():
		// passwd -u refuses to unlock an account without password (it
		// would become passwordless); such accounts (e.g. key-only users
		// created by ZenitDeck) only get their expiry removed.
		if hasShadow && sh.Locked && sh.HasPassword {
			if err := m.run(ctx, CmdPasswd, "-u", name); err != nil {
				return err
			}
		}
		if err := m.run(ctx, CmdChage, chageExpireArgs(name, c.GetExpireDate())...); err != nil {
			return err
		}
		return nil
	}
	if c.ExpireDate != nil && !c.GetUnlock() {
		return m.run(ctx, CmdChage, chageExpireArgs(name, c.GetExpireDate())...)
	}
	return nil
}

func (m *Manager) reloadUser(name string) (UserActionResult, error) {
	s, err := m.load()
	if err != nil {
		return nil, err
	}
	return userListResult{m.userList(s, true, name)}, nil
}

const day = 24 * time.Hour

// userList builds the user list; only names "" (all) or a single user.
func (m *Manager) userList(s *snapshot, includeSystem bool, only string) *agentv1.UserList {
	out := &agentv1.UserList{}
	lastlog, _ := os.Open(m.path("/var/log/lastlog"))
	if lastlog != nil {
		defer lastlog.Close()
	}
	today := m.now().UTC().Unix() / int64(day/time.Second)
	for _, u := range s.users {
		if only != "" && u.Name != only {
			continue
		}
		system := !s.defs.RegularUID(u.UID)
		if system && !includeSystem {
			continue
		}
		// The account databases may hold non-UTF-8 text (e.g. a Latin-1
		// GECOS field); proto3 strings must be valid UTF-8 or the whole
		// list fails to marshal.
		lu := &agentv1.LocalUser{
			Name: validUTF8(u.Name), Uid: u.UID, Gid: u.GID, PrimaryGroup: validUTF8(s.groupName(u.GID)),
			Groups: validUTF8All(s.supplementary(u.Name)), Home: validUTF8(u.Home), Shell: validUTF8(u.Shell),
			Comment: validUTF8(u.Comment),
			System:  system, Protected: m.protectedUser(u),
		}
		if sh, ok := s.shadow[u.Name]; ok {
			lu.Locked = sh.Locked || (sh.ExpireDays >= 0 && today >= sh.ExpireDays)
			if sh.ExpireDays >= 0 {
				lu.ExpireDate = time.Unix(sh.ExpireDays*int64(day/time.Second), 0).UTC().Format("2006-01-02")
			}
		}
		if lastlog != nil {
			if t, ok := LastLogin(lastlog, u.UID); ok {
				lu.LastLogin = timestamppb.New(t)
			}
		}
		lu.Sudo, lu.SudoCommands = m.readSudo(u.Name)
		out.Users = append(out.Users, lu)
	}
	return out
}

// validUTF8 replaces invalid UTF-8 in text read from the account databases.
func validUTF8(s string) string { return strings.ToValidUTF8(s, "\uFFFD") }

func validUTF8All(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = validUTF8(s)
	}
	return out
}

func (m *Manager) groupList(s *snapshot, only string) *agentv1.GroupList {
	out := &agentv1.GroupList{}
	for _, g := range s.groups {
		if only != "" && g.Name != only {
			continue
		}
		out.Groups = append(out.Groups, &agentv1.LocalGroup{
			Name: validUTF8(g.Name), Gid: g.GID, Members: validUTF8All(g.Members),
			System: !s.defs.RegularGID(g.GID), Protected: m.protectedGroup(g),
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// SSH keys
// ---------------------------------------------------------------------------

func (m *Manager) checkSSHKeyAction(s *snapshot, a *agentv1.SSHKeyAction) (PasswdEntry, []string, error) {
	switch op := a.GetOp().(type) {
	case *agentv1.SSHKeyAction_ListKeys_:
		name := op.ListKeys.GetUser()
		if err := ValidateName(name); err != nil {
			return PasswdEntry{}, nil, err
		}
		u, ok := s.user(name)
		if !ok {
			return PasswdEntry{}, nil, fmt.Errorf("user %q does not exist", name)
		}
		return u, nil, nil
	case *agentv1.SSHKeyAction_SetManagedKeys_:
		u, err := m.checkTarget(s, op.SetManagedKeys.GetUser(), op.SetManagedKeys.GetSystem())
		if err != nil {
			return PasswdEntry{}, nil, err
		}
		if !absClean(u.Home) || u.Home == "/" {
			return PasswdEntry{}, nil, fmt.Errorf("user %q has no usable home directory (%q)", u.Name, u.Home)
		}
		lines, err := BuildManagedLines(op.SetManagedKeys.GetKeys(), m.cfg)
		return u, lines, err
	}
	return PasswdEntry{}, nil, errors.New("ssh key action without operation")
}

// ValidateSSHKeyAction checks an SSHKeyAction without side effects.
func (m *Manager) ValidateSSHKeyAction(a *agentv1.SSHKeyAction) error {
	s, err := m.load()
	if err != nil {
		return err
	}
	_, _, err = m.checkSSHKeyAction(s, a)
	return err
}

func keysResult(user string, kf *KeyFile) *agentv1.AuthorizedKeys {
	return &agentv1.AuthorizedKeys{User: user, Managed: kf.ManagedKeys(), Foreign: kf.ForeignKeys()}
}

// DoSSHKeyAction executes an SSHKeyAction.
func (m *Manager) DoSSHKeyAction(ctx context.Context, a *agentv1.SSHKeyAction) (*agentv1.AuthorizedKeys, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.load()
	if err != nil {
		return nil, err
	}
	u, lines, err := m.checkSSHKeyAction(s, a)
	if err != nil {
		return nil, err
	}
	_, set := a.GetOp().(*agentv1.SSHKeyAction_SetManagedKeys_)
	loc, err := openKeyLocation(m.root, u.Home, m.cfg.SSHDir, m.cfg.AuthorizedKeysFile, u.UID, u.GID)
	if err != nil {
		if !set && errors.Is(err, os.ErrNotExist) {
			return &agentv1.AuthorizedKeys{User: u.Name}, nil
		}
		return nil, err
	}
	defer loc.close()
	data, exists, err := loc.read(m.cfg.MaxAuthorizedKeysBytes)
	if err != nil {
		return nil, err
	}
	kf, err := ParseKeyFile(data)
	if err != nil {
		return nil, err
	}
	if !set {
		return keysResult(u.Name, kf), nil
	}
	newData := kf.Render(lines)
	if (exists && bytes.Equal(newData, data)) || (!exists && len(newData) == 0) {
		return keysResult(u.Name, kf), nil
	}
	if err := loc.ensureSSHDir(); err != nil {
		return nil, err
	}
	keyStat, err := loc.write(newData)
	if err != nil {
		return nil, err
	}
	if err := m.relabel(ctx, u.Home, loc, keyStat); err != nil {
		return nil, fmt.Errorf("keys written, but SELinux relabeling failed: %w", err)
	}
	nkf, err := ParseKeyFile(newData)
	if err != nil {
		return nil, err
	}
	return keysResult(u.Name, nkf), nil
}

// relabel restores the SELinux context of ~/.ssh and the key file when
// SELinux is enabled and restorecon is available (RHEL). Because restorecon
// accepts paths rather than file descriptors, the path from root to the
// directory and key file is re-verified without following symlinks and matched
// against the open descriptors and written key inode before and after running
// restorecon.
func (m *Manager) relabel(ctx context.Context, home string, loc *keyLocation, keyStat unix.Stat_t) error {
	if m.progs[CmdRestorecon] == "" {
		return nil
	}
	if _, err := os.Stat(m.path("/sys/fs/selinux/enforce")); err != nil {
		return nil
	}
	if err := loc.verifyPath(m.root, home, keyStat); err != nil {
		return err
	}
	dir := filepath.Join(home, m.cfg.SSHDir)
	if err := m.run(ctx, CmdRestorecon, dir, filepath.Join(dir, m.cfg.AuthorizedKeysFile)); err != nil {
		return err
	}
	if err := loc.verifyPath(m.root, home, keyStat); err != nil {
		return fmt.Errorf("path changed during relabel: %w", err)
	}
	return nil
}
