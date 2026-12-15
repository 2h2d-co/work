package work

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

// TrustConfig configures directories whose work.toml files are automatically trusted.
type TrustConfig struct {
	Paths []string `toml:"paths,omitempty"`
}

type trustedConfigRecord struct {
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	TrustedAt string `json:"trusted_at"`
}

type untrustJSONOutput struct {
	Path    string `json:"path"`
	Removed bool   `json:"removed"`
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hasNonEmptyTrimmedString(items []string) bool {
	for _, s := range items {
		if strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

func projectConfigHasCustomDepOverrides(cfg ProjectConfig) bool {
	for _, auto := range cfg.Deps.Auto {
		if strings.TrimSpace(auto.Command) != "" ||
			strings.TrimSpace(auto.Lockfile) != "" ||
			hasNonEmptyTrimmedString(auto.Paths) {
			return true
		}
	}
	for _, target := range cfg.Deps.Targets {
		if strings.TrimSpace(target.Command) != "" ||
			strings.TrimSpace(target.Lockfile) != "" ||
			hasNonEmptyTrimmedString(target.Paths) {
			return true
		}
	}
	return false
}

// childRepoConfigRequiresTrust reports whether a child repository's work.toml
// defines behavior active for child repos (on_attach hooks or custom [deps]
// commands, paths, or lockfiles) that requires explicit user trust.
// Container-level fields (image, containerfile, shell, runtime, ssh, on_create,
// on_start) are ignored for child repos and do not require trust.
func childRepoConfigRequiresTrust(cfg ProjectConfig) bool {
	if len(cfg.effectiveOnAttachHooks()) > 0 {
		return true
	}
	return projectConfigHasCustomDepOverrides(cfg)
}

// projectConfigRequiresTrust reports whether a project's work.toml defines
// executable or privileged behavior (lifecycle hooks/init commands, custom
// [deps] overrides, custom container image/containerfile/shell/runtime/
// canonical_root/home, or enabling SSH) that requires explicit user trust.
func projectConfigRequiresTrust(cfg ProjectConfig) bool {
	if cfg.hasConfiguredHooks() {
		return true
	}
	if strings.TrimSpace(cfg.Container.Containerfile) != "" ||
		strings.TrimSpace(cfg.Container.Image) != "" ||
		strings.TrimSpace(cfg.Container.Shell) != "" ||
		strings.TrimSpace(cfg.Container.Runtime) != "" ||
		strings.TrimSpace(cfg.Container.CanonicalRoot) != "" ||
		strings.TrimSpace(cfg.Container.Home) != "" {
		return true
	}
	if cfg.Container.SSH != nil && *cfg.Container.SSH {
		return true
	}
	return projectConfigHasCustomDepOverrides(cfg)
}

func canonicalWorkTOMLPath(root string) (string, error) {
	cleaned := filepath.Clean(filepath.Join(root, "work.toml"))
	return evalSymlinksOrAbs(cleaned)
}

func isPathInTrustedRoots(cfg *Config, canonicalFile string) bool {
	if cfg == nil || len(cfg.Trust.Paths) == 0 {
		return false
	}
	for _, raw := range cfg.Trust.Paths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		expanded, err := expandPath(trimmed)
		if err != nil {
			continue
		}
		trustedRoot, err := evalSymlinksOrAbs(expanded)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(trustedRoot, canonicalFile)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return true
		}
	}
	return false
}

// isProjectConfigTrusted reports whether the work.toml at root (with rawBytes)
// is trusted via global [trust] paths or a matching SHA-256 entry in SQLite.
func isProjectConfigTrusted(ctx context.Context, store *stateStore, cfg *Config, root string, rawBytes []byte) (bool, error) {
	workTOMLPath, err := canonicalWorkTOMLPath(root)
	if err != nil {
		return false, err
	}
	if isPathInTrustedRoots(cfg, workTOMLPath) {
		return true, nil
	}
	if store == nil {
		return false, nil
	}
	rec, ok, err := store.getTrustedConfig(ctx, workTOMLPath)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	return rec.SHA256 == sha256Hex(rawBytes), nil
}

// isRepoTrustedForDeps reports whether repoSourcePath is trusted for automatic
// dependency hydration (either via global [trust] paths or via a matching
// trusted work.toml SHA-256 entry in SQLite).
func isRepoTrustedForDeps(ctx context.Context, store *stateStore, cfg *Config, repoSourcePath string, rawBytes []byte) (bool, error) {
	if strings.TrimSpace(repoSourcePath) == "" {
		return false, nil
	}
	canonicalRoot, err := evalSymlinksOrAbs(repoSourcePath)
	if err != nil {
		return false, err
	}
	if isPathInTrustedRoots(cfg, canonicalRoot) {
		return true, nil
	}
	if len(rawBytes) == 0 {
		return false, nil
	}
	return isProjectConfigTrusted(ctx, store, cfg, canonicalRoot, rawBytes)
}

// requireTrustedProjectConfig verifies that the work.toml at root is trusted
// and returns an actionable error pointing to `work trust <dir>` if not.
func requireTrustedProjectConfig(ctx context.Context, store *stateStore, cfg *Config, root string, rawBytes []byte) error {
	if len(rawBytes) == 0 {
		return nil
	}
	trusted, err := isProjectConfigTrusted(ctx, store, cfg, root, rawBytes)
	if err != nil {
		return err
	}
	if trusted {
		return nil
	}
	workTOMLPath, pathErr := canonicalWorkTOMLPath(root)
	if pathErr != nil {
		workTOMLPath = filepath.Clean(filepath.Join(root, "work.toml"))
	}
	return newCLIError(
		ExitPolicyRefused,
		ErrCodeUntrustedConfig,
		fmt.Sprintf("untrusted work.toml at %s; run 'work trust %s' to allow", workTOMLPath, filepath.Dir(workTOMLPath)),
		nil,
	)
}

func enforceProjectConfigTrustIfNeeded(ctx context.Context, store *stateStore, cfg *Config, root string, projectCfg ProjectConfig, rawBytes []byte) error {
	if !projectConfigRequiresTrust(projectCfg) {
		return nil
	}
	return requireTrustedProjectConfig(ctx, store, cfg, root, rawBytes)
}

func enforceChildRepoConfigTrustIfNeeded(ctx context.Context, store *stateStore, cfg *Config, root string, repoCfg ProjectConfig, rawBytes []byte) error {
	if !childRepoConfigRequiresTrust(repoCfg) {
		return nil
	}
	return requireTrustedProjectConfig(ctx, store, cfg, root, rawBytes)
}

func resolveWorkTOMLTarget(arg string, mustExist bool) (string, error) {
	target := strings.TrimSpace(arg)
	if target == "" {
		target = "."
	}
	expanded, err := expandPath(target)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(expanded)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && !mustExist {
			canonical, absErr := evalSymlinksOrAbs(expanded)
			if absErr != nil {
				return "", fmt.Errorf("resolve path %s: %w", arg, absErr)
			}
			if filepath.Base(canonical) != "work.toml" {
				canonical = filepath.Join(canonical, "work.toml")
			}
			return canonical, nil
		}
		return "", fmt.Errorf("stat %s: %w", expanded, err)
	}
	candidate := expanded
	if info.IsDir() {
		candidate = filepath.Join(expanded, "work.toml")
	}
	fileInfo, err := os.Stat(candidate)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if !mustExist {
				return evalSymlinksOrAbs(candidate)
			}
			return "", fmt.Errorf("no work.toml found at %s", candidate)
		}
		return "", fmt.Errorf("stat %s: %w", candidate, err)
	}
	if fileInfo.IsDir() {
		return "", fmt.Errorf("%s is a directory, not a work.toml file", candidate)
	}
	return evalSymlinksOrAbs(candidate)
}

func (a *App) newTrustCommand() *cobra.Command {
	var list bool
	var host string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "trust [PATH]",
		Short:   "Trust a repository's work.toml configuration or list trusted configs",
		Long:    "Record the SHA-256 hash of a repository's work.toml so work can execute its lifecycle hooks, init commands, custom dependency commands, or custom container image, shell, runtime, canonical_root, home, SSH, or Containerfile. Defaults to the current directory.",
		Example: "  work trust\n  work trust ~/dev/my-repo\n  work trust --list --json",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if list && len(args) > 0 {
				return errors.New("cannot specify PATH with --list")
			}
			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"trust"}
				if list {
					remoteArgs = append(remoteArgs, "--list")
				}
				if jsonOutput {
					remoteArgs = append(remoteArgs, "--json")
				}
				if len(args) == 1 {
					remoteArgs = append(remoteArgs, args[0])
				}
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, false, forwardAgent, remoteArgs)
			}

			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()

			if list {
				records, err := store.listTrustedConfigs(cmd.Context())
				if err != nil {
					return err
				}
				if records == nil {
					records = []trustedConfigRecord{}
				}
				if jsonOutput {
					return json.NewEncoder(a.out).Encode(records)
				}
				if len(records) == 0 {
					_, _ = fmt.Fprintln(a.out, "No trusted work.toml files.")
					return nil
				}
				writer := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
				_, _ = fmt.Fprintln(writer, "PATH\tSHA256\tTRUSTED_AT")
				for _, rec := range records {
					_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\n", rec.Path, rec.SHA256, rec.TrustedAt)
				}
				return writer.Flush()
			}

			targetArg := "."
			if len(args) == 1 {
				targetArg = args[0]
			}
			workTOMLPath, err := resolveWorkTOMLTarget(targetArg, true)
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(filepath.Clean(workTOMLPath))
			if err != nil {
				return fmt.Errorf("read %s: %w", workTOMLPath, err)
			}
			now := time.Now().UTC()
			hash := sha256Hex(raw)
			if err := store.setTrustedConfig(cmd.Context(), workTOMLPath, hash, now); err != nil {
				return err
			}
			rec := trustedConfigRecord{
				Path:      workTOMLPath,
				SHA256:    hash,
				TrustedAt: now.Format(time.RFC3339),
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(rec)
			}
			_, _ = fmt.Fprintf(a.out, "Trusted %s (%s)\n", rec.Path, rec.SHA256)
			return nil
		},
	}

	cmd.Flags().BoolVar(&list, "list", false, "list all trusted work.toml paths and SHA-256 hashes")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func (a *App) newUntrustCommand() *cobra.Command {
	var host string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:     "untrust [PATH]",
		Short:   "Revoke trust for a repository's work.toml configuration",
		Long:    "Remove a repository's work.toml entry from the trusted configs store. Defaults to the current directory.",
		Example: "  work untrust\n  work untrust ~/dev/my-repo",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := []string{"untrust"}
				if jsonOutput {
					remoteArgs = append(remoteArgs, "--json")
				}
				if len(args) == 1 {
					remoteArgs = append(remoteArgs, args[0])
				}
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, false, forwardAgent, remoteArgs)
			}

			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()

			targetArg := "."
			if len(args) == 1 {
				targetArg = args[0]
			}
			workTOMLPath, err := resolveWorkTOMLTarget(targetArg, false)
			if err != nil {
				return err
			}
			removed, err := store.deleteTrustedConfig(cmd.Context(), workTOMLPath)
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.NewEncoder(a.out).Encode(untrustJSONOutput{
					Path:    workTOMLPath,
					Removed: removed,
				})
			}
			if removed {
				_, _ = fmt.Fprintf(a.out, "Untrusted %s\n", workTOMLPath)
			} else {
				_, _ = fmt.Fprintf(a.out, "Not trusted: %s\n", workTOMLPath)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}
