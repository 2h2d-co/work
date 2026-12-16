package work

import (
	"archive/tar"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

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
				return classifyRuntimeResolveError(err)
			}
			if err := rt.Available(cmd.Context()); err != nil {
				return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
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
	cmd.Flags().StringVar(&miseConfig, "mise-config", "", "path to a host mise config.toml to bake into the image")
	cmd.Flags().StringSliceVar(&miseExclude, "mise-exclude", nil, "comma-separated mise tool names to exclude when baking")
	cmd.Flags().BoolVar(&noMiseBake, "no-mise-bake", false, "skip baking tools from container.mise_config")
	return cmd
}

const maxContainerBuildContextFileBytes = 256 * 1024 * 1024

func (a *App) ensureImageReady(ctx context.Context, rt containerRuntime, cfg *Config, image string, sourceRoot string, projectCfg ProjectConfig, buildOut io.Writer) error {
	return a.ensureImageReadyForCommit(ctx, rt, cfg, image, sourceRoot, projectCfg.containerfileCommit, projectCfg, buildOut)
}

func (a *App) ensureImageReadyForCommit(
	ctx context.Context,
	rt containerRuntime,
	cfg *Config,
	image string,
	sourceRoot string,
	baseCommit string,
	projectCfg ProjectConfig,
	buildOut io.Writer,
) error {
	cfRel := strings.TrimSpace(projectCfg.Container.Containerfile)
	containerfile := ""
	useCommit := false
	effectiveCommit := ""
	if cfRel != "" {
		resolved, err := validatePathInsideRoot(sourceRoot, cfRel, "container.containerfile")
		if err != nil {
			return err
		}
		effectiveCommit, useCommit = resolveContainerfileBuildCommit(ctx, sourceRoot, baseCommit, projectCfg)
		if useCommit {
			if err := validateContainerfileInCommit(ctx, sourceRoot, effectiveCommit, cfRel); err != nil {
				return err
			}
		} else {
			containerfile = resolved
		}
	}
	if cfRel == "" && image != defaultBuiltImage {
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
	if useCommit {
		return a.buildContainerImageForCommit(ctx, rt, image, sourceRoot, effectiveCommit, cfRel, buildOut)
	}
	var miseConfig string
	var miseExclude []string
	if cfg != nil {
		miseConfig = cfg.Container.MiseConfig
		miseExclude = cfg.Container.MiseExclude
	}
	return a.buildContainerImage(ctx, rt, image, containerfile, miseConfig, miseExclude, buildOut)
}

// resolveContainerfileBuildCommit determines whether a custom Containerfile
// build should export its build context from a Git commit instead of the host
// working tree.
func resolveContainerfileBuildCommit(ctx context.Context, sourceRoot string, baseCommit string, projectCfg ProjectConfig) (string, bool) {
	cfRel := strings.TrimSpace(projectCfg.Container.Containerfile)
	if cfRel == "" {
		return "", false
	}
	if c := strings.TrimSpace(projectCfg.containerfileCommit); c != "" {
		return c, true
	}
	trimmedCommit := strings.TrimSpace(baseCommit)
	if trimmedCommit == "" {
		return "", false
	}
	if err := validateContainerfileInCommit(ctx, sourceRoot, trimmedCommit, cfRel); err == nil {
		return trimmedCommit, true
	}
	return "", false
}

// validateContainerfileInCommit verifies that containerfileRel is a regular
// tracked blob (never a symlink) at commitSHA inside sourceRoot without reading
// the host working tree or triggering promisor fetches.
func validateContainerfileInCommit(ctx context.Context, sourceRoot string, commitSHA string, containerfileRel string) error {
	if _, err := validatePathInsideRoot(sourceRoot, containerfileRel, "container.containerfile"); err != nil {
		return err
	}
	cleanRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(containerfileRel))))
	out, _, err := runGitCapture(ctx, sourceRoot, "ls-tree", commitSHA, "--", cleanRel)
	if err != nil {
		return fmt.Errorf("inspect Containerfile %s at commit %s: %w", cleanRel, shortCommitSHA(commitSHA), err)
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return fmt.Errorf("containerfile %s not found at commit %s", cleanRel, shortCommitSHA(commitSHA))
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return fmt.Errorf("unexpected ls-tree output for Containerfile %s at commit %s", cleanRel, shortCommitSHA(commitSHA))
	}
	mode, objType := fields[0], fields[1]
	if mode == "120000" {
		return fmt.Errorf("refuse symlinked Containerfile %s at commit %s", cleanRel, shortCommitSHA(commitSHA))
	}
	if objType != "blob" || (mode != "100644" && mode != "100755") {
		return fmt.Errorf("containerfile %s at commit %s must be a regular file", cleanRel, shortCommitSHA(commitSHA))
	}
	return nil
}

// buildContainerImageForCommit exports the Containerfile's build context from
// baseCommit via `git archive` into a throwaway private directory (with
// O_NOFOLLOW extraction) and builds the image without forwarding GITHUB_TOKEN.
func (a *App) buildContainerImageForCommit(
	ctx context.Context,
	rt containerRuntime,
	tag string,
	sourceRoot string,
	baseCommit string,
	containerfileRel string,
	buildOut io.Writer,
) error {
	if strings.TrimSpace(tag) == "" {
		return fmt.Errorf("image tag is required")
	}
	if buildOut == nil {
		buildOut = a.out
	}
	if err := validateContainerfileInCommit(ctx, sourceRoot, baseCommit, containerfileRel); err != nil {
		return err
	}
	cleanRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(containerfileRel))))
	contextRel := path.Dir(cleanRel)
	treeSpec := baseCommit
	stagedCFName := cleanRel
	if contextRel != "." && contextRel != "" {
		treeSpec = baseCommit + ":" + contextRel
		stagedCFName = path.Base(cleanRel)
	}

	tmpDir, err := os.MkdirTemp("", "work-commit-build-*")
	if err != nil {
		return fmt.Errorf("create temp commit build context: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	if err := exportGitTreeToDir(ctx, sourceRoot, treeSpec, tmpDir); err != nil {
		return fmt.Errorf("export build context at commit %s: %w", shortCommitSHA(baseCommit), err)
	}
	stagedCFPath := filepath.Join(tmpDir, filepath.FromSlash(stagedCFName))
	return rt.BuildImage(ctx, buildImageOptions{
		Tag:               tag,
		Containerfile:     stagedCFPath,
		ContextDir:        tmpDir,
		AllowGitHubSecret: false,
	}, buildOut, a.errOut)
}

func exportGitTreeToDir(ctx context.Context, repoRoot string, treeSpec string, destDir string) error {
	dstRoot, err := openRealDirRoot(destDir, "commit build context")
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()

	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	gitDone := make(chan error, 1)
	go func() {
		gitErr := runProcess(
			ctx,
			"git",
			gitArgsNoHooks("-c", "core.attributesFile=/dev/null", "archive", "--format=tar", treeSpec),
			processOptions{
				Dir:    repoRoot,
				Env:    safeGitEnvForContext(ctx),
				Stdout: pw,
				Stderr: &stderr,
			},
		)
		_ = pw.CloseWithError(gitErr)
		gitDone <- gitErr
	}()

	extractErr := extractGitArchiveTarToRoot(pr, dstRoot, destDir)
	if extractErr == nil {
		// Drain any trailing tar padding blocks so git archive finishes writing cleanly.
		_, _ = io.Copy(io.Discard, pr)
	}
	_ = pr.CloseWithError(extractErr)
	gitErr := <-gitDone
	if extractErr != nil {
		return extractErr
	}
	if gitErr != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText != "" {
			return fmt.Errorf("git archive %s: %w: %s", treeSpec, gitErr, errText)
		}
		return fmt.Errorf("git archive %s: %w", treeSpec, gitErr)
	}
	return nil
}

func tarEntryPerm(rawMode int64, fallback os.FileMode) os.FileMode {
	masked := rawMode & 0o777
	if masked <= 0 || masked > 0o777 {
		return fallback
	}
	return os.FileMode(masked)
}

func extractGitArchiveTarToRoot(r io.Reader, dstRoot *os.Root, destDir string) error {
	tr := tar.NewReader(r)
	cleanDestDir := filepath.Clean(destDir)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read git archive tar: %w", err)
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeXHeader {
			continue
		}
		rawName := strings.TrimPrefix(hdr.Name, "./")
		if rawName == "" || rawName == "." {
			continue
		}
		if strings.ContainsRune(rawName, '\x00') || strings.ContainsRune(rawName, '\\') || strings.HasPrefix(rawName, "/") {
			return fmt.Errorf("refuse unsafe archive path %q", hdr.Name)
		}
		cleanRel := path.Clean(rawName)
		if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") || strings.HasPrefix(cleanRel, "/") {
			return fmt.Errorf("refuse escaping archive path %q", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			perm := tarEntryPerm(hdr.Mode, 0o700) | 0o700
			dirRoot, mkErr := ensureDirInRootMode(dstRoot, cleanRel, perm)
			if mkErr != nil {
				return mkErr
			}
			_ = dirRoot.Close()
		case tar.TypeReg:
			parentRel := path.Dir(cleanRel)
			base := path.Base(cleanRel)
			if err := validateRootEntryName(base); err != nil {
				return err
			}
			parentRoot, mkErr := ensureDirInRootMode(dstRoot, parentRel, 0o700)
			if mkErr != nil {
				return mkErr
			}
			perm := tarEntryPerm(hdr.Mode, 0o600) | 0o200
			out, openErr := parentRoot.OpenFile(base, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_NOFOLLOW, perm)
			_ = parentRoot.Close()
			if openErr != nil {
				return fmt.Errorf("create archived file %s: %w", cleanRel, openErr)
			}
			written, copyErr := io.Copy(out, io.LimitReader(tr, maxContainerBuildContextFileBytes+1))
			closeErr := out.Close()
			if copyErr != nil {
				return fmt.Errorf("write archived file %s: %w", cleanRel, copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("close archived file %s: %w", cleanRel, closeErr)
			}
			if written > maxContainerBuildContextFileBytes {
				return fmt.Errorf("archived file %s exceeds maximum build context file size", cleanRel)
			}
		case tar.TypeSymlink:
			linkTarget := hdr.Linkname
			if strings.ContainsRune(linkTarget, '\x00') || filepath.IsAbs(linkTarget) || strings.HasPrefix(linkTarget, "/") {
				continue
			}
			parentRel := path.Dir(cleanRel)
			base := path.Base(cleanRel)
			if err := validateRootEntryName(base); err != nil {
				return err
			}
			resolvedTarget := filepath.Clean(filepath.Join(cleanDestDir, filepath.FromSlash(parentRel), filepath.FromSlash(linkTarget)))
			relTarget, relErr := filepath.Rel(cleanDestDir, resolvedTarget)
			if relErr != nil || relTarget == ".." || strings.HasPrefix(relTarget, ".."+string(filepath.Separator)) {
				continue
			}
			parentRoot, mkErr := ensureDirInRootMode(dstRoot, parentRel, 0o700)
			if mkErr != nil {
				return mkErr
			}
			_ = parentRoot.Close()
			linkPath := filepath.Join(cleanDestDir, filepath.FromSlash(cleanRel))
			if symErr := os.Symlink(linkTarget, linkPath); symErr != nil {
				return fmt.Errorf("create archived symlink %s: %w", cleanRel, symErr)
			}
		}
	}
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
