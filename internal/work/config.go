package work

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/pelletier/go-toml/v2"
)

const (
	configEnv            = "WORK_CONFIG"
	defaultCanonicalRoot = "/dev"
	defaultContainerHome = "/home/work"
	defaultBuiltImage    = "work-base:debian13-mise"
)

// Config is the host-only global work configuration loaded from ~/.config/work/config.toml.
type Config struct {
	Path       string
	Dir        string
	Exists     bool
	Container  ContainerConfig
	State      StateConfig
	Tools      ToolsConfig
	Profiles   map[string]ProfileConfig
	Hosts      map[string]HostConfig
	Workspaces map[string]WorkspaceConfig
}

// ContainerConfig contains default container settings.
type ContainerConfig struct {
	Runtime        string   `toml:"runtime,omitempty"`
	BaseImage      string   `toml:"base_image"`
	Shell          string   `toml:"shell"`
	CanonicalRoot  string   `toml:"canonical_root,omitempty"`
	Home           string   `toml:"home,omitempty"`
	SSH            bool     `toml:"ssh"`
	ReadOnlyRoot   bool     `toml:"read_only_root"`
	CPUs           int      `toml:"cpus,omitempty"`
	Memory         string   `toml:"memory,omitempty"`
	PidsLimit      int      `toml:"pids_limit,omitempty"`
	MiseConfig     string   `toml:"mise_config,omitempty"`
	MiseExclude    []string `toml:"mise_exclude,omitempty"`
	EnvPassthrough []string `toml:"env_passthrough,omitempty"`
}

// EffectiveRuntime returns the configured container runtime or "auto".
func (c ContainerConfig) EffectiveRuntime() string {
	if strings.TrimSpace(c.Runtime) == "" {
		return runtimeAuto
	}
	return strings.TrimSpace(c.Runtime)
}

// EffectiveCanonicalRoot returns the configured canonical container mount root or "/dev".
func (c ContainerConfig) EffectiveCanonicalRoot() string {
	if strings.TrimSpace(c.CanonicalRoot) == "" {
		return defaultCanonicalRoot
	}
	return path.Clean(strings.TrimSpace(c.CanonicalRoot))
}

// EffectiveHome returns the configured container home directory or "/home/work".
func (c ContainerConfig) EffectiveHome() string {
	if strings.TrimSpace(c.Home) == "" {
		return defaultContainerHome
	}
	return path.Clean(strings.TrimSpace(c.Home))
}

// StateConfig contains local state and cache paths.
type StateConfig struct {
	Root      string `toml:"root"`
	CacheRoot string `toml:"cache_root,omitempty"`
}

// ToolsConfig controls allowlisted coding-agent and CLI seeding into session homes.
type ToolsConfig struct {
	Pi     *bool `toml:"pi,omitempty"`
	Claude *bool `toml:"claude,omitempty"`
	Codex  *bool `toml:"codex,omitempty"`
	Agy    *bool `toml:"agy,omitempty"`
	GH     *bool `toml:"gh,omitempty"`
}

func boolOrTrue(v *bool) bool {
	if v == nil {
		return true
	}
	return *v
}

// PiEnabled reports whether Pi config seeding is enabled.
func (t ToolsConfig) PiEnabled() bool { return boolOrTrue(t.Pi) }

// ClaudeEnabled reports whether Claude Code config seeding is enabled.
func (t ToolsConfig) ClaudeEnabled() bool { return boolOrTrue(t.Claude) }

// CodexEnabled reports whether Codex CLI config seeding is enabled.
func (t ToolsConfig) CodexEnabled() bool { return boolOrTrue(t.Codex) }

// AgyEnabled reports whether Antigravity CLI config seeding is enabled.
func (t ToolsConfig) AgyEnabled() bool { return boolOrTrue(t.Agy) }

// GHEnabled reports whether read-only host gh config mounting is enabled.
func (t ToolsConfig) GHEnabled() bool { return boolOrTrue(t.GH) }

// HostConfig defines a named remote SSH host alias in config.toml.
type HostConfig struct {
	Target       string `toml:"target,omitempty"`
	ForwardAgent bool   `toml:"forward_agent,omitempty"`
}

// WorkspaceConfig defines a host-owned workspace configuration under [workspaces.<alias>].
type WorkspaceConfig struct {
	Path           string   `toml:"path"`
	Image          string   `toml:"image,omitempty"`
	Ports          []any    `toml:"ports,omitempty"`
	Repos          []string `toml:"repos,omitempty"`
	EnvPassthrough []string `toml:"env_passthrough,omitempty"`
	CPUs           int      `toml:"cpus,omitempty"`
	Memory         string   `toml:"memory,omitempty"`
	Profile        string   `toml:"profile,omitempty"`
	Shell          string   `toml:"shell,omitempty"`
	Runtime        string   `toml:"runtime,omitempty"`
	TrustMise      bool     `toml:"trust_mise,omitempty"`
}

func (w WorkspaceConfig) parsedPorts(alias string) ([]portSpec, error) {
	return parseConfigPortSpecs("workspaces."+alias+".ports", w.Ports)
}

type configFile struct {
	Container  ContainerConfig            `toml:"container"`
	State      StateConfig                `toml:"state"`
	Tools      ToolsConfig                `toml:"tools,omitempty"`
	Profiles   map[string]ProfileConfig   `toml:"profiles,omitempty"`
	Hosts      map[string]HostConfig      `toml:"hosts,omitempty"`
	Workspaces map[string]WorkspaceConfig `toml:"workspaces,omitempty"`
}

// DefaultConfigDir returns the global work config directory.
func DefaultConfigDir() (string, error) {
	if xdgConfigHome := os.Getenv("XDG_CONFIG_HOME"); xdgConfigHome != "" {
		return filepath.Join(xdgConfigHome, "work"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("find home directory: %w", err)
	}
	return filepath.Join(home, ".config", "work"), nil
}

// DefaultConfigPath returns the global work config path.
func DefaultConfigPath() (string, error) {
	dir, err := DefaultConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.toml"), nil
}

// LoadConfig loads and validates the host-only work configuration file.
func LoadConfig(cfgPath string) (*Config, error) {
	expanded, err := resolveConfigPath(cfgPath)
	if err != nil {
		return nil, err
	}
	cfg := emptyConfig(expanded)
	if err := ensurePrivateDirIfExists(cfg.Dir, "config directory"); err != nil {
		return nil, err
	}

	info, err := os.Lstat(filepath.Clean(expanded))
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat config %s: %w", expanded, err)
	}
	if err := ensurePrivateInfo(expanded, "config file", info, false, 0o600); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Clean(expanded))
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", expanded, err)
	}
	cfg.Exists = true
	if strings.TrimSpace(string(data)) == "" {
		return nil, fmt.Errorf("config %s is empty; run `work init --force` to recreate it", expanded)
	}
	if err := cfg.load(data); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", expanded, err)
	}
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("validate config %s: %w", expanded, err)
	}
	return cfg, nil
}

// loadOptionalConfig loads config.toml if present, returning (nil, false, nil)
// only when the config file does not exist. Permission errors (e.g. 0644) and
// TOML syntax/validation errors are never swallowed.
func loadOptionalConfig(cfgPath string) (*Config, bool, error) {
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		return nil, false, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	if !cfg.Exists {
		return nil, false, nil
	}
	return cfg, true, nil
}

func resolveConfigPath(cfgPath string) (string, error) {
	if cfgPath == "" {
		cfgPath = os.Getenv(configEnv)
	}
	if cfgPath == "" {
		defaultPath, err := DefaultConfigPath()
		if err != nil {
			return "", err
		}
		cfgPath = defaultPath
	}
	expanded, err := expandPath(cfgPath)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(expanded) {
		absPath, absErr := filepath.Abs(expanded)
		if absErr != nil {
			return "", fmt.Errorf("resolve config path %q: %w", expanded, absErr)
		}
		return absPath, nil
	}
	return expanded, nil
}

func emptyConfig(cfgPath string) *Config {
	return &Config{Path: cfgPath, Dir: filepath.Dir(cfgPath)}
}

func (c *Config) load(data []byte) error {
	var file configFile
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&file); err != nil {
		return err
	}
	c.Container = file.Container
	c.State = file.State
	c.Tools = file.Tools
	c.Profiles = file.Profiles
	c.Hosts = file.Hosts
	c.Workspaces = file.Workspaces
	return nil
}

func (c *Config) validate() error {
	if err := validateRuntimeName(c.Container.Runtime, true); err != nil {
		return err
	}
	if err := validateContainerImageRef("container.base_image", c.Container.BaseImage); err != nil {
		return err
	}
	if err := validateContainerShell("container.shell", c.Container.Shell); err != nil {
		return err
	}
	if err := validateContainerAbsPath("container.canonical_root", c.Container.CanonicalRoot); err != nil {
		return err
	}
	if err := validateContainerHomePath("container.home", c.Container.Home); err != nil {
		return err
	}
	if err := validateContainerPathSeparation("container.canonical_root", c.Container.EffectiveCanonicalRoot(), "container.home", c.Container.EffectiveHome()); err != nil {
		return err
	}
	if c.Container.CPUs < 0 {
		return errors.New("container.cpus must be >= 0")
	}
	if c.Container.PidsLimit < 0 {
		return errors.New("container.pids_limit must be >= 0")
	}
	if err := validateContainerEnvKeys("container.env_passthrough", c.Container.EnvPassthrough); err != nil {
		return err
	}
	if strings.TrimSpace(c.Container.MiseConfig) != "" {
		if _, err := expandPath(c.Container.MiseConfig); err != nil {
			return fmt.Errorf("container.mise_config: %w", err)
		}
	}
	if strings.TrimSpace(c.State.Root) == "" {
		return errors.New("state.root is required")
	}
	if err := validateHostMountPath("state.root", c.State.Root); err != nil {
		return err
	}
	stateRoot, err := expandPath(c.State.Root)
	if err != nil {
		return fmt.Errorf("state.root: %w", err)
	}
	if err := validateHostMountPath("state.root", stateRoot); err != nil {
		return err
	}
	if strings.TrimSpace(c.State.CacheRoot) != "" {
		if err := validateHostMountPath("state.cache_root", c.State.CacheRoot); err != nil {
			return err
		}
		cacheRoot, err := expandPath(c.State.CacheRoot)
		if err != nil {
			return fmt.Errorf("state.cache_root: %w", err)
		}
		if err := validateHostMountPath("state.cache_root", cacheRoot); err != nil {
			return err
		}
		if !isPathWithin(cacheRoot, stateRoot) {
			return fmt.Errorf("state.cache_root %q must reside within state.root %q", c.State.CacheRoot, c.State.Root)
		}
	}
	for alias, hostCfg := range c.Hosts {
		if strings.TrimSpace(alias) == "" {
			return errors.New("hosts alias name must not be empty")
		}
		target := strings.TrimSpace(hostCfg.Target)
		if target == "" {
			target = alias
		}
		if _, err := validateRemoteHost(target); err != nil {
			return fmt.Errorf("hosts.%s: %w", alias, err)
		}
	}
	if err := validateProfiles(c.Profiles); err != nil {
		return err
	}
	for alias, wsCfg := range c.Workspaces {
		if strings.TrimSpace(alias) == "" {
			return errors.New("workspaces alias name must not be empty")
		}
		if strings.TrimSpace(wsCfg.Path) == "" {
			return fmt.Errorf("workspaces.%s.path is required", alias)
		}
		if _, err := expandPath(wsCfg.Path); err != nil {
			return fmt.Errorf("workspaces.%s.path: %w", alias, err)
		}
		if strings.TrimSpace(wsCfg.Image) != "" {
			if err := validateContainerImageRef("workspaces."+alias+".image", wsCfg.Image); err != nil {
				return err
			}
		}
		if strings.TrimSpace(wsCfg.Shell) != "" {
			if err := validateContainerShell("workspaces."+alias+".shell", wsCfg.Shell); err != nil {
				return err
			}
		}
		if err := validateRuntimeName(wsCfg.Runtime, true); err != nil {
			return fmt.Errorf("workspaces.%s: %w", alias, err)
		}
		if wsCfg.CPUs < 0 {
			return fmt.Errorf("workspaces.%s.cpus must be >= 0", alias)
		}
		if _, err := wsCfg.parsedPorts(alias); err != nil {
			return err
		}
		if err := validateContainerEnvKeys("workspaces."+alias+".env_passthrough", wsCfg.EnvPassthrough); err != nil {
			return err
		}
		if strings.TrimSpace(wsCfg.Profile) != "" {
			if _, err := resolveProfile(c, wsCfg.Profile); err != nil {
				return fmt.Errorf("workspaces.%s.profile: %w", alias, err)
			}
		}
	}
	return nil
}

// ResolveHostAlias resolves a configured host alias to its SSH target and ForwardAgent flag.
func (c *Config) ResolveHostAlias(host string) (sshTarget string, forwardAgent bool) {
	trimmed := strings.TrimSpace(host)
	if c == nil || trimmed == "" {
		return trimmed, false
	}
	if hc, ok := c.Hosts[trimmed]; ok {
		target := strings.TrimSpace(hc.Target)
		if target == "" {
			target = trimmed
		}
		return target, hc.ForwardAgent
	}
	return trimmed, false
}

// ResolveWorkspaceAlias looks up a named workspace alias in config.toml.
func (c *Config) ResolveWorkspaceAlias(alias string) (WorkspaceConfig, bool) {
	if c == nil || len(c.Workspaces) == 0 {
		return WorkspaceConfig{}, false
	}
	ws, ok := c.Workspaces[strings.TrimSpace(alias)]
	return ws, ok
}

// ResolveWorkspaceByPath finds a configured [workspaces.<alias>] whose canonical
// path matches targetPath.
func (c *Config) ResolveWorkspaceByPath(targetPath string) (string, WorkspaceConfig, bool) {
	if c == nil || len(c.Workspaces) == 0 || strings.TrimSpace(targetPath) == "" {
		return "", WorkspaceConfig{}, false
	}
	canonTarget, err := resolveCanonicalPathWithAncestor(targetPath)
	if err != nil {
		return "", WorkspaceConfig{}, false
	}
	aliases := make([]string, 0, len(c.Workspaces))
	for alias := range c.Workspaces {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	for _, alias := range aliases {
		ws := c.Workspaces[alias]
		expanded, expErr := expandPath(ws.Path)
		if expErr != nil {
			continue
		}
		canonWS, wsErr := resolveCanonicalPathWithAncestor(expanded)
		if wsErr != nil {
			continue
		}
		if canonWS == canonTarget {
			return alias, ws, true
		}
	}
	return "", WorkspaceConfig{}, false
}

// StateRootPath returns the expanded state root path.
func (c *Config) StateRootPath() (string, error) {
	if err := validateHostMountPath("state.root", c.State.Root); err != nil {
		return "", err
	}
	p, err := expandPath(c.State.Root)
	if err != nil {
		return "", err
	}
	if err := validateHostMountPath("state.root", p); err != nil {
		return "", err
	}
	return p, nil
}

// CacheRootPath returns the expanded optional cache root path, or "" if unset.
func (c *Config) CacheRootPath() (string, error) {
	trimmed := strings.TrimSpace(c.State.CacheRoot)
	if trimmed == "" {
		return "", nil
	}
	if err := validateHostMountPath("state.cache_root", trimmed); err != nil {
		return "", err
	}
	p, err := expandPath(trimmed)
	if err != nil {
		return "", err
	}
	if err := validateHostMountPath("state.cache_root", p); err != nil {
		return "", err
	}
	return p, nil
}

// MiseConfigPath returns the expanded optional Mise config path, or "" if unset.
func (c *Config) MiseConfigPath() (string, error) {
	if strings.TrimSpace(c.Container.MiseConfig) == "" {
		return "", nil
	}
	return expandPath(strings.TrimSpace(c.Container.MiseConfig))
}

func validateRuntimeName(name string, allowEmpty bool) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		if allowEmpty {
			return nil
		}
		return errors.New("container.runtime is required")
	}
	switch trimmed {
	case runtimeAuto, runtimeDocker, runtimeApple:
		return nil
	default:
		return fmt.Errorf("unsupported container.runtime %q; expected auto, docker, or apple", trimmed)
	}
}

var reservedContainerRoots = []string{
	"/bin", "/sbin", "/usr", "/lib", "/lib64", "/etc", "/proc", "/sys",
	"/run", "/var", "/tmp", "/mise", "/cache", "/root",
	"/dev/shm", "/dev/pts", "/dev/null", "/dev/zero", "/dev/full",
	"/dev/random", "/dev/urandom", "/dev/tty", "/dev/console", "/dev/ptmx",
	"/dev/mqueue", "/dev/fd", "/dev/stdin", "/dev/stdout", "/dev/stderr",
}

func validateHostMountPath(field string, value string) error {
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b == 0 {
			return fmt.Errorf("%s must not contain NUL", field)
		}
		if b == ':' {
			return fmt.Errorf("%s must not contain ':'", field)
		}
		if b < 0x20 || b == 0x7f {
			return fmt.Errorf("%s must not contain control characters", field)
		}
	}
	return nil
}

func validateContainerAbsPath(field string, value string) error {
	if value == "" {
		return nil
	}
	for _, r := range value {
		if r == '\x00' {
			return fmt.Errorf("%s must not contain NUL", field)
		}
		if r == ':' {
			return fmt.Errorf("%s must not contain ':'", field)
		}
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%s must not contain control characters", field)
		}
	}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	if !strings.HasPrefix(trimmed, "/") {
		return fmt.Errorf("%s must be an absolute path starting with /", field)
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "/" {
		return fmt.Errorf("%s must not be /", field)
	}
	for _, reserved := range reservedContainerRoots {
		if cleaned == reserved || strings.HasPrefix(cleaned, reserved+"/") {
			return fmt.Errorf("%s %q must not target reserved container path %s", field, value, reserved)
		}
	}
	return nil
}

func validateContainerHomePath(field string, value string) error {
	if err := validateContainerAbsPath(field, value); err != nil {
		return err
	}
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "/dev" || strings.HasPrefix(cleaned, "/dev/") {
		return fmt.Errorf("%s %q must not target reserved container path /dev", field, value)
	}
	return nil
}

func validateContainerShell(field string, value string) error {
	if value == "" {
		return fmt.Errorf("%s is required", field)
	}
	for _, r := range value {
		if r == '\x00' {
			return fmt.Errorf("%s must not contain NUL", field)
		}
		if r == ':' {
			return fmt.Errorf("%s must not contain ':'", field)
		}
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return fmt.Errorf("%s must not contain whitespace or control characters", field)
		}
	}
	if !strings.HasPrefix(value, "/") {
		return fmt.Errorf("%s must be an absolute path starting with /", field)
	}
	return nil
}

func validateContainerToken(field string, val string) error {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" || trimmed != val {
		return fmt.Errorf("%s %q must not be empty or have surrounding whitespace", field, val)
	}
	if strings.HasPrefix(trimmed, "-") {
		return fmt.Errorf("%s %q must not start with '-'", field, val)
	}
	for _, r := range trimmed {
		if r == '\x00' || r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return fmt.Errorf("%s %q must not contain whitespace or control characters", field, val)
		}
	}
	return nil
}

func validateContainerImageRef(field string, ref string) error {
	return validateContainerToken(field, ref)
}

func validateContainerName(name string) error {
	return validateContainerToken("container name", name)
}

var reservedContainerEnvExact = map[string]struct{}{
	"HOME": {}, "PATH": {}, "USER": {}, "LOGNAME": {}, "SSH_AUTH_SOCK": {},
}

var reservedContainerEnvPrefixes = []string{"XDG_", "MISE_", "GIT_", "WORK_SESSION_"}

// validateContainerEnvKey rejects invalid or reserved environment variable names.
func validateContainerEnvKey(key string) error {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" || trimmed != key {
		return fmt.Errorf("environment variable name %q must not be empty or have surrounding whitespace", key)
	}
	for i, r := range trimmed {
		isLetter := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_'
		isDigit := r >= '0' && r <= '9'
		if i == 0 && !isLetter {
			return fmt.Errorf("invalid environment variable name %q", key)
		}
		if !isLetter && !isDigit {
			return fmt.Errorf("invalid environment variable name %q", key)
		}
	}
	upper := strings.ToUpper(trimmed)
	if _, reserved := reservedContainerEnvExact[upper]; reserved {
		return fmt.Errorf("environment variable %q is reserved by work", key)
	}
	for _, prefix := range reservedContainerEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return fmt.Errorf("environment variable %q is reserved by work (%s*)", key, prefix)
		}
	}
	return nil
}

func validateContainerEnvKeys(field string, keys []string) error {
	for _, k := range keys {
		if err := validateContainerEnvKey(k); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
	}
	return nil
}

func containerPathsOverlap(a string, b string) bool {
	ta := strings.TrimSpace(a)
	tb := strings.TrimSpace(b)
	if ta == "" || tb == "" {
		return false
	}
	ca := path.Clean(ta)
	cb := path.Clean(tb)
	if ca == "." || cb == "." {
		return false
	}
	if ca == cb || ca == "/" || cb == "/" {
		return true
	}
	return strings.HasPrefix(ca, cb+"/") || strings.HasPrefix(cb, ca+"/")
}

func validateContainerPathSeparation(aField string, aPath string, bField string, bPath string) error {
	if containerPathsOverlap(aPath, bPath) {
		return fmt.Errorf("%s (%s) must not overlap %s (%s)", bField, path.Clean(strings.TrimSpace(bPath)), aField, path.Clean(strings.TrimSpace(aPath)))
	}
	return nil
}

func expandPath(p string) (string, error) {
	if strings.ContainsRune(p, '\x00') {
		return "", errors.New("path must not contain NUL")
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand %q: %w", p, err)
		}
		if p == "~" {
			return home, nil
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}

func parseHumanDuration(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errors.New("duration must not be empty")
	}
	if strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "+") {
		return 0, fmt.Errorf("duration %q must be positive", raw)
	}

	const maxDuration = time.Duration(math.MaxInt64)
	var total time.Duration
	s := trimmed
	for len(s) > 0 {
		i := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == 0 || i == len(s) {
			return 0, fmt.Errorf("invalid duration %q (expected e.g. 14d, 72h, 30m)", raw)
		}
		val, err := strconv.ParseInt(s[:i], 10, 64)
		if err != nil || val < 0 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		j := i
		for j < len(s) && (s[j] < '0' || s[j] > '9') {
			j++
		}
		unit := s[i:j]
		var mult time.Duration
		switch unit {
		case "w":
			mult = 7 * 24 * time.Hour
		case "d":
			mult = 24 * time.Hour
		case "h":
			mult = time.Hour
		case "m":
			mult = time.Minute
		case "s":
			mult = time.Second
		case "ms":
			mult = time.Millisecond
		default:
			return 0, fmt.Errorf("unsupported duration unit %q in %q (supported: w, d, h, m, s, ms)", unit, raw)
		}
		if val > int64(maxDuration/mult) {
			return 0, fmt.Errorf("duration %q overflows maximum supported duration", raw)
		}
		part := time.Duration(val) * mult
		if total > maxDuration-part {
			return 0, fmt.Errorf("duration %q overflows maximum supported duration", raw)
		}
		total += part
		s = s[j:]
	}
	if total <= 0 {
		return 0, fmt.Errorf("duration %q must be greater than zero", raw)
	}
	return total, nil
}
