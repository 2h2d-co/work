package work

import (
	"context"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

//go:embed assets/debian13-mise.Containerfile
var embeddedDefaultContainerfile []byte

func (a *App) newImageCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "image",
		Short: "Manage work container images",
	}
	cmd.AddCommand(a.newImageBuildCommand())
	return cmd
}

func (a *App) newImageBuildCommand() *cobra.Command {
	var tag string
	var file string
	var runtimeFlag string
	var host string

	cmd := &cobra.Command{
		Use:   "build",
		Short: "Build a work base container image",
		Long:  "Build the embedded debian13-mise.Containerfile (or a custom Containerfile) with the configured container runtime.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if isRemoteHost(host) {
				remoteArgs := buildImageBuildRemoteArgs(tag, file, runtimeFlag)
				return a.dispatchRemote(cmd.Context(), host, false, remoteArgs)
			}
			if err := requireSupportedPlatform(); err != nil {
				return err
			}
			requestedRuntime := runtimeFlag
			if requestedRuntime == "" {
				if cfg, err := LoadConfig(a.configPath); err == nil && cfg.Exists {
					requestedRuntime = cfg.Container.EffectiveRuntime()
				}
			}
			rt, err := a.resolveRuntime(cmd.Context(), requestedRuntime)
			if err != nil {
				return err
			}
			if err := rt.Available(cmd.Context()); err != nil {
				return err
			}
			if err := a.buildContainerImage(cmd.Context(), rt, tag, file); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(a.out, "Built image %s with %s\n", tag, rt.Name())
			return nil
		},
	}
	cmd.Flags().StringVarP(&tag, "tag", "t", defaultBuiltImage, "image tag to build")
	cmd.Flags().StringVarP(&file, "file", "f", "", "path to a custom Containerfile (defaults to embedded debian13-mise.Containerfile)")
	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host")
	return cmd
}

func buildImageBuildRemoteArgs(tag, file, runtimeFlag string) []string {
	args := []string{"image", "build"}
	if tag != "" {
		args = append(args, "--tag", tag)
	}
	if file != "" {
		args = append(args, "--file", file)
	}
	if runtimeFlag != "" {
		args = append(args, "--runtime", runtimeFlag)
	}
	return args
}

func (a *App) ensureImageReady(ctx context.Context, rt containerRuntime, image string, sourceRoot string, projectCfg ProjectConfig) error {
	containerfile := ""
	if strings.TrimSpace(projectCfg.Container.Containerfile) != "" {
		candidate := strings.TrimSpace(projectCfg.Container.Containerfile)
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(sourceRoot, candidate)
		}
		containerfile = filepath.Clean(candidate)
	}
	if containerfile == "" && image != defaultBuiltImage {
		return nil
	}

	exists, err := rt.ImageExists(ctx, image)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}

	a.verbosef("image %s not found locally; building with %s", image, rt.Name())
	return a.buildContainerImage(ctx, rt, image, containerfile)
}

func (a *App) buildContainerImage(ctx context.Context, rt containerRuntime, tag string, customFile string) error {
	if strings.TrimSpace(tag) == "" {
		return fmt.Errorf("image tag is required")
	}
	if strings.TrimSpace(customFile) != "" {
		cleaned := filepath.Clean(customFile)
		contextDir := filepath.Dir(cleaned)
		return rt.BuildImage(ctx, tag, cleaned, contextDir, a.out, a.errOut)
	}

	tmpDir, err := os.MkdirTemp("", "work-image-build-*")
	if err != nil {
		return fmt.Errorf("create temp image build dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	containerfilePath := filepath.Join(tmpDir, "Containerfile")
	if err := os.WriteFile(containerfilePath, embeddedDefaultContainerfile, 0o600); err != nil {
		return fmt.Errorf("write embedded Containerfile: %w", err)
	}
	return rt.BuildImage(ctx, tag, containerfilePath, tmpDir, a.out, a.errOut)
}
