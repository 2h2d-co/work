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
// Linux-container-safe config.toml by filtering macOS-only tools, user-excluded tools,
// platform-incompatible http tools, and host-specific postinstall hooks.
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

	// Sanitize [settings] for container image baking.
	if settings, ok := doc["settings"].(map[string]any); ok {
		settings["lockfile"] = true
		settings["locked"] = false
		settings["lockfile_platforms"] = []string{targetLinuxPlatform}
		if selfUpdate, ok := settings["self_update"].(map[string]any); ok {
			selfUpdate["auto"] = false
		}
		if aqua, ok := settings["aqua"].(map[string]any); ok {
			aqua["baked_registry"] = true
		}
	}

	// Strip excluded aliases from [tool_alias].
	if aliases, ok := doc["tool_alias"].(map[string]any); ok {
		for name := range aliases {
			if _, excluded := excludes[name]; excluded {
				delete(aliases, name)
			}
		}
	}

	// Sanitize [tools].
	if tools, ok := doc["tools"].(map[string]any); ok {
		for name, val := range tools {
			if _, excluded := excludes[name]; excluded {
				delete(tools, name)
				continue
			}
			sanitizedVal, keep := sanitizeMiseToolEntry(val, targetLinuxPlatform)
			if !keep {
				delete(tools, name)
				continue
			}
			tools[name] = sanitizedVal
		}
	}

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(doc); err != nil {
		return nil, fmt.Errorf("encode sanitized mise config: %w", err)
	}
	return buf.Bytes(), nil
}

func sanitizeMiseToolEntry(val any, targetLinuxPlatform string) (any, bool) {
	switch typed := val.(type) {
	case map[string]any:
		// Drop http tools that declare a platforms map without targetLinuxPlatform.
		if platforms, ok := typed["platforms"].(map[string]any); ok {
			if _, hasPlatform := platforms[targetLinuxPlatform]; !hasPlatform {
				return nil, false
			}
		}
		delete(typed, "postinstall")
		return typed, true
	case []any:
		filtered := make([]any, 0, len(typed))
		for _, elem := range typed {
			if m, ok := elem.(map[string]any); ok {
				delete(m, "postinstall")
				filtered = append(filtered, m)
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

	// Copy sibling mise.lock and locks/ sidecar directory when present so Mise uses
	// verified URLs, checksums, and pipx/npm lock sidecars during image build.
	configDir := filepath.Dir(expanded)
	siblingLock := filepath.Join(configDir, "mise.lock")
	if info, statErr := os.Stat(siblingLock); statErr == nil && info.Mode().IsRegular() {
		if copyErr := copyFile(siblingLock, filepath.Join(miseContextDir, "mise.lock"), 0o600); copyErr != nil {
			return fmt.Errorf("copy mise.lock: %w", copyErr)
		}
	}
	siblingLocksDir := filepath.Join(configDir, "locks")
	if info, statErr := os.Stat(siblingLocksDir); statErr == nil && info.IsDir() {
		if copyErr := copyDirExcluding(siblingLocksDir, filepath.Join(miseContextDir, "locks"), nil); copyErr != nil {
			return fmt.Errorf("copy mise locks directory: %w", copyErr)
		}
	}
	return nil
}
