package work

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

const (
	configEnv            = "WORK_CONFIG"
	defaultCanonicalRoot = "/dev"
	defaultContainerHome = "/home/work"
	defaultBuiltImage    = "work-base:debian13-mise"
)

// Config is the global work configuration loaded from config.toml.
type Config struct {
	Path       string
	Dir        string
	Exists     bool
	Container  ContainerConfig
	State      StateConfig
	Tools      ToolsConfig
	Hosts      map[string]HostConfig
	Workspaces map[string]WorkspaceAliasConfig
}

// ContainerConfig contains defaults used when a project does not override them.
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
	MiseConfig     string   `toml:"mise_config,omitempty"`
	MiseExclude    []string `toml:"mise_exclude,omitempty"`
	EnvPassthrough []string `toml:"env_passthrough,omitempty"`
	AutoSeed       *bool    `toml:"auto_seed,omitempty"`
}

// AutoSeedEnabled reports whether copy-on-write dependency auto-seeding is enabled (default true).
func (c ContainerConfig) AutoSeedEnabled() bool {
	return boolOrDefault(c.AutoSeed, true)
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
	return filepath.Clean(strings.TrimSpace(c.CanonicalRoot))
}

// EffectiveHome returns the configured container home directory or "/home/work".
func (c ContainerConfig) EffectiveHome() string {
	if strings.TrimSpace(c.Home) == "" {
		return defaultContainerHome
	}
	return filepath.Clean(strings.TrimSpace(c.Home))
}

// StateConfig contains local state and cache paths.
type StateConfig struct {
	Root      string `toml:"root"`
	CacheRoot string `toml:"cache_root,omitempty"`
}

// ToolsConfig controls host agent and CLI state integration inside containers.
type ToolsConfig struct {
	Pi         *bool `toml:"pi,omitempty"`
	Agy        *bool `toml:"agy,omitempty"`
	Codex      *bool `toml:"codex,omitempty"`
	Claude     *bool `toml:"claude,omitempty"`
	GH         *bool `toml:"gh,omitempty"`
	Azure      *bool `toml:"azure,omitempty"`
	Cloudflare *bool `toml:"cloudflare,omitempty"`
}

func boolOrDefault(v *bool, fallback bool) bool {
	if v == nil {
		return fallback
	}
	return *v
}

// PiEnabled reports whether host Pi config and project-scoped session mounts are enabled.
func (t ToolsConfig) PiEnabled() bool { return boolOrDefault(t.Pi, true) }

// AgyEnabled reports whether host Antigravity CLI state mounting is enabled.
func (t ToolsConfig) AgyEnabled() bool { return boolOrDefault(t.Agy, true) }

// CodexEnabled reports whether host Codex CLI state mounting is enabled.
func (t ToolsConfig) CodexEnabled() bool { return boolOrDefault(t.Codex, true) }

// ClaudeEnabled reports whether host Claude Code state mounting is enabled.
func (t ToolsConfig) ClaudeEnabled() bool { return boolOrDefault(t.Claude, true) }

// GHEnabled reports whether read-only host gh config mounting is enabled.
func (t ToolsConfig) GHEnabled() bool { return boolOrDefault(t.GH, true) }

// AzureEnabled reports whether host Azure CLI config mounting is enabled.
func (t ToolsConfig) AzureEnabled() bool { return boolOrDefault(t.Azure, false) }

// CloudflareEnabled reports whether host Wrangler/Cloudflare config mounting is enabled.
func (t ToolsConfig) CloudflareEnabled() bool { return boolOrDefault(t.Cloudflare, false) }

// HostConfig defines a named remote SSH host alias in config.toml.
type HostConfig struct {
	SSH          string `toml:"ssh,omitempty"`
	ForwardAgent bool   `toml:"forward_agent,omitempty"`
	Runtime      string `toml:"runtime,omitempty"`
}

// WorkspaceAliasConfig defines a named workspace alias in config.toml.
type WorkspaceAliasConfig struct {
	Path          string   `toml:"path"`
	Host          string   `toml:"host,omitempty"`
	Repos         []string `toml:"repos,omitempty"`
	Runtime       string   `toml:"runtime,omitempty"`
	WorkspaceRoot bool     `toml:"workspace_root,omitempty"`
}

type configFile struct {
	Container  ContainerConfig                 `toml:"container"`
	State      StateConfig                     `toml:"state"`
	Tools      ToolsConfig                     `toml:"tools,omitempty"`
	Hosts      map[string]HostConfig           `toml:"hosts,omitempty"`
	Workspaces map[string]WorkspaceAliasConfig `toml:"workspaces,omitempty"`
}

// ProjectConfig holds optional per-project or per-workspace settings from work.toml.
type ProjectConfig struct {
	Container      ProjectContainerConfig `toml:"container"`
	Seed           SeedConfig             `toml:"seed,omitempty"`
	CopyIgnored    []string               `toml:"copy_ignored"`
	Init           []string               `toml:"init"`
	EnvPassthrough []string               `toml:"env_passthrough"`
}

// ProjectContainerConfig holds optional container overrides in work.toml.
type ProjectContainerConfig struct {
	Runtime        string   `toml:"runtime"`
	Image          string   `toml:"image"`
	Containerfile  string   `toml:"containerfile"`
	Shell          string   `toml:"shell"`
	CanonicalRoot  string   `toml:"canonical_root"`
	Home           string   `toml:"home"`
	SSH            *bool    `toml:"ssh"`
	ReadOnlyRoot   *bool    `toml:"read_only_root"`
	CPUs           int      `toml:"cpus"`
	Memory         string   `toml:"memory"`
	CopyIgnored    []string `toml:"copy_ignored"`
	Init           []string `toml:"init"`
	EnvPassthrough []string `toml:"env_passthrough"`
}

func (p ProjectConfig) effectiveCopyIgnored() []string {
	result := make([]string, 0, len(p.CopyIgnored)+len(p.Container.CopyIgnored))
	result = append(result, p.CopyIgnored...)
	result = append(result, p.Container.CopyIgnored...)
	return result
}

func (p ProjectConfig) effectiveInit() []string {
	result := make([]string, 0, len(p.Init)+len(p.Container.Init))
	result = append(result, p.Init...)
	result = append(result, p.Container.Init...)
	return result
}

func (p ProjectConfig) effectiveEnvPassthrough(global []string) []string {
	seen := make(map[string]struct{}, len(global)+len(p.EnvPassthrough)+len(p.Container.EnvPassthrough))
	result := make([]string, 0, len(global)+len(p.EnvPassthrough)+len(p.Container.EnvPassthrough))
	for _, list := range [][]string{global, p.EnvPassthrough, p.Container.EnvPassthrough} {
		for _, raw := range list {
			name := strings.TrimSpace(raw)
			if name == "" {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			result = append(result, name)
		}
	}
	return result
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

// LoadConfig loads and validates a work config file.
func LoadConfig(path string) (*Config, error) {
	expanded, err := resolveConfigPath(path)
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

func loadProjectConfig(root string) (ProjectConfig, bool, error) {
	path := filepath.Clean(filepath.Join(root, "work.toml"))
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ProjectConfig{}, false, nil
	}
	if err != nil {
		return ProjectConfig{}, false, fmt.Errorf("read project config %s: %w", path, err)
	}
	var cfg ProjectConfig
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&cfg); err != nil {
		return ProjectConfig{}, false, fmt.Errorf("parse project config %s: %w", path, err)
	}
	if err := validateRuntimeName(cfg.Container.Runtime, true); err != nil {
		return ProjectConfig{}, false, fmt.Errorf("validate project config %s: %w", path, err)
	}
	if err := validateContainerAbsPath("container.canonical_root", cfg.Container.CanonicalRoot); err != nil {
		return ProjectConfig{}, false, fmt.Errorf("validate project config %s: %w", path, err)
	}
	if err := validateContainerAbsPath("container.home", cfg.Container.Home); err != nil {
		return ProjectConfig{}, false, fmt.Errorf("validate project config %s: %w", path, err)
	}
	if cfg.Container.CPUs < 0 {
		return ProjectConfig{}, false, fmt.Errorf("validate project config %s: container.cpus must be >= 0", path)
	}
	return cfg, true, nil
}

func resolveConfigPath(path string) (string, error) {
	if path == "" {
		path = os.Getenv(configEnv)
	}
	if path == "" {
		defaultPath, err := DefaultConfigPath()
		if err != nil {
			return "", err
		}
		path = defaultPath
	}
	return expandPath(path)
}

func emptyConfig(path string) *Config {
	return &Config{Path: path, Dir: filepath.Dir(path)}
}

func (c *Config) load(data []byte) error {
	var file configFile
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&file); err != nil {
		return err
	}
	c.Container = file.Container
	c.State = file.State
	c.Tools = file.Tools
	c.Hosts = file.Hosts
	c.Workspaces = file.Workspaces
	return nil
}

func (c *Config) validate() error {
	if err := validateRuntimeName(c.Container.Runtime, true); err != nil {
		return err
	}
	if strings.TrimSpace(c.Container.BaseImage) == "" {
		return errors.New("container.base_image is required")
	}
	if strings.TrimSpace(c.Container.Shell) == "" {
		return errors.New("container.shell is required")
	}
	if err := validateContainerAbsPath("container.canonical_root", c.Container.CanonicalRoot); err != nil {
		return err
	}
	if err := validateContainerAbsPath("container.home", c.Container.Home); err != nil {
		return err
	}
	if c.Container.CPUs < 0 {
		return errors.New("container.cpus must be >= 0")
	}
	if strings.TrimSpace(c.Container.MiseConfig) != "" {
		if _, err := expandPath(c.Container.MiseConfig); err != nil {
			return fmt.Errorf("container.mise_config: %w", err)
		}
	}
	if strings.TrimSpace(c.State.Root) == "" {
		return errors.New("state.root is required")
	}
	if _, err := expandPath(c.State.Root); err != nil {
		return fmt.Errorf("state.root: %w", err)
	}
	if strings.TrimSpace(c.State.CacheRoot) != "" {
		if _, err := expandPath(c.State.CacheRoot); err != nil {
			return fmt.Errorf("state.cache_root: %w", err)
		}
	}
	for alias, hostCfg := range c.Hosts {
		if strings.TrimSpace(alias) == "" {
			return errors.New("hosts alias name must not be empty")
		}
		target := strings.TrimSpace(hostCfg.SSH)
		if target == "" {
			target = alias
		}
		if _, err := validateRemoteHost(target); err != nil {
			return fmt.Errorf("hosts.%s: %w", alias, err)
		}
		if err := validateRuntimeName(hostCfg.Runtime, true); err != nil {
			return fmt.Errorf("hosts.%s: %w", alias, err)
		}
	}
	for alias, wsCfg := range c.Workspaces {
		if strings.TrimSpace(alias) == "" {
			return errors.New("workspaces alias name must not be empty")
		}
		if strings.TrimSpace(wsCfg.Path) == "" {
			return fmt.Errorf("workspaces.%s.path is required", alias)
		}
		if err := validateRuntimeName(wsCfg.Runtime, true); err != nil {
			return fmt.Errorf("workspaces.%s: %w", alias, err)
		}
	}
	return nil
}

// ResolveHostAlias resolves a configured host alias to its SSH target, ForwardAgent, and default runtime.
func (c *Config) ResolveHostAlias(host string) (sshTarget string, forwardAgent bool, defaultRuntime string) {
	trimmed := strings.TrimSpace(host)
	if c == nil || trimmed == "" {
		return trimmed, false, ""
	}
	if hc, ok := c.Hosts[trimmed]; ok {
		target := strings.TrimSpace(hc.SSH)
		if target == "" {
			target = trimmed
		}
		return target, hc.ForwardAgent, strings.TrimSpace(hc.Runtime)
	}
	return trimmed, false, ""
}

// ResolveWorkspaceAlias looks up a named workspace alias in config.toml.
func (c *Config) ResolveWorkspaceAlias(alias string) (WorkspaceAliasConfig, bool) {
	if c == nil || len(c.Workspaces) == 0 {
		return WorkspaceAliasConfig{}, false
	}
	ws, ok := c.Workspaces[strings.TrimSpace(alias)]
	return ws, ok
}

// CacheRootPath returns the expanded optional cache root path, or "" if unset.
func (c *Config) CacheRootPath() (string, error) {
	if strings.TrimSpace(c.State.CacheRoot) == "" {
		return "", nil
	}
	return expandPath(strings.TrimSpace(c.State.CacheRoot))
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

func validateContainerAbsPath(field string, value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return fmt.Errorf("%s must not contain NUL", field)
	}
	if !strings.HasPrefix(trimmed, "/") {
		return fmt.Errorf("%s must be an absolute path starting with /", field)
	}
	return nil
}

// StateRootPath returns the expanded state root path.
func (c *Config) StateRootPath() (string, error) {
	return expandPath(c.State.Root)
}

func expandPath(path string) (string, error) {
	if strings.ContainsRune(path, '\x00') {
		return "", errors.New("path must not contain NUL")
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand %q: %w", path, err)
		}
		if path == "~" {
			return home, nil
		}
		return filepath.Join(home, path[2:]), nil
	}
	return path, nil
}
