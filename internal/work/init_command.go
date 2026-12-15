package work

import (
	"bytes"
	"fmt"
	"os"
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
		Long:  "Initialize ~/.config/work/config.toml with user-editable defaults for the container runtime, base image, shell, canonical mount root, container home, baked Mise config, and state root.",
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
	cmd.Flags().StringVar(&cacheRoot, "cache-root", "", "shared host cache root for package caches (e.g. /srv/user/cache)")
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
	if strings.TrimSpace(baseImage) == "" {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, "--base-image is required", nil)
	}
	if err := validateContainerShell("--shell", shell, false); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	if err := validateContainerAbsPath("--canonical-root", canonicalRoot); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	if err := validateContainerHomePath("--home", containerHome); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	if err := validateContainerPathSeparation("--canonical-root", canonicalRoot, "--home", containerHome); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	path, err := resolveConfigPath(a.configPath)
	if err != nil {
		return err
	}
	exists, err := fileExists(path)
	if err != nil {
		return fmt.Errorf("stat config %s: %w", path, err)
	}
	if exists && !force {
		return fmt.Errorf("config already exists at %s; use --force to overwrite", path)
	}

	autoDeps := true
	cfg := configFile{
		Container: ContainerConfig{
			Runtime:       strings.TrimSpace(runtimeName),
			BaseImage:     baseImage,
			Shell:         shell,
			CanonicalRoot: filepath.Clean(strings.TrimSpace(canonicalRoot)),
			Home:          filepath.Clean(strings.TrimSpace(containerHome)),
			SSH:           true,
			ReadOnlyRoot:  true,
			MiseConfig:    strings.TrimSpace(miseConfig),
			MiseExclude:   parseRepoList(miseExclude),
		},
		Deps: DepsConfig{
			Auto:       &autoDeps,
			PruneAfter: defaultDepsPruneAfter,
		},
		State: StateConfig{
			Root:      initStateRoot,
			CacheRoot: strings.TrimSpace(cacheRoot),
		},
	}
	data, err := renderInitialConfig(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if err := ensurePrivateDir(filepath.Dir(path), "config directory"); err != nil {
		return err
	}
	if err := atomicWritePrivateFile(path, data); err != nil {
		return err
	}

	stateRoot, err := (&Config{State: cfg.State}).StateRootPath()
	if err != nil {
		return err
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		return err
	}
	if err := store.close(); err != nil {
		return err
	}
	_ = supportsCoW(stateRoot)
	_, _ = fmt.Fprintf(a.out, "Initialized %s\n", path)
	_, _ = fmt.Fprintf(a.out, "State root: %s\n", stateRoot)
	return nil
}

func renderInitialConfig(cfg configFile) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("# work global configuration\n")
	buf.WriteString("# Edit this file to change the default runtime, base image, shell, baked mise tooling, or workspace/host aliases.\n\n")
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return nil, fmt.Errorf("render config: %w", err)
	}
	return buf.Bytes(), nil
}
