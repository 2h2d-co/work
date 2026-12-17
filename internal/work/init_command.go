package work

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
)

const (
	initRuntime       = runtimeAuto
	initBaseImage     = defaultBuiltImage
	initShell         = "/bin/bash"
	initCanonicalRoot = defaultCanonicalRoot
	initHome          = defaultContainerHome
	initStateRoot     = "~/.local/state/work"
)

func (a *App) newInitCommand() *cobra.Command {
	runtimeName := initRuntime
	baseImage := initBaseImage
	shell := initShell
	canonicalRoot := initCanonicalRoot
	containerHome := initHome
	miseConfig := ""
	var miseExclude []string
	cacheRoot := ""
	force := false
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize global work configuration",
		Long:  "Initialize ~/.config/work/config.toml with host-owned defaults for the container runtime, base image, shell, canonical mount root, container home, baked Mise config, and state root.",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return a.runInit(runtimeName, baseImage, shell, canonicalRoot, containerHome, miseConfig, miseExclude, cacheRoot, force)
		},
	}
	cmd.Flags().StringVar(&runtimeName, "runtime", initRuntime, "container runtime to write into config.toml (auto, docker, or apple)")
	cmd.Flags().StringVar(&baseImage, "base-image", initBaseImage, "base image to write into config.toml")
	cmd.Flags().StringVar(&shell, "shell", initShell, "container shell to write into config.toml")
	cmd.Flags().StringVar(&canonicalRoot, "canonical-root", initCanonicalRoot, "canonical container root directory for mounted workspaces")
	cmd.Flags().StringVar(&containerHome, "home", initHome, "container $HOME mount path")
	cmd.Flags().StringVar(&miseConfig, "mise-config", "", "host mise config.toml path to bake into work-base images")
	cmd.Flags().StringSliceVar(&miseExclude, "mise-exclude", nil, "comma-separated mise tool names to exclude from baked images")
	cmd.Flags().StringVar(&cacheRoot, "cache-root", "", "container cache root inside state.root")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing config.toml")
	return cmd
}

func (a *App) runInit(
	runtimeName string,
	baseImage string,
	shell string,
	canonicalRoot string,
	containerHome string,
	miseConfig string,
	miseExclude []string,
	cacheRoot string,
	force bool,
) error {
	if err := validateRuntimeName(runtimeName, false); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	if err := validateContainerImageRef("--base-image", baseImage); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	if err := validateContainerShell("--shell", shell); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	if strings.TrimSpace(canonicalRoot) == "" {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, "--canonical-root must not be empty", nil)
	}
	if err := validateContainerAbsPath("--canonical-root", canonicalRoot); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	if strings.TrimSpace(containerHome) == "" {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, "--home must not be empty", nil)
	}
	if err := validateContainerHomePath("--home", containerHome); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	if err := validateContainerPathSeparation("--canonical-root", canonicalRoot, "--home", containerHome); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	cfgPath, err := resolveConfigPath(a.configPath)
	if err != nil {
		return err
	}
	absCfgPath, err := filepath.Abs(cfgPath)
	if err != nil {
		return fmt.Errorf("resolve config path %s: %w", cfgPath, err)
	}
	cfgPath = absCfgPath
	exists, err := fileExists(cfgPath)
	if err != nil {
		return fmt.Errorf("stat config %s: %w", cfgPath, err)
	}
	if exists && !force {
		return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("config already exists at %s; use --force to overwrite", cfgPath), nil)
	}

	cfg := configFile{
		Container: ContainerConfig{
			Runtime:       strings.TrimSpace(runtimeName),
			BaseImage:     baseImage,
			Shell:         shell,
			CanonicalRoot: path.Clean(strings.TrimSpace(canonicalRoot)),
			Home:          path.Clean(strings.TrimSpace(containerHome)),
			SSH:           true,
			ReadOnlyRoot:  true,
			MiseConfig:    strings.TrimSpace(miseConfig),
			MiseExclude:   parseCommaList(miseExclude),
		},
		State: StateConfig{
			Root:      initStateRoot,
			CacheRoot: strings.TrimSpace(cacheRoot),
		},
	}
	probe := &Config{Container: cfg.Container, State: cfg.State}
	if err := probe.validate(); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}

	data, err := renderInitialConfig(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if err := ensurePrivateDir(filepath.Dir(cfgPath), "config directory"); err != nil {
		return err
	}
	if err := atomicWritePrivateFile(cfgPath, data); err != nil {
		return err
	}

	stateRoot, err := probe.StateRootPath()
	if err != nil {
		return err
	}
	if _, err := openSessionStore(stateRoot); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(a.out, "Initialized %s\n", cfgPath)
	_, _ = fmt.Fprintf(a.out, "State root: %s\n", stateRoot)
	return nil
}

func renderInitialConfig(cfg configFile) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("# work global configuration (host-only)\n")
	buf.WriteString("# Edit this file to configure defaults, profiles, hosts, and workspace settings.\n\n")
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return nil, fmt.Errorf("render config: %w", err)
	}
	return buf.Bytes(), nil
}
