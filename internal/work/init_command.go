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
	initBaseImage = "debian:13-slim"
	initShell     = "/bin/bash"
	initStateRoot = "~/.local/state/work"
)

func (a *App) newInitCommand() *cobra.Command {
	baseImage := initBaseImage
	shell := initShell
	force := false
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize global work configuration",
		Long:  "Initialize ~/.config/work/config.toml with user-editable defaults for the base image, shell, and state root.",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return a.runInit(baseImage, shell, force)
		},
	}
	cmd.Flags().StringVar(&baseImage, "base-image", initBaseImage, "base image to write into config.toml")
	cmd.Flags().StringVar(&shell, "shell", initShell, "container shell to write into config.toml")
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing config.toml")
	return cmd
}

func (a *App) runInit(baseImage string, shell string, force bool) error {
	if strings.TrimSpace(baseImage) == "" {
		return fmt.Errorf("--base-image is required")
	}
	if strings.TrimSpace(shell) == "" {
		return fmt.Errorf("--shell is required")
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

	cfg := configFile{
		Container: ContainerConfig{
			BaseImage:    baseImage,
			Shell:        shell,
			SSH:          true,
			ReadOnlyRoot: true,
		},
		State: StateConfig{Root: initStateRoot},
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
	if err := atomicWriteFileMode(path, data, 0o600); err != nil {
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
	_, _ = fmt.Fprintf(a.out, "Initialized %s\n", path)
	_, _ = fmt.Fprintf(a.out, "State root: %s\n", stateRoot)
	return nil
}

func renderInitialConfig(cfg configFile) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("# work global configuration\n")
	buf.WriteString("# Edit this file to change the default base image or shell.\n\n")
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return nil, fmt.Errorf("render config: %w", err)
	}
	return buf.Bytes(), nil
}
