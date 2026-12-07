package gameservers

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/zenit-hosting-de/zenitdeck/proto/gamecatalog"
)

// SteamInstallArgs returns the SteamCMD arguments for installing or updating
// app appID into dir (anonymous login). branch "" or "public" is the default
// branch. The order matters: force_install_dir must precede login.
func SteamInstallArgs(dir string, appID uint32, branch string, validate bool) ([]string, error) {
	if !cleanAbs(dir) {
		return nil, fmt.Errorf("invalid install dir %q", dir)
	}
	if appID == 0 {
		return nil, errors.New("missing app id")
	}
	if err := gamecatalog.ValidateVersion(branch); err != nil {
		return nil, err
	}
	args := []string{"+@ShutdownOnFailedCommand", "1", "+@NoPromptForPassword", "1",
		"+force_install_dir", dir, "+login", "anonymous", "+app_update", strconv.FormatUint(uint64(appID), 10)}
	if branch != "" && branch != "public" {
		args = append(args, "-beta", branch)
	}
	if validate {
		args = append(args, "validate")
	}
	return append(args, "+quit"), nil
}

// SteamInfoArgs returns the SteamCMD arguments printing the app info.
func SteamInfoArgs(appID uint32) []string {
	return []string{"+@ShutdownOnFailedCommand", "1", "+@NoPromptForPassword", "1",
		"+login", "anonymous", "+app_info_update", "1", "+app_info_print", strconv.FormatUint(uint64(appID), 10), "+quit"}
}

// vdfNode is a parsed Valve KeyValues (VDF) object.
type vdfNode map[string]any

// parseVDF parses the text KeyValues format printed by SteamCMD
// ("key" "value" pairs and "key" { ... } blocks). Comments and unknown
// tokens outside quotes are skipped.
func parseVDF(s string) (vdfNode, error) {
	toks, err := vdfTokens(s)
	if err != nil {
		return nil, err
	}
	root := vdfNode{}
	stack := []vdfNode{root}
	var key *string
	for _, t := range toks {
		cur := stack[len(stack)-1]
		switch t {
		case "{":
			if key == nil {
				return nil, errors.New("vdf: block without key")
			}
			n := vdfNode{}
			if _, dup := cur[*key]; !dup {
				cur[*key] = n
			}
			stack = append(stack, n)
			key = nil
		case "}":
			if len(stack) == 1 {
				return nil, errors.New("vdf: unbalanced }")
			}
			stack = stack[:len(stack)-1]
			key = nil
		default:
			v := strings.TrimPrefix(t, "\x00")
			if key == nil {
				k := strings.ToLower(v)
				key = &k
			} else {
				if _, dup := cur[*key]; !dup {
					cur[*key] = v
				}
				key = nil
			}
		}
	}
	return root, nil
}

// vdfTokens splits VDF text into tokens. Quoted strings are prefixed with
// \x00 so that a quoted "{" is not taken for a block.
func vdfTokens(s string) ([]string, error) {
	var out []string
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '/' && i+1 < len(s) && s[i+1] == '/':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '{' || c == '}':
			out = append(out, string(c))
			i++
		case c == '"':
			var b strings.Builder
			i++
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				b.WriteByte(s[i])
			}
			if i >= len(s) {
				return nil, errors.New("vdf: unterminated string")
			}
			i++
			out = append(out, "\x00"+b.String())
		default:
			// Unquoted text (SteamCMD log lines): skip to end of line.
			for i < len(s) && s[i] != '\n' {
				i++
			}
		}
	}
	return out, nil
}

func (n vdfNode) node(keys ...string) (vdfNode, bool) {
	cur := n
	for _, k := range keys {
		next, ok := cur[strings.ToLower(k)].(vdfNode)
		if !ok {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

func (n vdfNode) str(k string) string {
	s, _ := n[strings.ToLower(k)].(string)
	return s
}

var buildIDRe = regexp.MustCompile(`^[0-9]{1,20}$`)

// latestBuildID extracts the build id of branch from "app_info_print"
// output. The output contains log lines before the "<appid>" { ... } block.
func latestBuildID(output string, appID uint32, branch string) (string, error) {
	if branch == "" {
		branch = "public"
	}
	id := strconv.FormatUint(uint64(appID), 10)
	i := strings.Index(output, `"`+id+`"`)
	if i < 0 {
		return "", errors.New("steamcmd: app info not found in output")
	}
	root, err := parseVDF(output[i:])
	if err != nil {
		return "", err
	}
	b, ok := root.node(id, "depots", "branches", branch)
	if !ok {
		return "", fmt.Errorf("steamcmd: branch %q not found", branch)
	}
	build := b.str("buildid")
	if !buildIDRe.MatchString(build) {
		return "", errors.New("steamcmd: invalid build id")
	}
	return build, nil
}

// installedBuildID extracts the build id from an appmanifest_<appid>.acf.
func installedBuildID(manifest string) (string, error) {
	root, err := parseVDF(manifest)
	if err != nil {
		return "", err
	}
	st, ok := root.node("AppState")
	if !ok {
		return "", errors.New("appmanifest: AppState missing")
	}
	build := st.str("buildid")
	if !buildIDRe.MatchString(build) {
		return "", errors.New("appmanifest: invalid build id")
	}
	return build, nil
}
