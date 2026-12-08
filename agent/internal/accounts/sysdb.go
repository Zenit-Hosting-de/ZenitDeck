package accounts

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// PasswdEntry is one line of /etc/passwd.
type PasswdEntry struct {
	Name    string
	UID     uint32
	GID     uint32
	Comment string
	Home    string
	Shell   string
}

// GroupEntry is one line of /etc/group.
type GroupEntry struct {
	Name    string
	GID     uint32
	Members []string
}

// ShadowEntry holds the fields of /etc/shadow the agent uses.
type ShadowEntry struct {
	Name string
	// Locked: the password field starts with "!".
	Locked bool
	// HasPassword: a password hash is set (ignoring lock prefixes).
	HasPassword bool
	// ExpireDays is the account expiry in days since 1970-01-01, -1 if none.
	ExpireDays int64
}

// LoginDefs holds the id ranges of /etc/login.defs.
type LoginDefs struct {
	UIDMin, UIDMax, GIDMin, GIDMax uint32
	SysUIDMin, SysUIDMax           uint32
	SysGIDMin, SysGIDMax           uint32
}

// DefaultLoginDefs are the shadow-utils defaults.
func DefaultLoginDefs() LoginDefs {
	return LoginDefs{UIDMin: 1000, UIDMax: 60000, GIDMin: 1000, GIDMax: 60000,
		SysUIDMin: 101, SysUIDMax: 999, SysGIDMin: 101, SysGIDMax: 999}
}

// RegularUID reports whether uid is in the regular (non-system) range.
func (d LoginDefs) RegularUID(uid uint32) bool { return uid >= d.UIDMin && uid <= d.UIDMax }

// RegularGID reports whether gid is in the regular (non-system) range.
func (d LoginDefs) RegularGID(gid uint32) bool { return gid >= d.GIDMin && gid <= d.GIDMax }

// maxDBFile bounds the system database files read by the agent.
const maxDBFile = 64 << 20

func readLimited(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxDBFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDBFile {
		return nil, errors.New(path + " too large")
	}
	return data, nil
}

// lines yields the non-empty, non-comment lines. Lines starting with '+' or
// '-' (NIS compat entries) are skipped: only local accounts are managed.
// The input is split directly (no bufio.Scanner): a single overlong line
// must not silently end the parse and hide the entries that follow it.
func lines(data []byte) []string {
	var out []string
	for len(data) > 0 {
		var l []byte
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			l, data = data[:i], data[i+1:]
		} else {
			l, data = data, nil
		}
		l = bytes.TrimRight(l, "\r")
		if len(l) == 0 || l[0] == '#' || l[0] == '+' || l[0] == '-' {
			continue
		}
		out = append(out, string(l))
	}
	return out
}

func parseID(s string) (uint32, bool) {
	v, err := strconv.ParseUint(s, 10, 32)
	return uint32(v), err == nil
}

// ParsePasswd parses /etc/passwd content; malformed lines are skipped.
func ParsePasswd(data []byte) []PasswdEntry {
	var out []PasswdEntry
	for _, l := range lines(data) {
		f := strings.Split(l, ":")
		if len(f) != 7 {
			continue
		}
		uid, ok1 := parseID(f[2])
		gid, ok2 := parseID(f[3])
		if !ok1 || !ok2 || f[0] == "" {
			continue
		}
		out = append(out, PasswdEntry{Name: f[0], UID: uid, GID: gid, Comment: f[4], Home: f[5], Shell: f[6]})
	}
	return out
}

// ParseGroup parses /etc/group content; malformed lines are skipped.
func ParseGroup(data []byte) []GroupEntry {
	var out []GroupEntry
	for _, l := range lines(data) {
		f := strings.Split(l, ":")
		if len(f) != 4 || f[0] == "" {
			continue
		}
		gid, ok := parseID(f[2])
		if !ok {
			continue
		}
		var members []string
		for _, m := range strings.Split(f[3], ",") {
			if m = strings.TrimSpace(m); m != "" {
				members = append(members, m)
			}
		}
		sort.Strings(members)
		out = append(out, GroupEntry{Name: f[0], GID: gid, Members: members})
	}
	return out
}

// ParseShadow parses /etc/shadow content into lock and expiry state; the
// password hashes are not retained.
func ParseShadow(data []byte) map[string]ShadowEntry {
	out := map[string]ShadowEntry{}
	for _, l := range lines(data) {
		f := strings.Split(l, ":")
		if len(f) < 8 || f[0] == "" {
			continue
		}
		hash := strings.TrimLeft(f[1], "!")
		e := ShadowEntry{Name: f[0], Locked: strings.HasPrefix(f[1], "!"), ExpireDays: -1,
			HasPassword: hash != "" && hash != "*" && hash != "x"}
		if v, err := strconv.ParseInt(f[7], 10, 64); err == nil && v >= 0 {
			e.ExpireDays = v
		}
		out[f[0]] = e
	}
	return out
}

// ParseLoginDefs reads the id ranges from /etc/login.defs content; missing
// or invalid values keep their defaults.
func ParseLoginDefs(data []byte) LoginDefs {
	d := DefaultLoginDefs()
	set := map[string]*uint32{
		"UID_MIN": &d.UIDMin, "UID_MAX": &d.UIDMax, "GID_MIN": &d.GIDMin, "GID_MAX": &d.GIDMax,
		"SYS_UID_MIN": &d.SysUIDMin, "SYS_UID_MAX": &d.SysUIDMax, "SYS_GID_MIN": &d.SysGIDMin, "SYS_GID_MAX": &d.SysGIDMax,
	}
	for _, l := range lines(data) {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		if p, ok := set[f[0]]; ok {
			if v, ok := parseID(f[1]); ok {
				*p = v
			}
		}
	}
	if d.UIDMin == 0 || d.UIDMin > d.UIDMax {
		def := DefaultLoginDefs()
		d.UIDMin, d.UIDMax = def.UIDMin, def.UIDMax
	}
	if d.GIDMin == 0 || d.GIDMin > d.GIDMax {
		def := DefaultLoginDefs()
		d.GIDMin, d.GIDMax = def.GIDMin, def.GIDMax
	}
	return d
}

// ParseShells returns the absolute paths listed in /etc/shells.
func ParseShells(data []byte) []string {
	var out []string
	for _, l := range lines(data) {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "/") {
			out = append(out, l)
		}
	}
	return out
}

// ParseOSRelease maps /etc/os-release to a supported distro ("" if unknown).
func ParseOSRelease(data []byte) string {
	vals := map[string]string{}
	for _, l := range lines(data) {
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			continue
		}
		vals[k] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	ids := append([]string{vals["ID"]}, strings.Fields(vals["ID_LIKE"])...)
	for _, id := range ids {
		switch id {
		case "debian", "ubuntu", "raspbian", "linuxmint":
			return DistroDebian
		case "rhel", "fedora", "centos", "rocky", "almalinux", "ol", "amzn":
			return DistroRHEL
		case "arch", "manjaro", "endeavouros":
			return DistroArch
		}
	}
	return ""
}

// lastlogRecordSize is sizeof(struct lastlog) on Linux (int32 time, 32 byte
// line, 256 byte host), identical on amd64 and arm64.
const lastlogRecordSize = 4 + 32 + 256

// LastLogin reads the last login time of uid from a lastlog file. ok is false
// if the file is missing, the record is beyond its end or the user never
// logged in.
func LastLogin(r io.ReaderAt, uid uint32) (time.Time, bool) {
	var buf [4]byte
	if _, err := r.ReadAt(buf[:], int64(uid)*lastlogRecordSize); err != nil {
		return time.Time{}, false
	}
	sec := binary.LittleEndian.Uint32(buf[:])
	if sec == 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(sec), 0).UTC(), true
}
