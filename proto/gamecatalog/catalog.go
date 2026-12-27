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
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"sort"
	"strings"
	"syscall"
	"unicode"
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
	MaxTemplates             = 64
	MaxTemplateBytes         = 64 << 10
	MaxSettings              = 64
	MaxStringLength          = 256
	DefaultMaxLength         = 64
	MaxArgs                  = 64
	MaxConfigFiles           = 16
	MaxConfigFileBytes       = 32 << 10
	MaxEnv                   = 16
	MinGeneratedSecretLength = 12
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
		if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
			return nil, errors.New("gamecatalog: template_dir must be a clean absolute path")
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				sort.Strings(c.ids)
				return c, nil
			}
			return nil, err
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			f := filepath.Join(dir, e.Name())
			lst, err := os.Lstat(f)
			if err != nil {
				return nil, err
			}
			if !lst.Mode().IsRegular() {
				return nil, fmt.Errorf("gamecatalog: %s is not a regular file", f)
			}
			if lst.Size() > MaxTemplateBytes {
				return nil, fmt.Errorf("gamecatalog: %s exceeds %d bytes", f, MaxTemplateBytes)
			}
			b, err := readRegularTemplate(f, lst)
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

func readRegularTemplate(f string, lst os.FileInfo) ([]byte, error) {
	fh, err := os.OpenFile(f, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0) // #nosec G304 -- caller reads configured template_dir
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	st, err := fh.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(lst, st) || !st.Mode().IsRegular() {
		return nil, fmt.Errorf("gamecatalog: %s changed while reading", f)
	}
	if st.Size() > MaxTemplateBytes {
		return nil, fmt.Errorf("gamecatalog: %s exceeds %d bytes", f, MaxTemplateBytes)
	}
	b, err := io.ReadAll(io.LimitReader(fh, MaxTemplateBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxTemplateBytes {
		return nil, fmt.Errorf("gamecatalog: %s exceeds %d bytes", f, MaxTemplateBytes)
	}
	return b, nil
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
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("decode template: trailing data")
	}
	if err := checkDuplicateJSONKeys(b); err != nil {
		return nil, err
	}
	if err := t.validate(); err != nil {
		return nil, fmt.Errorf("template %q: %w", t.ID, err)
	}
	return &t, nil
}

func checkDuplicateJSONKeys(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	return checkJSONValue(dec, 0)
}

func checkJSONValue(dec *json.Decoder, depth int) error {
	if depth > 32 {
		return errors.New("decode template: nesting too deep")
	}
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("decode template: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return fmt.Errorf("decode template: %w", err)
			}
			key, ok := kt.(string)
			if !ok {
				return errors.New("decode template: expected object key")
			}
			if seen[key] {
				return fmt.Errorf("decode template: duplicate JSON key %q", key)
			}
			seen[key] = true
			if err := checkJSONValue(dec, depth+1); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	case '[':
		for dec.More() {
			if err := checkJSONValue(dec, depth+1); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	}
	return fmt.Errorf("decode template: unexpected delimiter %q", delim)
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
	settingTypes := map[string]SettingType{}
	for _, b := range BuiltinVars {
		keys[b] = true
	}
	for i := range t.Settings {
		s := &t.Settings[i]
		if keys[s.Key] {
			add("settings[%d]: duplicate or reserved key %q", i, s.Key)
		} else {
			keys[s.Key] = true
			settingTypes[s.Key] = s.Type
		}
		if err := s.validate(); err != nil {
			add("settings[%d] (%s): %w", i, s.Key, err)
		}
	}
	type portBinding struct {
		protocol string
		setting  string
		offset   int
	}
	portSeen := map[string]bool{}
	bindingSeen := map[portBinding]int{}
	fixedPortSeen := map[string]int{}
	validPorts := make([]bool, len(t.Ports))
	for i, p := range t.Ports {
		if !portNameRe.MatchString(p.Name) || portSeen[p.Name] {
			add("ports[%d]: invalid or duplicate name", i)
		}
		portSeen[p.Name] = true
		protoOK := p.Protocol == "tcp" || p.Protocol == "udp"
		if !protoOK {
			add("ports[%d]: protocol must be tcp or udp", i)
		}
		s, ok := t.Setting(p.Setting)
		settingOK := ok && s.Type == TypePort
		if !settingOK {
			add("ports[%d]: setting %q must be a port setting", i, p.Setting)
		}
		offsetOK := p.Offset >= 0 && p.Offset <= 100
		if !offsetOK {
			add("ports[%d]: offset must be 0-100", i)
		}
		if !protoOK || !settingOK || !offsetOK || s.Min < 1024 || s.Max > 65535 || s.Min > s.Max {
			continue
		}
		validPorts[i] = true
		if s.Max+int64(p.Offset) > 65535 {
			add("ports[%d]: setting %q max %d + offset %d exceeds 65535", i, p.Setting, s.Max, p.Offset)
		}
		b := portBinding{protocol: p.Protocol, setting: p.Setting, offset: p.Offset}
		if prev, dup := bindingSeen[b]; dup {
			add("ports[%d]: collides with ports[%d] (%s %s+%d)", i, prev, p.Protocol, p.Setting, p.Offset)
		} else {
			bindingSeen[b] = i
		}
		if s.Min == s.Max {
			eff := fmt.Sprintf("%s/%d", p.Protocol, s.Min+int64(p.Offset))
			if prev, dup := fixedPortSeen[eff]; dup {
				add("ports[%d]: fixed port collides with ports[%d] (%s)", i, prev, eff)
			} else {
				fixedPortSeen[eff] = i
			}
		}
	}
	if cs, ok := t.Setting(t.Console.PortSetting); ok && cs.Type == TypePort && cs.Min >= 1024 && cs.Max <= 65535 && cs.Min == cs.Max {
		for i, p := range t.Ports {
			if !validPorts[i] || (p.Setting == t.Console.PortSetting && p.Offset == 0) {
				continue
			}
			s, _ := t.Setting(p.Setting)
			if s.Min == s.Max && s.Min+int64(p.Offset) == cs.Min {
				add("ports[%d]: fixed port %d collides with console port %s", i, cs.Min, t.Console.PortSetting)
			}
		}
	}
	errs = append(errs, t.validateConsole())
	errs = append(errs, t.validateStart(keys, settingTypes))
	if len(t.ConfigFiles) > MaxConfigFiles {
		add("config_files: at most %d", MaxConfigFiles)
	}
	paths := map[string]bool{}
	var validPaths []string
	for i, f := range t.ConfigFiles {
		if err := ValidateRelPath(f.Path); err != nil {
			add("config_files[%d]: %w", i, err)
		} else {
			if paths[f.Path] {
				add("config_files[%d]: duplicate path", i)
			} else {
				validPaths = append(validPaths, f.Path)
			}
			paths[f.Path] = true
		}
		switch f.Format {
		case FormatProperties, FormatINI, FormatText:
		default:
			add("config_files[%d]: format must be properties, ini or text", i)
		}
		if len(f.Content) > MaxConfigFileBytes {
			add("config_files[%d]: content exceeds %d bytes", i, MaxConfigFileBytes)
		}
		if err := checkPlaceholders(f.Content, keys, settingTypes); err != nil {
			add("config_files[%d]: %w", i, err)
		}
	}
	sort.Strings(validPaths)
	for i := 0; i < len(validPaths)-1; i++ {
		prefix := validPaths[i] + "/"
		for j := i + 1; j < len(validPaths); j++ {
			if strings.HasPrefix(validPaths[j], prefix) {
				add("config_files: path %q conflicts with %q", validPaths[i], validPaths[j])
				break
			}
			if !strings.HasPrefix(validPaths[j], validPaths[i]) {
				break
			}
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
	if err := ValidateRelPath(m.Jar); err != nil || strings.Contains(m.Jar, "/") || strings.HasPrefix(m.Jar, ".") || !strings.HasSuffix(m.Jar, ".jar") {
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

func (t *Template) validateStart(keys map[string]bool, settingTypes map[string]SettingType) error {
	s := t.Start
	var errs []error
	if len(s.Command) > 512 || !printable(s.Command) {
		errs = append(errs, errors.New("start.command: at most 512 printable characters"))
	}
	if !strings.HasPrefix(s.Command, "{{") && !strings.HasPrefix(s.Command, "/") {
		errs = append(errs, errors.New("start.command: must be absolute or start with {{install_dir}} / {{java}}"))
	}
	if strings.HasPrefix(s.Command, "{{") && !strings.HasPrefix(s.Command, "{{"+VarInstallDir+"}}/") && s.Command != "{{"+VarJava+"}}" {
		errs = append(errs, errors.New("start.command: only {{install_dir}}/... or {{java}} may be used as placeholder"))
	}
	if strings.Contains(s.Command, "..") {
		errs = append(errs, errors.New(`start.command: must not contain ".."`))
	}
	switch {
	case s.Command == "{{"+VarJava+"}}":
	case strings.HasPrefix(s.Command, "{{"+VarInstallDir+"}}/"):
		rel := strings.TrimPrefix(s.Command, "{{"+VarInstallDir+"}}/")
		if strings.Contains(rel, "{{") || strings.Contains(rel, "}}") {
			errs = append(errs, errors.New("start.command: must not contain placeholders after {{install_dir}}/"))
		} else if err := ValidateRelPath(rel); err != nil || strings.ContainsAny(rel, forbiddenChars+" ") {
			errs = append(errs, errors.New("start.command: invalid executable path after {{install_dir}}/"))
		}
	case strings.HasPrefix(s.Command, "/"):
		if strings.Contains(s.Command, "{{") || strings.Contains(s.Command, "}}") {
			errs = append(errs, errors.New("start.command: must not contain placeholders"))
		} else if path.Clean(s.Command) != s.Command || strings.ContainsAny(s.Command, forbiddenChars+" \\") {
			errs = append(errs, errors.New("start.command: must be a clean absolute path without special characters"))
		}
	}
	if err := checkPlaceholders(s.Command, keys, settingTypes); err != nil {
		errs = append(errs, fmt.Errorf("start.command: %w", err))
	}
	if len(s.Args) > MaxArgs {
		errs = append(errs, fmt.Errorf("start.args: at most %d", MaxArgs))
	}
	for i, a := range s.Args {
		if len(a) > 512 || !printable(a) {
			errs = append(errs, fmt.Errorf("start.args[%d]: at most 512 printable characters", i))
		}
		if err := checkPlaceholders(a, keys, settingTypes); err != nil {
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
		if err := checkPlaceholders(v, keys, settingTypes); err != nil {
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
		if err := checkAnchoredPattern(s.Pattern); err != nil {
			errs = append(errs, err)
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
		optSeen := map[string]bool{}
		for _, o := range s.Options {
			if !optionRe.MatchString(o) {
				errs = append(errs, fmt.Errorf("options: invalid option %q", o))
			} else if optSeen[o] {
				errs = append(errs, fmt.Errorf("options: duplicate option %q", o))
			}
			optSeen[o] = true
		}
	default:
		errs = append(errs, errors.New("type: must be string, int, bool, enum, port or secret"))
	}
	if s.Generate && s.Type != TypeSecret {
		errs = append(errs, errors.New("generate: only for secret"))
	}
	if s.Generate && s.Type == TypeSecret {
		if s.MaxLength >= 0 && s.MaxLength < MinGeneratedSecretLength {
			errs = append(errs, fmt.Errorf("max_length: generated secrets must allow at least %d characters", MinGeneratedSecretLength))
		} else if s.re != nil && s.MinLength >= 0 && s.MaxLength <= MaxStringLength && s.MinLength <= s.MaxLength {
			genLen := min(max(s.MinLength, 24), s.MaxLength)
			if err := checkSecretPatternCompatibility(s.re, genLen); err != nil {
				errs = append(errs, err)
			}
		}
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

func checkAnchoredPattern(pattern string) error {
	if !strings.HasPrefix(pattern, "^") || !strings.HasSuffix(pattern, "$") {
		return errors.New("pattern: must be anchored with ^...$")
	}
	ast, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		// Leave the syntax error to regexp.Compile so callers see one error.
		return nil
	}
	if ast.Op != syntax.OpConcat || len(ast.Sub) < 2 || ast.Sub[0].Op != syntax.OpBeginText || ast.Sub[len(ast.Sub)-1].Op != syntax.OpEndText {
		return errors.New("pattern: must be anchored with ^...$")
	}
	return nil
}

func checkSecretPatternCompatibility(re *regexp.Regexp, genLen int) error {
	if genLen < MinGeneratedSecretLength || genLen > MaxStringLength {
		return fmt.Errorf("generated secret length %d out of bounds (%d-%d)", genLen, MinGeneratedSecretLength, MaxStringLength)
	}
	alphaLen := len(secretAlphabet)
	offsets := make([]int, 0, alphaLen/genLen+2)
	for offset := 0; offset < alphaLen; offset += genLen {
		offsets = append(offsets, offset)
	}
	// Also test starting with a digit (last char of secretAlphabet) so patterns
	// that forbid leading digits fail validation instead of intermittently at runtime.
	offsets = append(offsets, alphaLen-1)
	for _, offset := range offsets {
		var b strings.Builder
		b.Grow(genLen)
		for i := 0; i < genLen; i++ {
			b.WriteByte(secretAlphabet[(offset+i)%alphaLen])
		}
		if !re.MatchString(b.String()) {
			return errors.New("pattern: incompatible with generated secrets")
		}
	}
	return nil
}

// checkPlaceholders verifies that every {{...}} references a known key with
// a known filter.
func checkPlaceholders(s string, keys map[string]bool, settingTypes map[string]SettingType) error {
	for _, m := range placeholdRe.FindAllStringSubmatch(s, -1) {
		name, filter, hasFilter := strings.Cut(m[1], "|")
		if !keys[name] {
			return fmt.Errorf("unknown placeholder %q", name)
		}
		if hasFilter {
			if filter == "" {
				return fmt.Errorf("placeholder %q: empty filter", m[1])
			}
			if err := checkFilter(filter); err != nil {
				return fmt.Errorf("placeholder %q: %w", m[1], err)
			}
			if settingTypes[name] != TypeBool {
				return fmt.Errorf("placeholder %q: filter %q requires a bool setting", m[1], filter)
			}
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
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' || r == '\ufffd' {
			return false
		}
	}
	return true
}
