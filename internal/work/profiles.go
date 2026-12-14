package work

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

const (
	profileTrusted    = "trusted"
	profileRestricted = "restricted"
	profileReview     = "review"

	networkDefault = "default"
	networkNone    = "none"
)

var validProfileToolNames = []string{
	"pi",
	"agy",
	"codex",
	"claude",
	"gh",
	"azure",
	"cloudflare",
}

var codingAgentToolNames = []string{
	"pi",
	"agy",
	"codex",
	"claude",
}

// ProfileConfig defines a user-configurable permission profile under
// [profiles.<name>] in global config.toml. Profiles are never allowed in repo work.toml.
type ProfileConfig struct {
	Extends           string   `toml:"extends,omitempty"`
	SSH               *bool    `toml:"ssh,omitempty"`
	Network           string   `toml:"network,omitempty"`
	Isolation         string   `toml:"isolation,omitempty"`
	ReadOnlyRoot      *bool    `toml:"read_only_root,omitempty"`
	ReadOnlyWorkspace *bool    `toml:"read_only_workspace,omitempty"`
	Tools             []string `toml:"tools,omitempty"`
	EnvPassthrough    []string `toml:"env_passthrough,omitempty"`
	PidsLimit         int      `toml:"pids_limit,omitempty"`
}

type resolvedProfile struct {
	Name                  string
	SSH                   bool
	SSHExplicit           bool
	Network               string
	Isolation             string
	ReadOnlyRoot          *bool
	ReadOnlyWorkspace     bool
	IsolateHostAgentState bool
	Tools                 ToolsConfig
	ToolsAllowlist        []string
	ToolsExplicit         bool
	EnvPassthrough        []string
	PidsLimit             int
}

func profileIsolatesHostAgentState(profile resolvedProfile) bool {
	return profile.IsolateHostAgentState ||
		profile.ReadOnlyWorkspace ||
		profile.Name == profileRestricted ||
		profile.Name == profileReview
}

func builtinProfileBase(name string) (resolvedProfile, bool) {
	switch name {
	case profileTrusted:
		return resolvedProfile{
			Name:              profileTrusted,
			SSH:               true,
			SSHExplicit:       false,
			Network:           networkDefault,
			ReadOnlyWorkspace: false,
		}, true
	case profileRestricted:
		return resolvedProfile{
			Name:                  profileRestricted,
			SSH:                   false,
			SSHExplicit:           true,
			Network:               networkDefault,
			Isolation:             isolationPrivate,
			ReadOnlyWorkspace:     false,
			IsolateHostAgentState: true,
			ToolsAllowlist:        slices.Clone(codingAgentToolNames),
			ToolsExplicit:         false,
		}, true
	case profileReview:
		return resolvedProfile{
			Name:                  profileReview,
			SSH:                   false,
			SSHExplicit:           true,
			Network:               networkNone,
			ReadOnlyWorkspace:     true,
			IsolateHostAgentState: true,
			ToolsAllowlist:        slices.Clone(codingAgentToolNames),
			ToolsExplicit:         false,
		}, true
	default:
		return resolvedProfile{}, false
	}
}

func isValidProfileTool(name string) bool {
	return slices.Contains(validProfileToolNames, name)
}

func validateNetworkMode(field string, mode string) error {
	trimmed := strings.TrimSpace(mode)
	if trimmed == "" || trimmed == networkDefault || trimmed == networkNone {
		return nil
	}
	return fmt.Errorf("%s: unsupported network mode %q; expected %q or %q", field, mode, networkDefault, networkNone)
}

func validateProfiles(profiles map[string]ProfileConfig) error {
	if len(profiles) == 0 {
		return nil
	}
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		p := profiles[name]
		if strings.TrimSpace(name) == "" || strings.ContainsAny(name, " \t\r\n") {
			return fmt.Errorf("profiles.%q: profile name must not be empty or contain whitespace", name)
		}
		if err := validateNetworkMode("profiles."+name+".network", p.Network); err != nil {
			return err
		}
		if err := validateIsolationMode("profiles."+name+".isolation", p.Isolation, true); err != nil {
			return err
		}
		if p.PidsLimit < 0 {
			return fmt.Errorf("profiles.%s.pids_limit must be >= 0", name)
		}
		for _, rawTool := range p.Tools {
			tool := strings.TrimSpace(rawTool)
			if !isValidProfileTool(tool) {
				return fmt.Errorf("profiles.%s.tools: unsupported tool %q (allowed: %s)", name, rawTool, strings.Join(validProfileToolNames, ", "))
			}
		}
	}

	probeCfg := &Config{Profiles: profiles}
	for _, name := range names {
		if _, err := resolveProfile(probeCfg, name); err != nil {
			return fmt.Errorf("profiles.%s: %w", name, err)
		}
	}
	return nil
}

func resolveProfile(cfg *Config, requested string) (resolvedProfile, error) {
	name := strings.TrimSpace(requested)
	if name == "" {
		name = profileTrusted
	}
	var userProfiles map[string]ProfileConfig
	var globalTools ToolsConfig
	if cfg != nil {
		userProfiles = cfg.Profiles
		globalTools = cfg.Tools
	}
	visiting := make(map[string]struct{})
	chain := make([]string, 0, 4)
	resolved, err := resolveProfileRecursive(name, userProfiles, visiting, chain)
	if err != nil {
		return resolvedProfile{}, err
	}
	resolved.Name = name
	resolved.Tools = applyProfileTools(globalTools, resolved.ToolsAllowlist, resolved.ToolsExplicit)
	return resolved, nil
}

func resolveProfileRecursive(
	name string,
	userProfiles map[string]ProfileConfig,
	visiting map[string]struct{},
	chain []string,
) (resolvedProfile, error) {
	if _, seen := visiting[name]; seen {
		cycle := append(slices.Clone(chain), name)
		return resolvedProfile{}, fmt.Errorf("extends cycle detected: %s", strings.Join(cycle, " -> "))
	}
	visiting[name] = struct{}{}
	defer delete(visiting, name)
	nextChain := append(chain, name)

	userCfg, hasUser := userProfiles[name]
	builtinCfg, hasBuiltin := builtinProfileBase(name)
	if !hasUser && !hasBuiltin {
		return resolvedProfile{}, fmt.Errorf("unknown profile %q (built-ins: trusted, restricted, review)", name)
	}

	var base resolvedProfile
	switch {
	case hasUser && strings.TrimSpace(userCfg.Extends) != "":
		parentName := strings.TrimSpace(userCfg.Extends)
		parent, err := resolveProfileRecursive(parentName, userProfiles, visiting, nextChain)
		if err != nil {
			return resolvedProfile{}, err
		}
		base = parent
	case hasBuiltin:
		base = builtinCfg
	default:
		base, _ = builtinProfileBase(profileTrusted)
	}

	if hasUser {
		if userCfg.SSH != nil {
			base.SSH = *userCfg.SSH
			base.SSHExplicit = true
		}
		if netMode := strings.TrimSpace(userCfg.Network); netMode != "" {
			if err := validateNetworkMode("network", netMode); err != nil {
				return resolvedProfile{}, err
			}
			base.Network = netMode
		}
		if isoMode := strings.TrimSpace(userCfg.Isolation); isoMode != "" {
			if err := validateIsolationMode("isolation", isoMode, false); err != nil {
				return resolvedProfile{}, err
			}
			base.Isolation = isoMode
		}
		if userCfg.ReadOnlyRoot != nil {
			v := *userCfg.ReadOnlyRoot
			base.ReadOnlyRoot = &v
		}
		if userCfg.ReadOnlyWorkspace != nil {
			base.ReadOnlyWorkspace = *userCfg.ReadOnlyWorkspace
		}
		if userCfg.Tools != nil {
			cleaned := make([]string, 0, len(userCfg.Tools))
			for _, rawTool := range userCfg.Tools {
				tool := strings.TrimSpace(rawTool)
				if !isValidProfileTool(tool) {
					return resolvedProfile{}, fmt.Errorf("unsupported tool %q in profile %q", rawTool, name)
				}
				cleaned = append(cleaned, tool)
			}
			base.ToolsAllowlist = cleaned
			base.ToolsExplicit = true
		}
		if userCfg.EnvPassthrough != nil {
			base.EnvPassthrough = slices.Clone(userCfg.EnvPassthrough)
		}
		if userCfg.PidsLimit < 0 {
			return resolvedProfile{}, errors.New("pids_limit must be >= 0")
		}
		if userCfg.PidsLimit > 0 {
			base.PidsLimit = userCfg.PidsLimit
		}
	}

	if base.Network == "" {
		base.Network = networkDefault
	}
	return base, nil
}

func applyProfileTools(global ToolsConfig, allowlist []string, explicit bool) ToolsConfig {
	if allowlist == nil {
		return global
	}
	allowed := make(map[string]struct{}, len(allowlist))
	for _, name := range allowlist {
		allowed[name] = struct{}{}
	}
	resolveTool := func(name string, globalEnabled bool) *bool {
		_, ok := allowed[name]
		var enabled bool
		if explicit {
			enabled = ok
		} else {
			enabled = ok && globalEnabled
		}
		return &enabled
	}
	return ToolsConfig{
		Pi:         resolveTool("pi", global.PiEnabled()),
		Agy:        resolveTool("agy", global.AgyEnabled()),
		Codex:      resolveTool("codex", global.CodexEnabled()),
		Claude:     resolveTool("claude", global.ClaudeEnabled()),
		GH:         resolveTool("gh", global.GHEnabled()),
		Azure:      resolveTool("azure", global.AzureEnabled()),
		Cloudflare: resolveTool("cloudflare", global.CloudflareEnabled()),
	}
}
