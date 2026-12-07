// Package gamecatalog holds the gameserver templates (Phase 3 step 3) and the
// validation and rendering of template settings. It is shared by the agent
// (agent/internal/gameservers renders config files and start arguments from
// it) and the panel (panel/internal/gameservers validates settings before an
// action is signed and serves the catalog to the frontend), so both sides
// apply exactly the same rules.
//
// Templates are JSON documents (templates/*.json, embedded). Additional
// templates can be loaded from a directory (agent and panel config
// "gameservers.template_dir"); they must be installed on both sides.
//
// Security model (docs/SECURITY.md 4.3): the panel only sends a template id
// and setting values. Every value is validated against the template schema
// and a global safe character set (no control characters, quotes,
// backslashes, shell or systemd specifiers, braces or parentheses), so it can
// neither break out of a config file line nor of a start argument. Start
// arguments, file paths, download sources and app ids come only from the
// template.
package gamecatalog

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

//go:embed templates/*.json
var builtinFS embed.FS

// Installer kinds.
const (
	InstallerSteamCMD  = "steamcmd"
	InstallerMinecraft = "minecraft"
)

// Console kinds.
const (
	ConsoleRCON    = "rcon"
	ConsoleWebRCON = "webrcon"
	ConsoleStdin   = "stdin"
	ConsoleNone    = "none"
)

// Players modes.
const (
	PlayersRegex = "regex"
	PlayersLines = "lines"
	PlayersJSON  = "json"
)

// Config file formats.
const (
	FormatProperties = "properties"
	FormatINI        = "ini"
	FormatText       = "text"
)

// Built-in placeholders (filled by the agent at render time).
const (
	VarInstanceDir = "instance_dir"
	VarInstallDir  = "install_dir"
	VarDataDir     = "data_dir"
	VarHomeDir     = "home_dir"
	VarJava        = "java"
	VarInstanceID  = "instance_id"
)

// BuiltinVars lists the built-in placeholder names.
var BuiltinVars = []string{VarInstanceDir, VarInstallDir, VarDataDir, VarHomeDir, VarJava, VarInstanceID}

// Limits.
const (
	MaxTemplates       = 64
	MaxTemplateBytes   = 64 << 10
	MaxSettings        = 64
	MaxStringLength    = 256
	DefaultMaxLength   = 64
	MaxArgs            = 64
	MaxConfigFiles     = 16
	MaxConfigFileBytes = 32 << 10
	MaxEnv             = 16
)

var (
	idRe         = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	keyRe        = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	portNameRe   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	envNameRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	hostRe       = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	optionRe     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	placeholdRe  = regexp.MustCompile(`\{\{([^{}]*)\}\}`)
	jsonFieldRe  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)
	flagLiteralR = regexp.MustCompile(`^[A-Za-z0-9+._-]{1,64}$`)
)

// SettingType is the type of a setting.
type SettingType string

// Setting types.
const (
	TypeString SettingType = "string"
	TypeInt    SettingType = "int"
	TypeBool   SettingType = "bool"
	TypeEnum   SettingType = "enum"
	TypePort   SettingType = "port"
	TypeSecret SettingType = "secret"
)

// Setting is one entry of the settings schema.
type Setting struct {
	Key         string      `json:"key"`
	Label       string      `json:"label"`
	Description string      `json:"description,omitempty"`
	Type        SettingType `json:"type"`
	Default     string      `json:"default,omitempty"`
	Required    bool        `json:"required,omitempty"`
	Min         int64       `json:"min,omitempty"`
	Max         int64       `json:"max,omitempty"`
	MinLength   int         `json:"min_length,omitempty"`
	MaxLength   int         `json:"max_length,omitempty"`
	Pattern     string      `json:"pattern,omitempty"`
	Options     []string    `json:"options,omitempty"`
	Immutable   bool        `json:"immutable,omitempty"`
	// Generate (secret only): the agent generates a random value when none
	// is given.
	Generate bool `json:"generate,omitempty"`

	re *regexp.Regexp
}

// Port is a network port of the game.
type Port struct {
	Name     string `json:"name"`
	Protocol string `json:"protocol"`
	Setting  string `json:"setting"`
	// Offset is added to the setting value (e.g. Valheim query port = port+1).
	Offset int `json:"offset,omitempty"`
}

// Steam configures SteamCMD installs.
type Steam struct {
	AppID uint32 `json:"app_id"`
}

// Minecraft configures the verified server jar download.
type Minecraft struct {
	ManifestURL  string   `json:"manifest_url"`
	AllowedHosts []string `json:"allowed_hosts"`
	Jar          string   `json:"jar"`
}

// Console describes how console commands reach the game.
type Console struct {
	Type            string `json:"type"`
	PortSetting     string `json:"port_setting,omitempty"`
	PasswordSetting string `json:"password_setting,omitempty"`
	// Player count query (optional).
	PlayersCommand    string `json:"players_command,omitempty"`
	PlayersMode       string `json:"players_mode,omitempty"`
	PlayersRegex      string `json:"players_regex,omitempty"`
	PlayersSkipLines  int    `json:"players_skip_lines,omitempty"`
	PlayersMaxSetting string `json:"players_max_setting,omitempty"`
	PlayersJSONOnline string `json:"players_json_online,omitempty"`
	PlayersJSONMax    string `json:"players_json_max,omitempty"`

	playersRe *regexp.Regexp
}

// PlayersRe returns the compiled players regex (mode regex).
func (c Console) PlayersRe() *regexp.Regexp { return c.playersRe }

// Start describes the game process.
type Start struct {
	Command            string            `json:"command"`
	Args               []string          `json:"args"`
	Env                map[string]string `json:"env,omitempty"`
	StopSignal         string            `json:"stop_signal,omitempty"`
	StopTimeoutSeconds int               `json:"stop_timeout_seconds,omitempty"`
}

// ConfigFile is a config file rendered into the install directory.
type ConfigFile struct {
	Path    string `json:"path"`
	Format  string `json:"format"`
	Content string `json:"content"`
}

// Template is a gameserver template.
type Template struct {
	ID             string       `json:"id"`
	Name           string       `json:"name"`
	Description    string       `json:"description,omitempty"`
	Revision       uint32       `json:"revision"`
	Installer      string       `json:"installer"`
	Steam          *Steam       `json:"steam,omitempty"`
	Minecraft      *Minecraft   `json:"minecraft,omitempty"`
	DefaultVersion string       `json:"default_version,omitempty"`
	VersionLabel   string       `json:"version_label,omitempty"`
	MinMemoryMB    uint32       `json:"min_memory_mb,omitempty"`
	Settings       []Setting    `json:"settings"`
	Ports          []Port       `json:"ports"`
	Console        Console      `json:"console"`
	Start          Start        `json:"start"`
	ConfigFiles    []ConfigFile `json:"config_files"`
}

// Setting returns the schema entry of key.
func (t *Template) Setting(key string) (*Setting, bool) {
	for i := range t.Settings {
		if t.Settings[i].Key == key {
			return &t.Settings[i], true
		}
	}
	return nil, false
}

// SecretKeys returns the keys of secret settings.
func (t *Template) SecretKeys() []string {
	var out []string
	for _, s := range t.Settings {
		if s.Type == TypeSecret {
			out = append(out, s.Key)
		}
	}
	return out
}

// Catalog is a validated set of templates.
type Catalog struct {
	byID map[string]*Template
	ids  []string
}

// Builtin returns the embedded templates.
func Builtin() (*Catalog, error) { return Load("") }

// Load returns the embedded templates plus the *.json files of dir (empty:
// none). A template in dir must not reuse a built-in id.
func Load(dir string) (*Catalog, error) {
	c := &Catalog{byID: map[string]*Template{}}
	entries, err := fs.Glob(builtinFS, "templates/*.json")
	if err != nil {
		return nil, err
	}
	sort.Strings(entries)
	for _, e := range entries {
		b, err := builtinFS.ReadFile(e)
		if err != nil {
			return nil, err
		}
		if err := c.add(e, b); err != nil {
			return nil, err
		}
	}
	if dir != "" {
		if !filepath.IsAbs(dir) {
			return nil, errors.New("gamecatalog: template_dir must be absolute")
		}
		files, err := filepath.Glob(filepath.Join(dir, "*.json"))
		if err != nil {
			return nil, err
		}
		sort.Strings(files)
		for _, f := range files {
			st, err := os.Lstat(f)
			if err != nil {
				return nil, err
			}
			if !st.Mode().IsRegular() {
				return nil, fmt.Errorf("gamecatalog: %s is not a regular file", f)
			}
			if st.Size() > MaxTemplateBytes {
				return nil, fmt.Errorf("gamecatalog: %s exceeds %d bytes", f, MaxTemplateBytes)
			}
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, err
			}
			if err := c.add(f, b); err != nil {
				return nil, err
			}
		}
	}
	sort.Strings(c.ids)
	return c, nil
}

// Parse decodes and validates one template document.
func Parse(b []byte) (*Template, error) {
	if len(b) > MaxTemplateBytes {
		return nil, fmt.Errorf("template exceeds %d bytes", MaxTemplateBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var t Template
	if err := dec.Decode(&t); err != nil {
		return nil, fmt.Errorf("decode template: %w", err)
	}
	if dec.More() {
		return nil, errors.New("decode template: trailing data")
	}
	if err := t.validate(); err != nil {
		return nil, fmt.Errorf("template %q: %w", t.ID, err)
	}
	return &t, nil
}

func (c *Catalog) add(name string, b []byte) error {
	t, err := Parse(b)
	if err != nil {
		return fmt.Errorf("gamecatalog: %s: %w", name, err)
	}
	if _, dup := c.byID[t.ID]; dup {
		return fmt.Errorf("gamecatalog: %s: duplicate template id %q", name, t.ID)
	}
	if len(c.byID) >= MaxTemplates {
		return fmt.Errorf("gamecatalog: more than %d templates", MaxTemplates)
	}
	c.byID[t.ID] = t
	c.ids = append(c.ids, t.ID)
	return nil
}

// Get returns a template.
func (c *Catalog) Get(id string) (*Template, bool) {
	t, ok := c.byID[id]
	return t, ok
}

// List returns all templates sorted by id.
func (c *Catalog) List() []*Template {
	out := make([]*Template, 0, len(c.ids))
	for _, id := range c.ids {
		out = append(out, c.byID[id])
	}
	return out
}

func (t *Template) validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if !idRe.MatchString(t.ID) {
		add("id: must match %s", idRe)
	}
	if t.Name == "" || len(t.Name) > 128 || !printable(t.Name) {
		add("name: 1-128 printable characters required")
	}
	if len(t.Description) > 1024 || !printable(t.Description) {
		add("description: at most 1024 printable characters")
	}
	if t.Revision < 1 {
		add("revision: must be at least 1")
	}
	switch t.Installer {
	case InstallerSteamCMD:
		if t.Steam == nil || t.Steam.AppID == 0 {
			add("steam.app_id: required for installer steamcmd")
		}
		if t.Minecraft != nil {
			add("minecraft: only valid for installer minecraft")
		}
	case InstallerMinecraft:
		if t.Minecraft == nil {
			add("minecraft: required for installer minecraft")
		} else {
			errs = append(errs, t.Minecraft.validate())
		}
		if t.Steam != nil {
			add("steam: only valid for installer steamcmd")
		}
	default:
		add("installer: must be steamcmd or minecraft")
	}
	if t.DefaultVersion != "" && ValidateVersion(t.DefaultVersion) != nil {
		add("default_version: invalid")
	}
	if len(t.VersionLabel) > 128 || !printable(t.VersionLabel) {
		add("version_label: at most 128 printable characters")
	}
	if len(t.Settings) > MaxSettings {
		add("settings: at most %d", MaxSettings)
	}
	keys := map[string]bool{}
	for _, b := range BuiltinVars {
		keys[b] = true
	}
	for i := range t.Settings {
		s := &t.Settings[i]
		if keys[s.Key] {
			add("settings[%d]: duplicate or reserved key %q", i, s.Key)
		}
		keys[s.Key] = true
		if err := s.validate(); err != nil {
			add("settings[%d] (%s): %w", i, s.Key, err)
		}
	}
	portSeen := map[string]bool{}
	for i, p := range t.Ports {
		if !portNameRe.MatchString(p.Name) || portSeen[p.Name] {
			add("ports[%d]: invalid or duplicate name", i)
		}
		portSeen[p.Name] = true
		if p.Protocol != "tcp" && p.Protocol != "udp" {
			add("ports[%d]: protocol must be tcp or udp", i)
		}
		s, ok := t.Setting(p.Setting)
		if !ok || s.Type != TypePort {
			add("ports[%d]: setting %q must be a port setting", i, p.Setting)
		}
		if p.Offset < 0 || p.Offset > 100 {
			add("ports[%d]: offset must be 0-100", i)
		}
	}
	errs = append(errs, t.validateConsole())
	errs = append(errs, t.validateStart(keys))
	if len(t.ConfigFiles) > MaxConfigFiles {
		add("config_files: at most %d", MaxConfigFiles)
	}
	paths := map[string]bool{}
	for i, f := range t.ConfigFiles {
		if err := ValidateRelPath(f.Path); err != nil {
			add("config_files[%d]: %w", i, err)
		}
		if paths[f.Path] {
			add("config_files[%d]: duplicate path", i)
		}
		paths[f.Path] = true
		switch f.Format {
		case FormatProperties, FormatINI, FormatText:
		default:
			add("config_files[%d]: format must be properties, ini or text", i)
		}
		if len(f.Content) > MaxConfigFileBytes {
			add("config_files[%d]: content exceeds %d bytes", i, MaxConfigFileBytes)
		}
		if err := checkPlaceholders(f.Content, keys); err != nil {
			add("config_files[%d]: %w", i, err)
		}
	}
	return errors.Join(errs...)
}

func (m *Minecraft) validate() error {
	var errs []error
	if len(m.AllowedHosts) == 0 || len(m.AllowedHosts) > 16 {
		errs = append(errs, errors.New("minecraft.allowed_hosts: 1-16 hosts required"))
	}
	for _, h := range m.AllowedHosts {
		if !hostRe.MatchString(h) {
			errs = append(errs, fmt.Errorf("minecraft.allowed_hosts: invalid host %q", h))
		}
	}
	if err := CheckDownloadURL(m.ManifestURL, m.AllowedHosts); err != nil {
		errs = append(errs, fmt.Errorf("minecraft.manifest_url: %w", err))
	}
	if err := ValidateRelPath(m.Jar); err != nil || strings.Contains(m.Jar, "/") || !strings.HasSuffix(m.Jar, ".jar") {
		errs = append(errs, errors.New("minecraft.jar: must be a plain *.jar file name"))
	}
	return errors.Join(errs...)
}

func (t *Template) validateConsole() error {
	c := &t.Console
	var errs []error
	switch c.Type {
	case ConsoleRCON, ConsoleWebRCON:
		if s, ok := t.Setting(c.PortSetting); !ok || s.Type != TypePort {
			errs = append(errs, errors.New("console.port_setting: must name a port setting"))
		}
		if s, ok := t.Setting(c.PasswordSetting); !ok || s.Type != TypeSecret || !s.Generate {
			errs = append(errs, errors.New("console.password_setting: must name a generated secret setting"))
		}
	case ConsoleStdin, ConsoleNone:
		if c.PortSetting != "" || c.PasswordSetting != "" {
			errs = append(errs, errors.New("console: port/password only for rcon and webrcon"))
		}
	default:
		errs = append(errs, errors.New("console.type: must be rcon, webrcon, stdin or none"))
	}
	if c.PlayersCommand == "" {
		if c.PlayersMode != "" {
			errs = append(errs, errors.New("console.players_mode: requires players_command"))
		}
		return errors.Join(errs...)
	}
	if c.Type != ConsoleRCON && c.Type != ConsoleWebRCON {
		errs = append(errs, errors.New("console.players_command: only for rcon and webrcon"))
	}
	if err := ValidateConsoleCommand(c.PlayersCommand, 128); err != nil {
		errs = append(errs, fmt.Errorf("console.players_command: %w", err))
	}
	switch c.PlayersMode {
	case PlayersRegex:
		re, err := regexp.Compile(c.PlayersRegex)
		if err != nil {
			errs = append(errs, fmt.Errorf("console.players_regex: %w", err))
			break
		}
		if re.SubexpIndex("online") < 0 {
			errs = append(errs, errors.New("console.players_regex: needs the named group online"))
		}
		c.playersRe = re
	case PlayersLines:
		if c.PlayersSkipLines < 0 || c.PlayersSkipLines > 10 {
			errs = append(errs, errors.New("console.players_skip_lines: 0-10"))
		}
	case PlayersJSON:
		if !jsonFieldRe.MatchString(c.PlayersJSONOnline) {
			errs = append(errs, errors.New("console.players_json_online: invalid field"))
		}
		if c.PlayersJSONMax != "" && !jsonFieldRe.MatchString(c.PlayersJSONMax) {
			errs = append(errs, errors.New("console.players_json_max: invalid field"))
		}
	default:
		errs = append(errs, errors.New("console.players_mode: must be regex, lines or json"))
	}
	if c.PlayersMaxSetting != "" {
		if s, ok := t.Setting(c.PlayersMaxSetting); !ok || s.Type != TypeInt {
			errs = append(errs, errors.New("console.players_max_setting: must name an int setting"))
		}
	}
	return errors.Join(errs...)
}

func (t *Template) validateStart(keys map[string]bool) error {
	s := t.Start
	var errs []error
	if !strings.HasPrefix(s.Command, "{{") && !strings.HasPrefix(s.Command, "/") {
		errs = append(errs, errors.New("start.command: must be absolute or start with {{install_dir}} / {{java}}"))
	}
	if strings.HasPrefix(s.Command, "{{") && !strings.HasPrefix(s.Command, "{{"+VarInstallDir+"}}/") && s.Command != "{{"+VarJava+"}}" {
		errs = append(errs, errors.New("start.command: only {{install_dir}}/... or {{java}} may be used as placeholder"))
	}
	if strings.Contains(s.Command, "..") {
		errs = append(errs, errors.New(`start.command: must not contain ".."`))
	}
	if err := checkPlaceholders(s.Command, keys); err != nil {
		errs = append(errs, fmt.Errorf("start.command: %w", err))
	}
	if len(s.Args) > MaxArgs {
		errs = append(errs, fmt.Errorf("start.args: at most %d", MaxArgs))
	}
	for i, a := range s.Args {
		if len(a) > 512 || !printable(a) {
			errs = append(errs, fmt.Errorf("start.args[%d]: at most 512 printable characters", i))
		}
		if err := checkPlaceholders(a, keys); err != nil {
			errs = append(errs, fmt.Errorf("start.args[%d]: %w", i, err))
		}
	}
	if len(s.Env) > MaxEnv {
		errs = append(errs, fmt.Errorf("start.env: at most %d", MaxEnv))
	}
	for k, v := range s.Env {
		if !envNameRe.MatchString(k) {
			errs = append(errs, fmt.Errorf("start.env: invalid name %q", k))
		}
		if len(v) > 512 || !printable(v) {
			errs = append(errs, fmt.Errorf("start.env[%s]: at most 512 printable characters", k))
		}
		if err := checkPlaceholders(v, keys); err != nil {
			errs = append(errs, fmt.Errorf("start.env[%s]: %w", k, err))
		}
	}
	switch s.StopSignal {
	case "", "SIGTERM", "SIGINT":
	default:
		errs = append(errs, errors.New("start.stop_signal: SIGTERM or SIGINT"))
	}
	if s.StopTimeoutSeconds < 0 || s.StopTimeoutSeconds > 600 {
		errs = append(errs, errors.New("start.stop_timeout_seconds: 0-600"))
	}
	return errors.Join(errs...)
}

func (s *Setting) validate() error {
	var errs []error
	if !keyRe.MatchString(s.Key) {
		errs = append(errs, fmt.Errorf("key: must match %s", keyRe))
	}
	if s.Label == "" || len(s.Label) > 128 || !printable(s.Label) {
		errs = append(errs, errors.New("label: 1-128 printable characters required"))
	}
	if len(s.Description) > 512 || !printable(s.Description) {
		errs = append(errs, errors.New("description: at most 512 printable characters"))
	}
	if s.Pattern != "" {
		if !strings.HasPrefix(s.Pattern, "^") || !strings.HasSuffix(s.Pattern, "$") {
			errs = append(errs, errors.New("pattern: must be anchored with ^...$"))
		}
		re, err := regexp.Compile(s.Pattern)
		if err != nil {
			errs = append(errs, fmt.Errorf("pattern: %w", err))
		}
		s.re = re
		if s.Type != TypeString && s.Type != TypeSecret {
			errs = append(errs, errors.New("pattern: only for string and secret"))
		}
	}
	if s.MaxLength == 0 && (s.Type == TypeString || s.Type == TypeSecret) {
		s.MaxLength = DefaultMaxLength
	}
	if s.MinLength < 0 || s.MaxLength < 0 || s.MaxLength > MaxStringLength || s.MinLength > s.MaxLength {
		errs = append(errs, fmt.Errorf("min_length/max_length: 0 <= min <= max <= %d", MaxStringLength))
	}
	switch s.Type {
	case TypeString, TypeSecret:
		if s.Min != 0 || s.Max != 0 || len(s.Options) > 0 {
			errs = append(errs, errors.New("min/max/options: not valid for this type"))
		}
	case TypeInt:
		if s.Min > s.Max {
			errs = append(errs, errors.New("min must not exceed max"))
		}
	case TypePort:
		if s.Min == 0 {
			s.Min = 1024
		}
		if s.Max == 0 {
			s.Max = 65535
		}
		if s.Min < 1024 || s.Max > 65535 || s.Min > s.Max {
			errs = append(errs, errors.New("port range must be within 1024-65535"))
		}
	case TypeBool:
	case TypeEnum:
		if len(s.Options) == 0 || len(s.Options) > 64 {
			errs = append(errs, errors.New("options: 1-64 required"))
		}
		for _, o := range s.Options {
			if !optionRe.MatchString(o) {
				errs = append(errs, fmt.Errorf("options: invalid option %q", o))
			}
		}
	default:
		errs = append(errs, errors.New("type: must be string, int, bool, enum, port or secret"))
	}
	if s.Generate && s.Type != TypeSecret {
		errs = append(errs, errors.New("generate: only for secret"))
	}
	if s.Type == TypeSecret && s.Default != "" {
		errs = append(errs, errors.New("default: secrets have no default"))
	}
	if len(errs) == 0 && s.Default != "" {
		if err := s.Check(s.Default); err != nil {
			errs = append(errs, fmt.Errorf("default: %w", err))
		}
	}
	return errors.Join(errs...)
}

// checkPlaceholders verifies that every {{...}} references a known key with
// a known filter.
func checkPlaceholders(s string, keys map[string]bool) error {
	for _, m := range placeholdRe.FindAllStringSubmatch(s, -1) {
		name, filter, _ := strings.Cut(m[1], "|")
		if !keys[name] {
			return fmt.Errorf("unknown placeholder %q", name)
		}
		if err := checkFilter(filter); err != nil {
			return fmt.Errorf("placeholder %q: %w", m[1], err)
		}
	}
	// Unbalanced braces are rejected so that a typo cannot leave a literal
	// "{{" in a rendered file.
	rest := placeholdRe.ReplaceAllString(s, "")
	if strings.Contains(rest, "{{") || strings.Contains(rest, "}}") {
		return errors.New("unbalanced placeholder braces")
	}
	return nil
}

func checkFilter(f string) error {
	switch {
	case f == "", f == "ue_bool", f == "int01":
		return nil
	case strings.HasPrefix(f, "flag:"):
		if !flagLiteralR.MatchString(strings.TrimPrefix(f, "flag:")) {
			return errors.New("invalid flag literal")
		}
		return nil
	}
	return fmt.Errorf("unknown filter %q", f)
}

// ValidateRelPath checks a path relative to the install directory.
func ValidateRelPath(p string) error {
	if p == "" || len(p) > 255 || path.IsAbs(p) || path.Clean(p) != p || p == "." || strings.HasPrefix(p, "../") || p == ".." ||
		strings.ContainsAny(p, "\\\x00") || !printable(p) {
		return fmt.Errorf("invalid relative path %q", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == "" {
			return fmt.Errorf("invalid relative path %q", p)
		}
	}
	return nil
}

func printable(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == ' ' || r == ' ' || r == '�' {
			return false
		}
	}
	return true
}
