package work

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

//go:embed assets/debian13-mise.Containerfile
var embeddedDefaultContainerfile []byte

func (a *App) newImageCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "image",
		Short:   "Manage work container images",
		Example: "  work image build\n  work image build --tag work-base:debian13-mise --host linux-box",
	}
	cmd.AddCommand(a.newImageBuildCommand())
	return cmd
}

func (a *App) newImageBuildCommand() *cobra.Command {
	var tag string
	var file string
	var runtimeFlag string
	var host string
	var miseConfig string
	var miseExclude []string
	var noMiseBake bool

	cmd := &cobra.Command{
		Use:     "build",
		Short:   "Build a work base container image",
		Long:    "Build the embedded debian13-mise.Containerfile (or a custom Containerfile) with optional baked Mise tooling from config.toml or --mise-config.",
		Example: "  work image build\n  work image build --tag work-base:custom --file ./Containerfile",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var loadedCfg *Config
			if cfg, err := LoadConfig(a.configPath); err == nil && cfg.Exists {
				loadedCfg = cfg
			}

			if isRemoteHost(host) {
				sshTarget, forwardAgent, hostRuntime := loadedCfg.ResolveHostAlias(host)
				effectiveRuntime := runtimeFlag
				if effectiveRuntime == "" {
					effectiveRuntime = hostRuntime
				}
				remoteArgs := buildImageBuildRemoteArgs(tag, file, effectiveRuntime, miseConfig, miseExclude, noMiseBake)
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, false, forwardAgent, remoteArgs)
			}
			if err := requireSupportedPlatform(); err != nil {
				return err
			}
			requestedRuntime := runtimeFlag
			if requestedRuntime == "" && loadedCfg != nil {
				requestedRuntime = loadedCfg.Container.EffectiveRuntime()
			}
			effectiveMiseConfig := miseConfig
			effectiveMiseExclude := miseExclude
			if !noMiseBake && loadedCfg != nil {
				if effectiveMiseConfig == "" {
					effectiveMiseConfig = loadedCfg.Container.MiseConfig
				}
				if len(effectiveMiseExclude) == 0 {
					effectiveMiseExclude = loadedCfg.Container.MiseExclude
				}
			}
			if noMiseBake {
				effectiveMiseConfig = ""
				effectiveMiseExclude = nil
			}

			rt, err := a.resolveRuntime(cmd.Context(), requestedRuntime)
			if err != nil {
				return err
			}
			if err := rt.Available(cmd.Context()); err != nil {
				return err
			}
			if err := a.buildContainerImage(cmd.Context(), rt, tag, file, effectiveMiseConfig, effectiveMiseExclude, a.out); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(a.out, "Built image %s with %s\n", tag, rt.Name())
			return nil
		},
	}
	cmd.Flags().StringVarP(&tag, "tag", "t", defaultBuiltImage, "image tag to build")
	cmd.Flags().StringVarP(&file, "file", "f", "", "path to a custom Containerfile (defaults to embedded debian13-mise.Containerfile)")
	cmd.Flags().StringVar(&runtimeFlag, "runtime", "", "container runtime override: auto, docker, or apple")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().StringVar(&miseConfig, "mise-config", "", "path to a host mise config.toml to bake into the image")
	cmd.Flags().StringSliceVar(&miseExclude, "mise-exclude", nil, "comma-separated mise tool names to exclude when baking")
	cmd.Flags().BoolVar(&noMiseBake, "no-mise-bake", false, "skip baking tools from container.mise_config")
	return cmd
}

func buildImageBuildRemoteArgs(tag, file, runtimeFlag, miseConfig string, miseExclude []string, noMiseBake bool) []string {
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
	if miseConfig != "" {
		args = append(args, "--mise-config", miseConfig)
	}
	if len(miseExclude) > 0 {
		args = append(args, "--mise-exclude", strings.Join(miseExclude, ","))
	}
	if noMiseBake {
		args = append(args, "--no-mise-bake")
	}
	return args
}

func (a *App) ensureImageReady(ctx context.Context, rt containerRuntime, cfg *Config, image string, sourceRoot string, projectCfg ProjectConfig, buildOut io.Writer) error {
	containerfile := ""
	if strings.TrimSpace(projectCfg.Container.Containerfile) != "" {
		resolved, err := validatePathInsideRoot(sourceRoot, projectCfg.Container.Containerfile, "container.containerfile")
		if err != nil {
			return err
		}
		containerfile = resolved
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
	var miseConfig string
	var miseExclude []string
	if cfg != nil {
		miseConfig = cfg.Container.MiseConfig
		miseExclude = cfg.Container.MiseExclude
	}
	return a.buildContainerImage(ctx, rt, image, containerfile, miseConfig, miseExclude, buildOut)
}

func (a *App) buildContainerImage(
	ctx context.Context,
	rt containerRuntime,
	tag string,
	customFile string,
	miseConfigPath string,
	miseExclude []string,
	buildOut io.Writer,
) error {
	if strings.TrimSpace(tag) == "" {
		return fmt.Errorf("image tag is required")
	}
	if buildOut == nil {
		buildOut = a.out
	}
	if strings.TrimSpace(customFile) != "" {
		cleaned := filepath.Clean(customFile)
		linfo, lerr := os.Lstat(cleaned)
		if lerr != nil {
			return fmt.Errorf("stat Containerfile %s: %w", cleaned, lerr)
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			resolved, evalErr := filepath.EvalSymlinks(cleaned)
			if evalErr != nil {
				return fmt.Errorf("resolve Containerfile %s: %w", cleaned, evalErr)
			}
			sinfo, serr := os.Stat(resolved)
			if serr != nil {
				return fmt.Errorf("stat Containerfile %s: %w", resolved, serr)
			}
			if !sinfo.Mode().IsRegular() {
				return fmt.Errorf("containerfile %s must be a regular file", cleaned)
			}
		} else if !linfo.Mode().IsRegular() {
			return fmt.Errorf("containerfile %s must be a regular file", cleaned)
		}
		contextDir := filepath.Dir(cleaned)
		// Never forward host GITHUB_TOKEN BuildKit secrets to untrusted custom Containerfiles.
		return rt.BuildImage(ctx, buildImageOptions{
			Tag:               tag,
			Containerfile:     cleaned,
			ContextDir:        contextDir,
			AllowGitHubSecret: false,
		}, buildOut, a.errOut)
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
	if err := stageMiseBuildContext(tmpDir, miseConfigPath, miseExclude); err != nil {
		return err
	}
	return rt.BuildImage(ctx, buildImageOptions{
		Tag:               tag,
		Containerfile:     containerfilePath,
		ContextDir:        tmpDir,
		AllowGitHubSecret: true,
	}, buildOut, a.errOut)
}
