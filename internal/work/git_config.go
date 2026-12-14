package work

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	ghMiseShimPattern     = regexp.MustCompile(`(?i)[^\s"'!]*mise/shims/gh\b`)
	localBinMisePat       = regexp.MustCompile(`~/\.local/bin/mise\b`)
	allowedGitConfigFiles = []string{
		"config",
		"ignore",
		"attributes",
		"allowed_signers",
	}
)

type gitConfigOverride struct {
	Key   string
	Value string
}

// sanitizeGitConfig rewrites host-specific home paths and macOS-only helpers so
// a host git config works natively inside a Linux container at containerHome.
func sanitizeGitConfig(raw string, hostHome string, containerHome string) (string, bool) {
	needsSSHProgramOverride := false
	lines := strings.Split(raw, "\n")
	cleanHostHome := strings.TrimRight(filepath.Clean(hostHome), "/")
	cleanContainerHome := strings.TrimRight(path.Clean(containerHome), "/")

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)

		// Detect macOS-only SSH signing helper (e.g. 1Password op-ssh-sign inside /Applications/*.app).
		if strings.HasPrefix(lower, "program") && (strings.Contains(line, "/Applications/") || strings.Contains(lower, "op-ssh-sign")) {
			needsSSHProgramOverride = true
			lines[i] = "# stripped host-only gpg.ssh.program for container"
			continue
		}

		updated := line
		// Rewrite mise-shimmed gh credential helper before generic home replacement.
		if strings.Contains(lower, "gh auth git-credential") {
			updated = ghMiseShimPattern.ReplaceAllString(updated, "gh")
		}
		if cleanHostHome != "" && cleanHostHome != "/" {
			updated = strings.ReplaceAll(updated, cleanHostHome+"/", cleanContainerHome+"/")
		}
		// Point host ~/.local/bin/mise hook invocations at /usr/local/bin/mise inside the container.
		updated = localBinMisePat.ReplaceAllString(updated, "/usr/local/bin/mise")
		lines[i] = updated
	}
	return strings.Join(lines, "\n"), needsSSHProgramOverride
}

// prepareGitAndSSHConfig copies SSH public keys + known_hosts (never private keys)
// and sanitized host git configuration into the session home directory.
func prepareGitAndSSHConfig(sessionHome string, containerHome string, hostHome string, safeDirectories []string) ([]gitConfigOverride, error) {
	homeRoot, err := openSessionHomeRoot(sessionHome)
	if err != nil {
		return nil, err
	}
	defer func() { _ = homeRoot.Close() }()
	return prepareGitAndSSHConfigInRoot(homeRoot, containerHome, hostHome, safeDirectories)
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

	// Copy only SSH public keys (*.pub) and known_hosts; never private keys or host SSH config.
	hostSSHDir := filepath.Join(hostHome, ".ssh")
	if info, err := os.Stat(hostSSHDir); err == nil && info.IsDir() {
		entries, readErr := os.ReadDir(hostSSHDir)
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
			srcPath := filepath.Join(hostSSHDir, name)
			linfo, lerr := os.Lstat(srcPath)
			if lerr != nil || !linfo.Mode().IsRegular() {
				continue
			}
			if destSSHRoot == nil {
				sshRoot, mkErr := ensureDirInRoot(homeRoot, ".ssh")
				if mkErr != nil {
					return nil, fmt.Errorf("create session .ssh directory: %w", mkErr)
				}
				destSSHRoot = sshRoot
			}
			mode := os.FileMode(0o600)
			if isPub {
				mode = 0o644
			}
			if err := copyFileToRoot(srcPath, destSSHRoot, name, mode); err != nil {
				return nil, fmt.Errorf("copy ssh file %s: %w", name, err)
			}
		}
	}

	needsSSHOverride := false

	// Copy and sanitize ~/.gitconfig when present.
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
			linfo, lerr := os.Lstat(srcPath)
			if lerr != nil || !linfo.Mode().IsRegular() {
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
