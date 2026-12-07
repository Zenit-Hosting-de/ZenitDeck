package accounts

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	agentv1 "github.com/zenit-hosting-de/zenitdeck/proto/gen/zenitdeck/agent/v1"
)

// distroPaths are the default program locations per distribution. Debian and
// RHEL keep the shadow tools in /usr/sbin, Arch (merged sbin) in /usr/bin.
// restorecon is only used on RHEL-like systems (SELinux).
var distroPaths = map[string]map[string]string{
	DistroDebian: { //nolint:gosec // G101: program paths, not credentials
		CmdUseradd: "/usr/sbin/useradd", CmdUsermod: "/usr/sbin/usermod", CmdUserdel: "/usr/sbin/userdel",
		CmdGroupadd: "/usr/sbin/groupadd", CmdGroupdel: "/usr/sbin/groupdel",
		CmdChage: "/usr/bin/chage", CmdPasswd: "/usr/bin/passwd", CmdVisudo: "/usr/sbin/visudo",
	},
	DistroRHEL: { //nolint:gosec // G101: program paths, not credentials
		CmdUseradd: "/usr/sbin/useradd", CmdUsermod: "/usr/sbin/usermod", CmdUserdel: "/usr/sbin/userdel",
		CmdGroupadd: "/usr/sbin/groupadd", CmdGroupdel: "/usr/sbin/groupdel",
		CmdChage: "/usr/bin/chage", CmdPasswd: "/usr/bin/passwd", CmdVisudo: "/usr/sbin/visudo",
		CmdRestorecon: "/usr/sbin/restorecon",
	},
	DistroArch: { //nolint:gosec // G101: program paths, not credentials
		CmdUseradd: "/usr/bin/useradd", CmdUsermod: "/usr/bin/usermod", CmdUserdel: "/usr/bin/userdel",
		CmdGroupadd: "/usr/bin/groupadd", CmdGroupdel: "/usr/bin/groupdel",
		CmdChage: "/usr/bin/chage", CmdPasswd: "/usr/bin/passwd", CmdVisudo: "/usr/bin/visudo",
	},
}

// searchPath is used when a program is not at its distro default location.
var searchPath = []string{"/usr/sbin", "/usr/bin", "/sbin", "/bin"}

// resolvePrograms determines the absolute program paths: configured paths
// win; otherwise the distro default if it exists below root, otherwise the
// first executable found in searchPath. Missing programs map to "" (actions
// needing them fail with a clear error). Returned paths never include root.
func resolvePrograms(cfg Config, distro, root string) map[string]string {
	exists := func(p string) bool {
		fi, err := os.Stat(filepath.Join(root, p))
		return err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0
	}
	out := map[string]string{}
	for _, prog := range programs {
		if p, ok := cfg.Commands[prog]; ok {
			out[prog] = p
			continue
		}
		if p := distroPaths[distro][prog]; p != "" && exists(p) {
			out[prog] = p
			continue
		}
		out[prog] = ""
		for _, dir := range searchPath {
			if p := filepath.Join(dir, prog); exists(p) {
				out[prog] = p
				break
			}
		}
		if out[prog] == "" && prog != CmdRestorecon {
			// Fall back to the distro default so that the error names a path.
			out[prog] = distroPaths[distro][prog]
		}
	}
	return out
}

// useraddArgs builds the useradd arguments. Every relevant option is passed
// explicitly because the defaults differ between distributions (Debian:
// no home directory and /bin/sh; RHEL: CREATE_HOME yes).
func useraddArgs(c *agentv1.UserAction_CreateUser, home, shell string) []string {
	var a []string
	if c.GetSystem() {
		a = append(a, "-r")
	}
	if c.Uid != nil {
		a = append(a, "-u", strconv.FormatUint(uint64(c.GetUid()), 10))
	}
	if c.GetPrimaryGroup() != "" {
		a = append(a, "-g", c.GetPrimaryGroup())
	} else {
		a = append(a, "-U")
	}
	if len(c.GetGroups()) > 0 {
		a = append(a, "-G", strings.Join(c.GetGroups(), ","))
	}
	a = append(a, "-d", home, "-s", shell)
	if c.GetComment() != "" {
		a = append(a, "-c", c.GetComment())
	}
	if c.GetCreateHome() {
		a = append(a, "-m")
	} else {
		a = append(a, "-M")
	}
	return append(a, c.GetName())
}

// usermodArgs builds the usermod arguments for group, shell and comment
// changes; nil if nothing changes. groups is the final supplementary group
// list (nil = unchanged).
func usermodArgs(name string, groups []string, setGroups bool, shell, comment *string) []string {
	var a []string
	if setGroups {
		a = append(a, "-G", strings.Join(groups, ","))
	}
	if shell != nil {
		a = append(a, "-s", *shell)
	}
	if comment != nil {
		a = append(a, "-c", *comment)
	}
	if len(a) == 0 {
		return nil
	}
	return append(a, name)
}

func userdelArgs(name string, removeHome bool) []string {
	if removeHome {
		return []string{"-r", name}
	}
	return []string{name}
}

func groupaddArgs(c *agentv1.UserAction_CreateGroup) []string {
	var a []string
	if c.GetSystem() {
		a = append(a, "-r")
	}
	if c.Gid != nil {
		a = append(a, "-g", strconv.FormatUint(uint64(c.GetGid()), 10))
	}
	return append(a, c.GetName())
}

// chageExpireArgs sets the account expiry ("" removes it, "0" expires now).
func chageExpireArgs(name, date string) []string {
	if date == "" {
		date = "-1"
	}
	return []string{"-E", date, name}
}
