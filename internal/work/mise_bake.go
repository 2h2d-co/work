package work

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// defaultLinuxMiseExcludes lists known macOS-only tools that cannot install in Linux containers.
var defaultLinuxMiseExcludes = map[string]struct{}{
	"age-plugin-se":              {},
	"github:remko/age-plugin-se": {},
	"github:2h2d-co/cage":        {},
}

func targetLinuxPlatformForArch(goarch string) string {
	switch goarch {
	case "arm64":
		return "linux-arm64"
	default:
		return "linux-x64"
	}
}

// sanitizeMiseConfigForContainer converts a host global mise config.toml into a
// Linux-container-safe config.toml by strictly allowlisting only [settings],
// [tool_alias], and [tools], dropping [env], env_file, [hooks], [tasks], and
// any excluded or non-Linux-platform tool entries.
func sanitizeMiseConfigForContainer(raw []byte, extraExcludes []string, targetLinuxPlatform string) ([]byte, error) {
	if strings.TrimSpace(string(raw)) == "" {
		return nil, nil
	}

	var doc map[string]any
	if err := toml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse mise config: %w", err)
	}

	excludes := make(map[string]struct{}, len(defaultLinuxMiseExcludes)+len(extraExcludes))
	for k := range defaultLinuxMiseExcludes {
		excludes[k] = struct{}{}
	}
	for _, rawName := range extraExcludes {
		for _, part := range strings.Split(rawName, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed != "" {
				excludes[trimmed] = struct{}{}
			}
		}
	}

	out := make(map[string]any, 3)

	// Always emit [settings] with container-safe lockfile defaults.
	settings := make(map[string]any)
	if existing, ok := doc["settings"].(map[string]any); ok {
		for k, v := range existing {
			settings[k] = v
		}
	}
	settings["lockfile"] = true
	settings["locked"] = false
	settings["lockfile_platforms"] = []string{targetLinuxPlatform}
	if selfUpdate, ok := settings["self_update"].(map[string]any); ok {
		selfUpdate["auto"] = false
	}
	if aqua, ok := settings["aqua"].(map[string]any); ok {
		aqua["baked_registry"] = true
	}
	out["settings"] = settings

	// Allowlist [tool_alias], filtering excluded alias names and excluded targets.
	if rawAliases, ok := doc["tool_alias"].(map[string]any); ok {
		aliases := make(map[string]any, len(rawAliases))
		for name, target := range rawAliases {
			if _, excluded := excludes[name]; excluded {
				continue
			}
			if targetStr, isStr := target.(string); isStr {
				if _, excluded := excludes[strings.TrimSpace(targetStr)]; excluded {
					continue
				}
			}
			aliases[name] = target
		}
		if len(aliases) > 0 {
			out["tool_alias"] = aliases
		}
	}

	// Allowlist [tools], filtering excluded names, incompatible platforms, and postinstall hooks.
	if rawTools, ok := doc["tools"].(map[string]any); ok {
		tools := make(map[string]any, len(rawTools))
		for name, val := range rawTools {
			if _, excluded := excludes[name]; excluded {
				continue
			}
			sanitizedVal, keep := sanitizeMiseToolEntry(val, targetLinuxPlatform)
			if !keep {
				continue
			}
			tools[name] = sanitizedVal
		}
		if len(tools) > 0 {
			out["tools"] = tools
		}
	}

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(out); err != nil {
		return nil, fmt.Errorf("encode sanitized mise config: %w", err)
	}
	return buf.Bytes(), nil
}

func sanitizeMiseToolMap(m map[string]any, targetLinuxPlatform string) (map[string]any, bool) {
	if platforms, ok := m["platforms"].(map[string]any); ok {
		if _, hasPlatform := platforms[targetLinuxPlatform]; !hasPlatform {
			return nil, false
		}
	}
	cleaned := make(map[string]any, len(m))
	for k, v := range m {
		if k == "postinstall" {
			continue
		}
		cleaned[k] = v
	}
	return cleaned, true
}

func sanitizeMiseToolEntry(val any, targetLinuxPlatform string) (any, bool) {
	switch typed := val.(type) {
	case map[string]any:
		return sanitizeMiseToolMap(typed, targetLinuxPlatform)
	case []any:
		filtered := make([]any, 0, len(typed))
		for _, elem := range typed {
			if m, ok := elem.(map[string]any); ok {
				cleaned, keep := sanitizeMiseToolMap(m, targetLinuxPlatform)
				if !keep {
					continue
				}
				filtered = append(filtered, cleaned)
			} else {
				filtered = append(filtered, elem)
			}
		}
		if len(filtered) == 0 {
			return nil, false
		}
		return filtered, true
	default:
		return val, true
	}
}

func stageMiseBuildContext(contextDir string, miseConfigPath string, extraExcludes []string) error {
	miseContextDir := filepath.Join(contextDir, "mise-context")
	if err := os.MkdirAll(miseContextDir, 0o750); err != nil {
		return fmt.Errorf("create mise build context: %w", err)
	}
	destConfig := filepath.Join(miseContextDir, "config.toml")

	if strings.TrimSpace(miseConfigPath) == "" {
		return os.WriteFile(destConfig, nil, 0o600)
	}

	expanded, err := expandPath(strings.TrimSpace(miseConfigPath))
	if err != nil {
		return fmt.Errorf("resolve mise config %q: %w", miseConfigPath, err)
	}
	raw, err := os.ReadFile(filepath.Clean(expanded))
	if err != nil {
		return fmt.Errorf("read mise config %s: %w", expanded, err)
	}
	platform := targetLinuxPlatformForArch(runtime.GOARCH)
	sanitized, err := sanitizeMiseConfigForContainer(raw, extraExcludes, platform)
	if err != nil {
		return fmt.Errorf("sanitize mise config %s: %w", expanded, err)
	}
	if err := os.WriteFile(destConfig, sanitized, 0o600); err != nil {
		return fmt.Errorf("write sanitized mise config: %w", err)
	}

	configDir := filepath.Dir(expanded)
	siblingLock := filepath.Join(configDir, "mise.lock")
	if info, statErr := os.Stat(siblingLock); statErr == nil && info.Mode().IsRegular() {
		if copyErr := copyFile(siblingLock, filepath.Join(miseContextDir, "mise.lock"), 0o600); copyErr != nil {
			return fmt.Errorf("copy mise.lock: %w", copyErr)
		}
	}
	siblingLocksDir := filepath.Join(configDir, "locks")
	if info, statErr := os.Stat(siblingLocksDir); statErr == nil && info.IsDir() {
		if copyErr := copyDirNoSymlinks(siblingLocksDir, filepath.Join(miseContextDir, "locks")); copyErr != nil {
			return fmt.Errorf("copy mise locks directory: %w", copyErr)
		}
	}
	return nil
}
