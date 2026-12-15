package work

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/pelletier/go-toml/v2"
)

const (
	configEnv             = "WORK_CONFIG"
	defaultCanonicalRoot  = "/dev"
	defaultContainerHome  = "/home/work"
	defaultBuiltImage     = "work-base:debian13-mise"
	defaultDepsPruneAfter = "14d"
)

// Config is the global work configuration loaded from config.toml.
type Config struct {
	Path       string
	Dir        string
	Exists     bool
	Container  ContainerConfig
	Deps       DepsConfig
	Ports      PortsConfig
	State      StateConfig
	Tools      ToolsConfig
	Trust      TrustConfig
	Profiles   map[string]ProfileConfig
	Hosts      map[string]HostConfig
	Workspaces map[string]WorkspaceAliasConfig
}

// DepsConfig controls host-side copy-on-write dependency caching and retention.
type DepsConfig struct {
	Auto       *bool  `toml:"auto,omitempty"`
	PruneAfter string `toml:"prune_after,omitempty"`
}

// PortsConfig controls container port publishing and optional Pitchfork proxy integration.
type PortsConfig struct {
	PitchforkProxy *bool  `toml:"pitchfork_proxy,omitempty"`
	PitchforkTLD   string `toml:"pitchfork_tld,omitempty"`
}

// PitchforkProxyEnabled reports whether Pitchfork reverse-proxy registration is enabled (default false).
func (p PortsConfig) PitchforkProxyEnabled() bool {
	return boolOrDefault(p.PitchforkProxy, false)
}

// EffectivePitchforkTLD returns the configured Pitchfork proxy TLD or "localhost".
func (p PortsConfig) EffectivePitchforkTLD() string {
	trimmed := strings.TrimSpace(strings.TrimPrefix(p.PitchforkTLD, "."))
	if trimmed == "" {
		return defaultPitchforkTLD
	}
	return trimmed
}

// AutoEnabled reports whether copy-on-write dependency caching is enabled.
func (d DepsConfig) AutoEnabled(legacyContainerAutoSeed *bool) bool {
	if d.Auto != nil {
		return *d.Auto
	}
	if legacyContainerAutoSeed != nil {
		return *legacyContainerAutoSeed
	}
	return true
}

// EffectivePruneAfter returns the parsed dependency cache TTL duration (default 14d).
func (d DepsConfig) EffectivePruneAfter() (time.Duration, error) {
	raw := strings.TrimSpace(d.PruneAfter)
	if raw == "" {
		raw = defaultDepsPruneAfter
	}
	return parseHumanDuration(raw)
}

// DepsAutoEnabled reports whether copy-on-write dependency caching is enabled globally.
func (c *Config) DepsAutoEnabled() bool {
	if c == nil {
		return true
	}
	return c.Deps.AutoEnabled(c.Container.AutoSeed)
}

// ContainerConfig contains defaults used when a project does not override them.
type ContainerConfig struct {
	Runtime        string   `toml:"runtime,omitempty"`
	Isolation      string   `toml:"isolation,omitempty"`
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

// EffectiveIsolation returns the configured Git isolation mode or "worktree".
func (c ContainerConfig) EffectiveIsolation() string {
	if strings.TrimSpace(c.Isolation) == "" {
		return isolationWorktree
	}
	return strings.TrimSpace(c.Isolation)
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
	Deps       DepsConfig                      `toml:"deps,omitempty"`
	Ports      PortsConfig                     `toml:"ports,omitempty"`
	State      StateConfig                     `toml:"state"`
	Tools      ToolsConfig                     `toml:"tools,omitempty"`
	Trust      TrustConfig                     `toml:"trust,omitempty"`
	Profiles   map[string]ProfileConfig        `toml:"profiles,omitempty"`
	Hosts      map[string]HostConfig           `toml:"hosts,omitempty"`
	Workspaces map[string]WorkspaceAliasConfig `toml:"workspaces,omitempty"`
}

// ProjectConfig holds optional per-project or per-workspace settings from work.toml.
type ProjectConfig struct {
	Container      ProjectContainerConfig `toml:"container"`
	Deps           ProjectDepsConfig      `toml:"deps,omitempty"`
	Hooks          ProjectHooksConfig     `toml:"hooks,omitempty"`
	Ports          []any                  `toml:"ports,omitempty"`
	CopyIgnored    []string               `toml:"copy_ignored"`
	Init           []string               `toml:"init"`
	EnvPassthrough []string               `toml:"env_passthrough"`
}

// ProjectHooksConfig defines lifecycle shell hooks executed inside the session container.
type ProjectHooksConfig struct {
	OnCreate []string `toml:"on_create,omitempty"`
	OnAttach []string `toml:"on_attach,omitempty"`
	OnStart  []string `toml:"on_start,omitempty"`
}

// ProjectDepsConfig defines optional per-repository dependency caching settings in work.toml.
type ProjectDepsConfig struct {
	Enabled *bool                       `toml:"enabled,omitempty"`
	Auto    map[string]DepManagerConfig `toml:"auto,omitempty"`
	Targets map[string]DepTargetConfig  `toml:"targets,omitempty"`
}

// DepManagerConfig overrides an auto-detected root dependency manager (pnpm, npm, or uv).
type DepManagerConfig struct {
	Enabled  *bool    `toml:"enabled,omitempty"`
	Lockfile string   `toml:"lockfile,omitempty"`
	Command  string   `toml:"command,omitempty"`
	Paths    []string `toml:"paths,omitempty"`
}

// DepTargetConfig defines a named subproject or custom dependency caching target.
type DepTargetConfig struct {
	Dir      string   `toml:"dir,omitempty"`
	Enabled  *bool    `toml:"enabled,omitempty"`
	Lockfile string   `toml:"lockfile,omitempty"`
	Command  string   `toml:"command,omitempty"`
	Paths    []string `toml:"paths,omitempty"`
}

// ProjectContainerConfig holds optional container overrides in work.toml.
type ProjectContainerConfig struct {
	Runtime        string   `toml:"runtime"`
	Isolation      string   `toml:"isolation"`
	Image          string   `toml:"image"`
	Containerfile  string   `toml:"containerfile"`
	Shell          string   `toml:"shell"`
	CanonicalRoot  string   `toml:"canonical_root"`
	Home           string   `toml:"home"`
	SSH            *bool    `toml:"ssh"`
	ReadOnlyRoot   *bool    `toml:"read_only_root"`
	CPUs           int      `toml:"cpus"`
	Memory         string   `toml:"memory"`
	Ports          []any    `toml:"ports,omitempty"`
	CopyIgnored    []string `toml:"copy_ignored"`
	Init           []string `toml:"init"`
	EnvPassthrough []string `toml:"env_passthrough"`
}

func (p ProjectConfig) effectivePorts() ([]portSpec, error) {
	top, err := parseConfigPortSpecs("ports", p.Ports)
	if err != nil {
		return nil, err
	}
	nested, err := parseConfigPortSpecs("container.ports", p.Container.Ports)
	if err != nil {
		return nil, err
	}
	return mergePortSpecs(top, nested), nil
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

// effectiveEnvPassthrough returns host env variable names allowed to enter the
// container, plus any variable names requested by work.toml that were blocked
// because they are not allowlisted in global config.toml container.env_passthrough.
func (p ProjectConfig) effectiveEnvPassthrough(global []string) (allowed []string, blocked []string) {
	allowedSet := make(map[string]struct{}, len(global))
	allowed = make([]string, 0, len(global))
	for _, raw := range global {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, dup := allowedSet[name]; dup {
			continue
		}
		allowedSet[name] = struct{}{}
		allowed = append(allowed, name)
	}

	blockedSeen := make(map[string]struct{})
	for _, list := range [][]string{p.EnvPassthrough, p.Container.EnvPassthrough} {
		for _, raw := range list {
			name := strings.TrimSpace(raw)
			if name == "" {
				continue
			}
			if _, ok := allowedSet[name]; ok {
				continue
			}
			if _, dup := blockedSeen[name]; dup {
				continue
			}
			blockedSeen[name] = struct{}{}
			blocked = append(blocked, name)
		}
	}
	return allowed, blocked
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
	cfg, _, found, err := loadProjectConfigWithRaw(root)
	return cfg, found, err
}

func loadProjectConfigWithRaw(root string) (ProjectConfig, []byte, bool, error) {
	path := filepath.Clean(filepath.Join(root, "work.toml"))
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ProjectConfig{}, nil, false, nil
	}
	if err != nil {
		return ProjectConfig{}, nil, false, fmt.Errorf("read project config %s: %w", path, err)
	}
	cfg, err := parseProjectConfigBytes(root, path, data)
	if err != nil {
		return ProjectConfig{}, nil, false, err
	}
	return cfg, data, true, nil
}

// loadProjectConfigWithRawInWorktree safely reads work.toml directly from a
// session worktree using an FD-pinned *os.Root and O_NOFOLLOW regular-file read
// so untrusted refs or symlink attacks in a worktree can never escape or inherit
// the host branch's work.toml.
func loadProjectConfigWithRawInWorktree(worktreePath string, fallbackRoot string) (ProjectConfig, []byte, bool, error) {
	trimmedWT := strings.TrimSpace(worktreePath)
	if trimmedWT == "" {
		if strings.TrimSpace(fallbackRoot) == "" {
			return ProjectConfig{}, nil, false, nil
		}
		return loadProjectConfigWithRaw(fallbackRoot)
	}
	wtRoot, err := openRealDirRoot(trimmedWT, "repository worktree")
	if err != nil {
		return ProjectConfig{}, nil, false, err
	}
	defer func() { _ = wtRoot.Close() }()

	data, err := readRegularFileInRoot(wtRoot, "work.toml")
	if errors.Is(err, os.ErrNotExist) {
		return ProjectConfig{}, nil, false, nil
	}
	if errors.Is(err, syscall.ELOOP) {
		return ProjectConfig{}, nil, false, fmt.Errorf("refuse symlinked project config %s", filepath.Join(trimmedWT, "work.toml"))
	}
	if err != nil {
		return ProjectConfig{}, nil, false, fmt.Errorf("read project config %s: %w", filepath.Join(trimmedWT, "work.toml"), err)
	}
	cfg, err := parseProjectConfigBytes(trimmedWT, filepath.Join(trimmedWT, "work.toml"), data)
	if err != nil {
		return ProjectConfig{}, nil, false, err
	}
	return cfg, data, true, nil
}

// loadAttachedRepoProjectConfigWithRaw loads work.toml from repo.WorktreePath
// (via *os.Root + O_NOFOLLOW) so checked-out --base refs never inherit main's
// work.toml. Only when work.toml is absent from the worktree AND the worktree
// was not created from a different --base commit AND work.toml is untracked at
// source HEAD does it fall back to an untracked local work.toml in repo.SourcePath.
func loadAttachedRepoProjectConfigWithRaw(ctx context.Context, repo attachedRepo) (ProjectConfig, []byte, bool, error) {
	if strings.TrimSpace(repo.WorktreePath) != "" {
		cfg, raw, found, err := loadProjectConfigWithRawInWorktree(repo.WorktreePath, "")
		if err != nil || found {
			return cfg, raw, found, err
		}
	}
	sourceRoot := strings.TrimSpace(repo.SourcePath)
	if sourceRoot == "" {
		return ProjectConfig{}, nil, false, nil
	}
	if headSHA, headErr := gitResolveCommit(ctx, sourceRoot, "HEAD"); headErr == nil {
		if baseCommit := strings.TrimSpace(repo.BaseCommit); baseCommit != "" && baseCommit != headSHA {
			return ProjectConfig{}, nil, false, nil
		}
		if (gitRefDepFileSource{ctx: ctx, repoRoot: sourceRoot, commit: headSHA}).hasRegularFile("work.toml") {
			return ProjectConfig{}, nil, false, nil
		}
	}
	return loadProjectConfigWithRaw(sourceRoot)
}

func loadProjectConfigFromGitRefWithRaw(ctx context.Context, repoRoot string, baseRef string) (ProjectConfig, []byte, bool, error) {
	trimmedRef := strings.TrimSpace(baseRef)
	commit, err := gitResolveCommit(ctx, repoRoot, trimmedRef)
	if err != nil {
		return ProjectConfig{}, nil, false, wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	gitSrc := gitRefDepFileSource{ctx: ctx, repoRoot: repoRoot, commit: commit}
	raw, found, err := gitSrc.readRegularFile("work.toml")
	if err != nil {
		return ProjectConfig{}, nil, false, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	if !found {
		return ProjectConfig{}, nil, false, nil
	}
	cfg, err := parseProjectConfigBytes(repoRoot, trimmedRef+":work.toml", raw)
	if err != nil {
		return ProjectConfig{}, nil, false, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	return cfg, raw, true, nil
}

func loadProjectConfigForTargetWithRaw(ctx context.Context, target workspaceTarget, baseRef string) (ProjectConfig, []byte, bool, error) {
	if target.Mode == workspaceModeWorktree && strings.TrimSpace(baseRef) != "" {
		return loadProjectConfigFromGitRefWithRaw(ctx, target.SourcePath, baseRef)
	}
	cfg, raw, found, err := loadProjectConfigWithRaw(target.SourcePath)
	if err != nil {
		return ProjectConfig{}, nil, false, wrapCLIError(ExitUsage, ErrCodeConfigError, err)
	}
	return cfg, raw, found, nil
}

func parseProjectConfigBytes(root string, label string, data []byte) (ProjectConfig, error) {
	var cfg ProjectConfig
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&cfg); err != nil {
		return ProjectConfig{}, fmt.Errorf("parse project config %s: %w", label, err)
	}
	if err := validateRuntimeName(cfg.Container.Runtime, true); err != nil {
		return ProjectConfig{}, fmt.Errorf("validate project config %s: %w", label, err)
	}
	if err := validateIsolationMode("container.isolation", cfg.Container.Isolation, true); err != nil {
		return ProjectConfig{}, fmt.Errorf("validate project config %s: %w", label, err)
	}
	if err := validateContainerShell("container.shell", cfg.Container.Shell, true); err != nil {
		return ProjectConfig{}, fmt.Errorf("validate project config %s: %w", label, err)
	}
	if err := validateContainerAbsPath("container.canonical_root", cfg.Container.CanonicalRoot); err != nil {
		return ProjectConfig{}, fmt.Errorf("validate project config %s: %w", label, err)
	}
	if err := validateContainerHomePath("container.home", cfg.Container.Home); err != nil {
		return ProjectConfig{}, fmt.Errorf("validate project config %s: %w", label, err)
	}
	if strings.TrimSpace(cfg.Container.CanonicalRoot) != "" && strings.TrimSpace(cfg.Container.Home) != "" {
		if err := validateContainerPathSeparation("container.canonical_root", cfg.Container.CanonicalRoot, "container.home", cfg.Container.Home); err != nil {
			return ProjectConfig{}, fmt.Errorf("validate project config %s: %w", label, err)
		}
	}
	if cfg.Container.CPUs < 0 {
		return ProjectConfig{}, fmt.Errorf("validate project config %s: container.cpus must be >= 0", label)
	}
	if strings.TrimSpace(cfg.Container.Containerfile) != "" {
		if _, err := validatePathInsideRoot(root, cfg.Container.Containerfile, "container.containerfile"); err != nil {
			return ProjectConfig{}, fmt.Errorf("validate project config %s: %w", label, err)
		}
	}
	if err := validateProjectDepsConfig(root, cfg.Deps); err != nil {
		return ProjectConfig{}, fmt.Errorf("validate project config %s: %w", label, err)
	}
	if _, err := cfg.effectivePorts(); err != nil {
		return ProjectConfig{}, fmt.Errorf("validate project config %s: %w", label, err)
	}
	return cfg, nil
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
	c.Deps = file.Deps
	c.Ports = file.Ports
	c.State = file.State
	c.Tools = file.Tools
	c.Trust = file.Trust
	c.Profiles = file.Profiles
	c.Hosts = file.Hosts
	c.Workspaces = file.Workspaces
	return nil
}

func (c *Config) validate() error {
	if err := validateRuntimeName(c.Container.Runtime, true); err != nil {
		return err
	}
	if err := validateIsolationMode("container.isolation", c.Container.Isolation, true); err != nil {
		return err
	}
	if strings.TrimSpace(c.Container.BaseImage) == "" {
		return errors.New("container.base_image is required")
	}
	if err := validateContainerShell("container.shell", c.Container.Shell, false); err != nil {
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
	if strings.TrimSpace(c.Deps.PruneAfter) != "" {
		if _, err := parseHumanDuration(c.Deps.PruneAfter); err != nil {
			return fmt.Errorf("deps.prune_after: %w", err)
		}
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
	for _, rawPath := range c.Trust.Paths {
		if strings.TrimSpace(rawPath) == "" {
			continue
		}
		if _, err := expandPath(strings.TrimSpace(rawPath)); err != nil {
			return fmt.Errorf("trust.paths: %w", err)
		}
	}
	if err := validateProfiles(c.Profiles); err != nil {
		return err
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

var reservedContainerRoots = []string{
	"/bin",
	"/sbin",
	"/usr",
	"/lib",
	"/lib64",
	"/etc",
	"/proc",
	"/sys",
	"/run",
	"/var",
	"/tmp",
	"/mise",
	"/cache",
	"/root",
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

func validateContainerShell(field string, value string, allowEmpty bool) error {
	if value == "" {
		if allowEmpty {
			return nil
		}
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

// parseHumanDuration parses Go durations plus day ("d") and week ("w") units
// such as "14d", "72h", "30m", or "1d12h".
func parseHumanDuration(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errors.New("duration must not be empty")
	}
	if strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "+") {
		return 0, fmt.Errorf("duration %q must be positive", raw)
	}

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
		total += time.Duration(val) * mult
		s = s[j:]
	}
	if total <= 0 {
		return 0, fmt.Errorf("duration %q must be greater than zero", raw)
	}
	return total, nil
}

func validateProjectDepsConfig(root string, deps ProjectDepsConfig) error {
	for mgr, cfg := range deps.Auto {
		switch mgr {
		case "pnpm", "npm", "uv":
		default:
			return fmt.Errorf("deps.auto.%s is not supported; allowed keys are pnpm, npm, uv", mgr)
		}
		if strings.TrimSpace(cfg.Lockfile) != "" {
			if err := validateRelativePathField("deps.auto."+mgr+".lockfile", cfg.Lockfile); err != nil {
				return err
			}
		}
		for _, p := range cfg.Paths {
			if err := validateRelativePathField("deps.auto."+mgr+".paths", p); err != nil {
				return err
			}
		}
	}

	for name, target := range deps.Targets {
		if err := validateDepTargetName(name); err != nil {
			return fmt.Errorf("deps.targets.%s: %w", name, err)
		}
		if trimmedDir := strings.TrimSpace(target.Dir); trimmedDir != "" && trimmedDir != "." {
			if hasGitPathSegment(trimmedDir) {
				return fmt.Errorf("deps.targets.%s.dir %q must not reference .git", name, target.Dir)
			}
			if _, err := validatePathInsideRoot(root, trimmedDir, "deps.targets."+name+".dir"); err != nil {
				return err
			}
		}
		if strings.TrimSpace(target.Lockfile) != "" {
			if err := validateRelativePathField("deps.targets."+name+".lockfile", target.Lockfile); err != nil {
				return err
			}
		}
		for _, p := range target.Paths {
			if err := validateRelativePathField("deps.targets."+name+".paths", p); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateDepTargetName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || trimmed != name || trimmed == "." || trimmed == ".." {
		return fmt.Errorf("invalid target name %q", name)
	}
	for _, r := range trimmed {
		valid := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.'
		if !valid {
			return fmt.Errorf("invalid character %q in target name %q", r, name)
		}
	}
	return nil
}

func hasGitPathSegment(relPath string) bool {
	cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(relPath))))
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".git" {
			return true
		}
	}
	return false
}

func validateRelativePathField(field string, value string) error {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return fmt.Errorf("%s must not be empty", field)
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return fmt.Errorf("%s must not contain NUL", field)
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		return fmt.Errorf("%s %q must be a relative path", field, value)
	}
	cleaned := filepath.Clean(filepath.FromSlash(trimmed))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%s %q must stay within the target directory", field, value)
	}
	if hasGitPathSegment(cleaned) {
		return fmt.Errorf("%s %q must not reference .git", field, value)
	}
	return nil
}

// validatePathInsideRoot verifies that relPath is a relative path that resolves
// strictly inside root (rejecting absolute paths, `..` traversal, and symlink
// escapes outside root).
func validatePathInsideRoot(root string, relPath string, field string) (string, error) {
	trimmed := strings.TrimSpace(relPath)
	if trimmed == "" {
		return "", fmt.Errorf("%s must not be empty", field)
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "", fmt.Errorf("%s must not contain NUL", field)
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		return "", fmt.Errorf("%s %q must be relative to the project root", field, relPath)
	}
	cleanedRel := filepath.Clean(filepath.FromSlash(trimmed))
	if cleanedRel == "." || cleanedRel == ".." || strings.HasPrefix(cleanedRel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s %q must not escape the project root", field, relPath)
	}

	realRoot, err := evalSymlinksOrAbs(root)
	if err != nil {
		return "", fmt.Errorf("resolve project root %s: %w", root, err)
	}
	joined := filepath.Join(realRoot, cleanedRel)

	// Walk up to the nearest existing ancestor to catch symlink escapes even if
	// the final leaf does not exist yet.
	probe := joined
	for {
		if _, statErr := os.Lstat(probe); statErr == nil {
			realProbe, evalErr := filepath.EvalSymlinks(probe)
			if evalErr != nil {
				return "", fmt.Errorf("resolve %s %q: %w", field, relPath, evalErr)
			}
			rel, relErr := filepath.Rel(realRoot, realProbe)
			if relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || (probe == joined && rel == ".") {
				return "", fmt.Errorf("%s %q resolves outside the project root", field, relPath)
			}
			break
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			break
		}
		probe = parent
	}
	return joined, nil
}
