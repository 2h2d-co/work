package work

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	maxSSHPublicKeyBytes  = 64 * 1024
	maxSSHKnownHostsBytes = 4 * 1024 * 1024
)

var (
	localBinMisePat       = regexp.MustCompile(`~/\.local/bin/mise\b`)
	allowedGitConfigFiles = []string{
		"config",
		"ignore",
		"attributes",
		"allowed_signers",
	}
	allowedGitConfigSections = map[string]bool{
		"advice":    true,
		"alias":     true,
		"branch":    true,
		"color":     true,
		"column":    true,
		"commit":    true,
		"core":      true,
		"diff":      true,
		"fetch":     true,
		"format":    true,
		"gpg":       true,
		"init":      true,
		"log":       true,
		"merge":     true,
		"pager":     true,
		"pull":      true,
		"push":      true,
		"rebase":    true,
		"rerere":    true,
		"status":    true,
		"submodule": true,
		"tag":       true,
		"user":      true,
	}
)

func isAllowedSSHPublicKeyType(keyType string) bool {
	switch {
	case keyType == "ssh-ed25519", keyType == "ssh-rsa":
		return true
	case strings.HasPrefix(keyType, "ecdsa-sha2-") && len(keyType) > len("ecdsa-sha2-"):
		return true
	case strings.HasPrefix(keyType, "sk-ssh-ed25519@") && len(keyType) > len("sk-ssh-ed25519@"):
		return true
	case strings.HasPrefix(keyType, "sk-ecdsa-sha2-") && len(keyType) > len("sk-ecdsa-sha2-"):
		return true
	default:
		return false
	}
}

// isValidSSHPublicKey strictly validates that data is a single-line SSH public
// key with an allowlisted key type, a valid base64 key blob, and no PRIVATE KEY
// headers.
func isValidSSHPublicKey(data []byte) bool {
	if len(data) == 0 || len(data) > maxSSHPublicKeyBytes || bytes.IndexByte(data, 0) >= 0 {
		return false
	}
	if bytes.Contains(bytes.ToUpper(data), []byte("PRIVATE KEY")) {
		return false
	}
	line := strings.TrimSuffix(string(data), "\n")
	line = strings.TrimSuffix(line, "\r")
	if line == "" || strings.ContainsAny(line, "\r\n") {
		return false
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return false
	}
	if !isAllowedSSHPublicKeyType(fields[0]) {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil || len(decoded) < 16 {
		return false
	}
	return true
}

type gitConfigOverride struct {
	Key   string
	Value string
}

func parseGitConfigSectionHeader(trimmed string) (string, bool) {
	if !strings.HasPrefix(trimmed, "[") {
		return "", false
	}
	end := strings.IndexByte(trimmed, ']')
	if end <= 1 {
		return "", false
	}
	header := strings.TrimSpace(trimmed[1:end])
	if header == "" {
		return "", false
	}
	section := header
	if idx := strings.IndexAny(header, " \t\""); idx >= 0 {
		section = header[:idx]
	}
	return strings.ToLower(strings.TrimSpace(section)), true
}

// sanitizeGitConfig keeps only allowlisted non-credential git config sections
// (dropping http.*, credential.*, include*, url.*, etc.) and rewrites host-specific
// home paths and macOS-only signing helpers for Linux containers.
func sanitizeGitConfig(raw string, hostHome string, containerHome string) (string, bool) {
	needsSSHProgramOverride := false
	lines := strings.Split(raw, "\n")
	cleanHostHome := strings.TrimRight(filepath.Clean(hostHome), "/")
	cleanContainerHome := strings.TrimRight(path.Clean(containerHome), "/")

	out := make([]string, 0, len(lines))
	inAllowedSection := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			if inAllowedSection || len(out) == 0 {
				out = append(out, line)
			}
			continue
		}
		if section, ok := parseGitConfigSectionHeader(trimmed); ok {
			inAllowedSection = allowedGitConfigSections[section]
			if inAllowedSection {
				out = append(out, line)
			}
			continue
		}
		if !inAllowedSection {
			continue
		}
		lower := strings.ToLower(trimmed)

		// Detect macOS-only SSH signing helper (e.g. 1Password op-ssh-sign inside /Applications/*.app).
		if strings.HasPrefix(lower, "program") && (strings.Contains(line, "/Applications/") || strings.Contains(lower, "op-ssh-sign")) {
			needsSSHProgramOverride = true
			out = append(out, "# stripped host-only gpg.ssh.program for container")
			continue
		}

		updated := line
		if cleanHostHome != "" && cleanHostHome != "/" {
			updated = strings.ReplaceAll(updated, cleanHostHome+"/", cleanContainerHome+"/")
		}
		// Point host ~/.local/bin/mise hook invocations at /usr/local/bin/mise inside the container.
		updated = localBinMisePat.ReplaceAllString(updated, "/usr/local/bin/mise")
		out = append(out, updated)
	}
	return strings.Join(out, "\n"), needsSSHProgramOverride
}

func prepareGitAndSSHConfigInRoot(homeRoot *os.Root, containerHome string, hostHome string, safeDirectories []string) ([]gitConfigOverride, error) {
	overrides := make([]gitConfigOverride, 0, len(safeDirectories)+1)
	for _, dir := range safeDirectories {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" {
			continue
		}
		overrides = append(overrides, gitConfigOverride{Key: "safe.directory", Value: trimmed})
	}
	if strings.TrimSpace(hostHome) == "" {
		return overrides, nil
	}

	// Copy only verified SSH public keys (*.pub) and known_hosts; never private
	// keys, symlinks, or host SSH config.
	hostSSHDir := filepath.Join(hostHome, ".ssh")
	if info, err := os.Lstat(hostSSHDir); err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
		srcSSHRoot, openErr := os.OpenRoot(hostSSHDir)
		if openErr != nil {
			return nil, fmt.Errorf("open host .ssh directory: %w", openErr)
		}
		defer func() { _ = srcSSHRoot.Close() }()

		entries, readErr := readDirInRoot(srcSSHRoot)
		if readErr != nil {
			return nil, fmt.Errorf("read host .ssh directory: %w", readErr)
		}
		var destSSHRoot *os.Root
		defer func() {
			if destSSHRoot != nil {
				_ = destSSHRoot.Close()
			}
		}()
		for _, entry := range entries {
			name := entry.Name()
			isPub := strings.HasSuffix(name, ".pub")
			isKnownHosts := name == "known_hosts"
			if !isPub && !isKnownHosts {
				continue
			}
			sinfo, serr := srcSSHRoot.Lstat(name)
			if serr != nil || sinfo.Mode()&os.ModeSymlink != 0 || !sinfo.Mode().IsRegular() {
				continue
			}
			if isPub && (sinfo.Size() == 0 || sinfo.Size() > maxSSHPublicKeyBytes) {
				continue
			}
			if isKnownHosts && sinfo.Size() > maxSSHKnownHostsBytes {
				continue
			}
			data, rErr := srcSSHRoot.ReadFile(name)
			if rErr != nil {
				return nil, fmt.Errorf("read host ssh file %s: %w", name, rErr)
			}
			if isPub {
				if !isValidSSHPublicKey(data) {
					continue
				}
			} else if bytes.Contains(bytes.ToUpper(data), []byte("PRIVATE KEY")) {
				continue
			}
			if destSSHRoot == nil {
				sshRoot, mkErr := ensureDirInRoot(homeRoot, ".ssh")
				if mkErr != nil {
					return nil, fmt.Errorf("create session .ssh directory: %w", mkErr)
				}
				destSSHRoot = sshRoot
			}
			if err := atomicWritePrivateFileInRoot(destSSHRoot, name, data); err != nil {
				return nil, fmt.Errorf("copy ssh file %s: %w", name, err)
			}
		}
	}

	needsSSHOverride := false

	// Copy and sanitize ~/.gitconfig when present; remove stale copy if deleted on host.
	hostGitConfig := filepath.Join(hostHome, ".gitconfig")
	if info, err := os.Stat(hostGitConfig); err == nil && info.Mode().IsRegular() {
		data, readErr := os.ReadFile(filepath.Clean(hostGitConfig))
		if readErr != nil {
			return nil, fmt.Errorf("read host .gitconfig: %w", readErr)
		}
		sanitized, sshOverride := sanitizeGitConfig(string(data), hostHome, containerHome)
		if sshOverride {
			needsSSHOverride = true
		}
		if err := atomicWritePrivateFileInRoot(homeRoot, ".gitconfig", []byte(sanitized)); err != nil {
			return nil, fmt.Errorf("write session .gitconfig: %w", err)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		_ = removePathInRootNoFollow(homeRoot, ".gitconfig")
	}

	// Copy and sanitize allowlisted ~/.config/git/* files when present.
	// Never copy credentials or other non-allowlisted files into the session home.
	hostGitConfigDir := filepath.Join(hostHome, ".config", "git")
	if info, err := os.Stat(hostGitConfigDir); err == nil && info.IsDir() {
		destGitRoot, mkErr := ensureDirInRoot(homeRoot, ".config/git")
		if mkErr != nil {
			return nil, fmt.Errorf("create session .config/git: %w", mkErr)
		}
		defer func() { _ = destGitRoot.Close() }()

		for _, name := range allowedGitConfigFiles {
			srcPath := filepath.Join(hostGitConfigDir, name)
			sinfo, serr := os.Stat(srcPath)
			if serr != nil || !sinfo.Mode().IsRegular() {
				continue
			}
			if name == "config" {
				data, rErr := os.ReadFile(filepath.Clean(srcPath))
				if rErr != nil {
					return nil, fmt.Errorf("read host git config: %w", rErr)
				}
				sanitized, sshOverride := sanitizeGitConfig(string(data), hostHome, containerHome)
				if sshOverride {
					needsSSHOverride = true
				}
				if err := atomicWritePrivateFileInRoot(destGitRoot, "config", []byte(sanitized)); err != nil {
					return nil, fmt.Errorf("write session git config: %w", err)
				}
				continue
			}
			if err := copyFileToRoot(srcPath, destGitRoot, name, 0o600); err != nil {
				return nil, fmt.Errorf("copy git config file %s: %w", name, err)
			}
		}
	}

	if needsSSHOverride {
		overrides = append(overrides, gitConfigOverride{Key: "gpg.ssh.program", Value: "ssh-keygen"})
	}
	return overrides, nil
}

func appendUnsignedCommitOverrides(overrides []gitConfigOverride, hasActiveSSHAgent bool) []gitConfigOverride {
	if hasActiveSSHAgent {
		return overrides
	}
	return append(overrides,
		gitConfigOverride{Key: "commit.gpgsign", Value: "false"},
		gitConfigOverride{Key: "tag.gpgsign", Value: "false"},
	)
}

func formatGitConfigEnv(overrides []gitConfigOverride) []string {
	if len(overrides) == 0 {
		return nil
	}
	env := make([]string, 0, 1+len(overrides)*2)
	env = append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(overrides)))
	for i, ov := range overrides {
		env = append(env,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, ov.Key),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, ov.Value),
		)
	}
	return env
}
