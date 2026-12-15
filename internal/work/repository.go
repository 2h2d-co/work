package work

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	sessionStatusStarting = "starting"
	sessionStatusRunning  = "running"
	sessionStatusStopped  = "stopped"
	sessionStatusRemoving = "removing"
)

var skippedWorkspaceDirs = map[string]struct{}{
	".git":         {},
	"node_modules": {},
	".venv":        {},
	"venv":         {},
	"dist":         {},
	"build":        {},
	"target":       {},
	"vendor":       {},
	".cache":       {},
	"tmp":          {},
	".tmp":         {},
	".DS_Store":    {},
}

var safeGitStaticOverrides = []gitConfigOverride{
	{Key: "core.hooksPath", Value: "/dev/null"},
	{Key: "core.fsmonitor", Value: "false"},
	{Key: "core.sshCommand", Value: "false"},
	{Key: "core.askPass", Value: "false"},
	{Key: "core.gitProxy", Value: "false"},
	{Key: "core.pager", Value: "cat"},
	{Key: "core.editor", Value: "false"},
	{Key: "diff.external", Value: "false"},
	{Key: "core.attributesFile", Value: "/dev/null"},
	{Key: "core.alternateRefsCommand", Value: ""},
	{Key: "credential.helper", Value: ""},
	{Key: "protocol.ext.allow", Value: "never"},
	{Key: "submodule.recurse", Value: "false"},
}

var submoduleGitInternalDirs = map[string]struct{}{
	"objects":   {},
	"refs":      {},
	"logs":      {},
	"hooks":     {},
	"info":      {},
	"branches":  {},
	"worktrees": {},
}

func gitArgsNoHooks(args ...string) []string {
	out := make([]string, 0, len(args)+len(safeGitStaticOverrides)*2)
	for _, ov := range safeGitStaticOverrides {
		out = append(out, "-c", ov.Key+"="+ov.Value)
	}
	out = append(out, args...)
	return out
}

type gitEnvOptions struct {
	ExtraOverrides []gitConfigOverride
	NoLazyFetch    bool
	GitDir         string
	CommonDir      string
	WorkTree       string
}

type pinnedSessionGit struct {
	WorkTree  string
	GitDir    string
	CommonDir string
}

type gitRunOptions struct {
	NoLazyFetch bool
	Pinned      *pinnedSessionGit
}

func safeGitEnv() []string {
	return buildSafeGitEnv(gitEnvOptions{})
}

func buildSafeGitEnv(opts gitEnvOptions) []string {
	base := os.Environ()
	overrides := make([]gitConfigOverride, 0, len(safeGitStaticOverrides)+len(opts.ExtraOverrides))
	overrides = append(overrides, safeGitStaticOverrides...)
	overrides = append(overrides, opts.ExtraOverrides...)

	env := make([]string, 0, len(base)+8+1+len(overrides)*2)
	for _, kv := range base {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch {
		case key == "GIT_CONFIG",
			key == "GIT_CONFIG_NOSYSTEM",
			key == "GIT_CONFIG_GLOBAL",
			key == "GIT_CONFIG_SYSTEM",
			key == "GIT_ATTR_NOSYSTEM",
			key == "GIT_CONFIG_PARAMETERS",
			key == "GIT_CONFIG_COUNT",
			key == "GIT_EXTERNAL_DIFF",
			key == "GIT_PAGER",
			key == "GIT_SSH",
			key == "GIT_SSH_COMMAND",
			key == "GIT_ASKPASS",
			key == "SSH_ASKPASS",
			key == "GIT_PROXY_COMMAND",
			key == "GIT_EDITOR",
			key == "GIT_SEQUENCE_EDITOR",
			key == "GIT_TERMINAL_PROMPT",
			key == "GIT_DIR",
			key == "GIT_COMMON_DIR",
			key == "GIT_WORK_TREE",
			key == "GIT_OBJECT_DIRECTORY",
			key == "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			key == "GIT_INDEX_FILE",
			key == "GIT_NO_LAZY_FETCH",
			strings.HasPrefix(key, "GIT_CONFIG_KEY_"),
			strings.HasPrefix(key, "GIT_CONFIG_VALUE_"):
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	if opts.NoLazyFetch {
		env = append(env, "GIT_NO_LAZY_FETCH=1")
	}
	if opts.GitDir != "" {
		env = append(env, "GIT_DIR="+opts.GitDir)
	}
	if opts.CommonDir != "" {
		env = append(env, "GIT_COMMON_DIR="+opts.CommonDir)
	}
	if opts.WorkTree != "" {
		env = append(env, "GIT_WORK_TREE="+opts.WorkTree)
	}
	env = append(env, formatGitConfigEnv(overrides)...)
	return env
}

func gitSubcommandIndex(args []string) (int, string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-c", arg == "-C", arg == "--git-dir", arg == "--work-tree", arg == "--namespace", arg == "--super-prefix":
			i++
		case strings.HasPrefix(arg, "-"):
			continue
		default:
			return i, arg
		}
	}
	return -1, ""
}

func parseNullSeparatedGitConfigKeys(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "\x00")
	keys := make([]string, 0, len(parts))
	for _, key := range parts {
		if key == "" {
			continue
		}
		keys = append(keys, key)
	}
	return keys
}

func listGitConfigKeys(ctx context.Context, dir string, configFile string, opts gitRunOptions) ([]string, error) {
	var args []string
	runDir := dir
	envOpts := gitEnvOptions{NoLazyFetch: opts.NoLazyFetch}
	if configFile != "" {
		args = gitArgsNoHooks("config", "--file", configFile, "--includes", "--list", "--name-only", "-z")
		runDir = filepath.Dir(configFile)
	} else {
		args = gitArgsNoHooks("config", "--includes", "--list", "--name-only", "-z")
		if opts.Pinned != nil {
			envOpts.GitDir = opts.Pinned.GitDir
			envOpts.CommonDir = opts.Pinned.CommonDir
			envOpts.WorkTree = opts.Pinned.WorkTree
		}
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := runProcess(ctx, "git", args, processOptions{
		Dir:    runDir,
		Env:    buildSafeGitEnv(envOpts),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText != "" {
			return nil, fmt.Errorf("enumerate git config keys: %w: %s", err, errText)
		}
		return nil, fmt.Errorf("enumerate git config keys: %w", err)
	}
	return parseNullSeparatedGitConfigKeys(stdout.String()), nil
}

func discoverSubmoduleConfigFiles(ctx context.Context, dir string, opts gitRunOptions) ([]string, error) {
	if opts.Pinned != nil && strings.TrimSpace(opts.Pinned.CommonDir) != "" {
		return discoverSubmoduleConfigFilesFromCommonDir(opts.Pinned.CommonDir)
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := runProcess(ctx, "git", gitArgsNoHooks("rev-parse", "--path-format=absolute", "--git-common-dir"), processOptions{
		Dir:    dir,
		Env:    buildSafeGitEnv(gitEnvOptions{NoLazyFetch: opts.NoLazyFetch}),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		errText := strings.TrimSpace(stderr.String())
		if strings.Contains(strings.ToLower(errText), "not a git repository") {
			return nil, nil
		}
		if errText != "" {
			return nil, fmt.Errorf("resolve git common dir for submodule hardening: %w: %s", err, errText)
		}
		return nil, fmt.Errorf("resolve git common dir for submodule hardening: %w", err)
	}
	commonDir := strings.TrimSpace(stdout.String())
	if commonDir == "" {
		return nil, nil
	}
	return discoverSubmoduleConfigFilesFromCommonDir(commonDir)
}

func discoverSubmoduleConfigFilesFromCommonDir(commonDir string) ([]string, error) {
	configs, err := walkSubmoduleConfigFiles(filepath.Join(commonDir, "modules"))
	if err != nil {
		return nil, err
	}
	worktreesDir := filepath.Join(commonDir, "worktrees")
	wtInfo, wtErr := os.Lstat(worktreesDir)
	if wtErr != nil {
		if errors.Is(wtErr, os.ErrNotExist) {
			return configs, nil
		}
		return nil, fmt.Errorf("inspect worktrees directory %s: %w", worktreesDir, wtErr)
	}
	if wtInfo.Mode()&os.ModeSymlink == 0 && wtInfo.IsDir() {
		entries, readErr := os.ReadDir(worktreesDir)
		if readErr != nil {
			return nil, fmt.Errorf("read worktrees directory %s: %w", worktreesDir, readErr)
		}
		for _, entry := range entries {
			if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
				continue
			}
			wtConfigs, subErr := walkSubmoduleConfigFiles(filepath.Join(worktreesDir, entry.Name(), "modules"))
			if subErr != nil {
				return nil, subErr
			}
			configs = append(configs, wtConfigs...)
		}
	}
	sort.Strings(configs)
	return configs, nil
}

// walkSubmoduleConfigFiles finds all regular `config` and `config.worktree`
// files under `<modulesDir>/**` without following any symlinks.
func walkSubmoduleConfigFiles(modulesDir string) ([]string, error) {
	info, err := os.Lstat(modulesDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("inspect submodule modules directory %s: %w", modulesDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, nil
	}

	var configs []string
	var walk func(cur string) error
	walk = func(cur string) error {
		entries, readErr := os.ReadDir(cur)
		if readErr != nil {
			return fmt.Errorf("read submodule modules directory %s: %w", cur, readErr)
		}
		hasConfig := false
		for _, entry := range entries {
			name := entry.Name()
			if (name == "config" || name == "config.worktree") && entry.Type()&os.ModeSymlink == 0 && entry.Type().IsRegular() {
				configs = append(configs, filepath.Join(cur, name))
				hasConfig = true
			}
		}
		for _, entry := range entries {
			if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
				continue
			}
			if hasConfig {
				if _, skip := submoduleGitInternalDirs[entry.Name()]; skip {
					continue
				}
			}
			if err := walk(filepath.Join(cur, entry.Name())); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(modulesDir); err != nil {
		return nil, err
	}
	sort.Strings(configs)
	return configs, nil
}

func collectUnsafeGitConfigOverrides(allKeys []string) []gitConfigOverride {
	seen := make(map[string]struct{}, len(allKeys))
	keys := make([]string, 0, len(allKeys))
	for _, key := range allKeys {
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var overrides []gitConfigOverride
	seenHooks := make(map[string]struct{})
	for _, key := range keys {
		firstDot := strings.IndexByte(key, '.')
		lastDot := strings.LastIndexByte(key, '.')
		if firstDot <= 0 || lastDot <= firstDot {
			continue
		}
		section := strings.ToLower(key[:firstDot])
		varName := strings.ToLower(key[lastDot+1:])
		switch section {
		case "filter":
			switch varName {
			case "clean", "smudge", "process":
				overrides = append(overrides, gitConfigOverride{Key: key, Value: ""})
			case "required":
				overrides = append(overrides, gitConfigOverride{Key: key, Value: "false"})
			}
		case "diff":
			if varName == "command" || varName == "textconv" {
				overrides = append(overrides, gitConfigOverride{Key: key, Value: "false"})
			}
		case "merge":
			if varName == "driver" {
				overrides = append(overrides, gitConfigOverride{Key: key, Value: "false"})
			}
		case "hook":
			hookName := key[firstDot+1 : lastDot]
			if _, dup := seenHooks[hookName]; dup {
				continue
			}
			seenHooks[hookName] = struct{}{}
			prefix := "hook." + hookName + "."
			overrides = append(overrides,
				gitConfigOverride{Key: prefix + "command", Value: ""},
				gitConfigOverride{Key: prefix + "enabled", Value: "false"},
				gitConfigOverride{Key: prefix + "event", Value: ""},
			)
		}
	}
	return overrides
}

// repoUnsafeConfigOverrides inspects a repository's effective local config keys
// (following [include]/[includeIf]) and any submodule configs under
// `<gitCommonDir>/modules/**` and `<gitCommonDir>/worktrees/*/modules/**`,
// returning GIT_CONFIG_* overrides that neutralize attacker-controlled filter,
// diff driver, merge driver, or Git 2.52+ config hook commands.
// Fails closed if any repository or submodule config cannot be parsed.
func repoUnsafeConfigOverrides(ctx context.Context, dir string, opts gitRunOptions) ([]gitConfigOverride, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}
	allKeys, err := listGitConfigKeys(ctx, dir, "", opts)
	if err != nil {
		return nil, err
	}
	subConfigs, err := discoverSubmoduleConfigFiles(ctx, dir, opts)
	if err != nil {
		return nil, err
	}
	for _, subCfg := range subConfigs {
		subKeys, subErr := listGitConfigKeys(ctx, "", subCfg, opts)
		if subErr != nil {
			return nil, fmt.Errorf("submodule config %s: %w", subCfg, subErr)
		}
		allKeys = append(allKeys, subKeys...)
	}
	return collectUnsafeGitConfigOverrides(allKeys), nil
}

func safeGitArgs(subIdx int, sub string, args ...string) []string {
	out := make([]string, 0, len(safeGitStaticOverrides)*2+len(args)+2)
	for _, ov := range safeGitStaticOverrides {
		out = append(out, "-c", ov.Key+"="+ov.Value)
	}
	if sub == "diff" && subIdx >= 0 {
		out = append(out, args[:subIdx+1]...)
		out = append(out, "--no-ext-diff", "--no-textconv")
		out = append(out, args[subIdx+1:]...)
		return out
	}
	out = append(out, args...)
	return out
}

func prepareSafeGitCommandWithOptions(ctx context.Context, dir string, opts gitRunOptions, args ...string) ([]string, []string, error) {
	subIdx, sub := gitSubcommandIndex(args)
	var extra []gitConfigOverride
	if strings.TrimSpace(dir) != "" && sub != "config" && sub != "init" && sub != "clone" {
		var err error
		extra, err = repoUnsafeConfigOverrides(ctx, dir, opts)
		if err != nil {
			return nil, nil, err
		}
	}
	envOpts := gitEnvOptions{
		ExtraOverrides: extra,
		NoLazyFetch:    opts.NoLazyFetch,
	}
	if opts.Pinned != nil {
		envOpts.GitDir = opts.Pinned.GitDir
		envOpts.CommonDir = opts.Pinned.CommonDir
		envOpts.WorkTree = opts.Pinned.WorkTree
	}
	return safeGitArgs(subIdx, sub, args...), buildSafeGitEnv(envOpts), nil
}

func runGitCaptureWithOptions(ctx context.Context, dir string, opts gitRunOptions, args ...string) (string, string, error) {
	cmdArgs, cmdEnv, err := prepareSafeGitCommandWithOptions(ctx, dir, opts, args...)
	if err != nil {
		return "", "", err
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err = runProcess(ctx, "git", cmdArgs, processOptions{
		Dir:    dir,
		Env:    cmdEnv,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), err
}

func runGitWithOptions(ctx context.Context, dir string, opts gitRunOptions, args ...string) (string, error) {
	stdout, stderr, err := runGitCaptureWithOptions(ctx, dir, opts, args...)
	if err != nil {
		if stderr != "" {
			return "", fmt.Errorf("git command failed: %w: %s", err, stderr)
		}
		return "", fmt.Errorf("git command failed: %w", err)
	}
	return stdout, nil
}

func runGitRawWithOptions(ctx context.Context, dir string, opts gitRunOptions, args ...string) (string, error) {
	cmdArgs, cmdEnv, err := prepareSafeGitCommandWithOptions(ctx, dir, opts, args...)
	if err != nil {
		return "", fmt.Errorf("git command failed: %w", err)
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err = runProcess(ctx, "git", cmdArgs, processOptions{
		Dir:    dir,
		Env:    cmdEnv,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText != "" {
			return "", fmt.Errorf("git command failed: %w: %s", err, errText)
		}
		return "", fmt.Errorf("git command failed: %w", err)
	}
	return stdout.String(), nil
}

func (p pinnedSessionGit) runOptions() gitRunOptions {
	pinnedCopy := p
	return gitRunOptions{
		NoLazyFetch: true,
		Pinned:      &pinnedCopy,
	}
}

func (p pinnedSessionGit) runCapture(ctx context.Context, args ...string) (string, string, error) {
	return runGitCaptureWithOptions(ctx, p.WorkTree, p.runOptions(), args...)
}

func (p pinnedSessionGit) run(ctx context.Context, args ...string) (string, error) {
	return runGitWithOptions(ctx, p.WorkTree, p.runOptions(), args...)
}

func (p pinnedSessionGit) runRaw(ctx context.Context, args ...string) (string, error) {
	return runGitRawWithOptions(ctx, p.WorkTree, p.runOptions(), args...)
}

func (p pinnedSessionGit) branchExists(ctx context.Context, branch string) bool {
	_, _, err := p.runCapture(ctx, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

func (p pinnedSessionGit) resolveCommit(ctx context.Context, ref string) (string, error) {
	target := strings.TrimSpace(ref)
	if target == "" {
		target = "HEAD"
	}
	out, err := p.run(ctx, "rev-parse", "--verify", target+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve git ref %q in %s: %w", target, p.WorkTree, err)
	}
	return strings.TrimSpace(out), nil
}

func (p pinnedSessionGit) aheadBehind(ctx context.Context, ref string) (behind int, ahead int, ok bool) {
	out, err := p.run(ctx, "rev-list", "--left-right", "--count", ref+"...HEAD")
	if err != nil {
		return 0, 0, false
	}
	return parseAheadBehindOutput(out)
}

func (p pinnedSessionGit) indexPath(ctx context.Context) (string, error) {
	out, err := p.run(ctx, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return "", fmt.Errorf("resolve git index path for %s: %w", p.WorkTree, err)
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return "", fmt.Errorf("git returned empty index path for %s", p.WorkTree)
	}
	if !filepath.IsAbs(trimmed) {
		trimmed = filepath.Join(p.WorkTree, trimmed)
	}
	return filepath.Clean(trimmed), nil
}

func runGitCapture(ctx context.Context, dir string, args ...string) (string, string, error) {
	return runGitCaptureWithOptions(ctx, dir, gitRunOptions{}, args...)
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	return runGitWithOptions(ctx, dir, gitRunOptions{}, args...)
}

// runGitRaw executes git with host hooks and untrusted repo execution disabled
// and returns stdout untouched (preserving leading whitespace and NUL bytes
// needed by porcelain/diff parsers).
func runGitRaw(ctx context.Context, dir string, args ...string) (string, error) {
	return runGitRawWithOptions(ctx, dir, gitRunOptions{}, args...)
}

func gitTopLevel(ctx context.Context, dir string) (string, bool, error) {
	stdout, stderr, err := runGitCapture(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		lower := strings.ToLower(stderr)
		if strings.Contains(lower, "not a git repository") {
			return "", false, nil
		}
		return "", false, fmt.Errorf("detect git repository for %s: %w: %s", dir, err, stderr)
	}
	absRoot, err := filepath.Abs(strings.TrimSpace(stdout))
	if err != nil {
		return "", false, fmt.Errorf("resolve git root %s: %w", stdout, err)
	}
	canonical, err := evalSymlinksOrAbs(absRoot)
	if err != nil {
		return "", false, err
	}
	return canonical, true, nil
}

func gitCommonDir(ctx context.Context, repoPath string) (string, error) {
	out, err := runGit(ctx, repoPath, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("resolve git common dir for %s: %w", repoPath, err)
	}
	return evalSymlinksOrAbs(strings.TrimSpace(out))
}

func expectedCommonGitDirForRepo(ctx context.Context, isolation string, repo attachedRepo) string {
	if strings.TrimSpace(isolation) == isolationPrivate {
		return ""
	}
	if gd := strings.TrimSpace(repo.GitDir); gd != "" {
		return gd
	}
	if src := strings.TrimSpace(repo.SourcePath); src != "" {
		if common, err := gitCommonDir(ctx, src); err == nil {
			return common
		}
	}
	return ""
}

func validateSessionRepoGitBoundary(ctx context.Context, session sessionRecord, repo attachedRepo) error {
	_, err := resolveValidatedSessionRepoGit(ctx, session, repo)
	return err
}

func resolveValidatedSessionRepoGit(ctx context.Context, session sessionRecord, repo attachedRepo) (pinnedSessionGit, error) {
	wtPath := repo.WorktreePath
	if strings.TrimSpace(session.RepoPath) != "" && strings.TrimSpace(wtPath) != "" {
		canonicalRoot, rel, err := resolveSessionWorktreeRel(session.RepoPath, wtPath)
		if err != nil {
			return pinnedSessionGit{}, err
		}
		if rel == "." {
			wtPath = canonicalRoot
		} else {
			wtPath = filepath.Join(canonicalRoot, rel)
		}
	}
	iso := effectiveSessionIsolationMode(session)
	expectedCommon := expectedCommonGitDirForRepo(ctx, iso, repo)
	return resolveValidatedWorktreeGit(ctx, iso, wtPath, expectedCommon)
}

func resolveValidatedWorktreeGitDir(ctx context.Context, isolation string, worktreePath string, expectedCommonGitDir string) (string, error) {
	pinned, err := resolveValidatedWorktreeGit(ctx, isolation, worktreePath, expectedCommonGitDir)
	if err != nil {
		return "", err
	}
	return pinned.GitDir, nil
}

func parseGitRevParseTriple(rawOut string, label string, target string) (string, string, string, error) {
	lines := strings.Split(strings.TrimSpace(rawOut), "\n")
	if len(lines) != 3 {
		return "", "", "", fmt.Errorf("unexpected git rev-parse output for %s %s", label, target)
	}
	return filepath.Clean(strings.TrimSpace(lines[0])),
		filepath.Clean(strings.TrimSpace(lines[1])),
		filepath.Clean(strings.TrimSpace(lines[2])),
		nil
}

// validatePrivateGitDirTree walks canonicalGitDir via an FD-pinned *os.Root,
// rejecting any symlink, any non-regular/non-directory entry (such as a FIFO,
// socket, or device), and objects/info/alternates or objects/info/http-alternates.
func validatePrivateGitDirTree(canonicalGitDir string) error {
	gitRoot, err := openRealDirRoot(canonicalGitDir, "private git directory")
	if err != nil {
		return err
	}
	defer func() { _ = gitRoot.Close() }()
	return validatePrivateGitDirRoot(gitRoot, "")
}

func validatePrivateGitDirRoot(curRoot *os.Root, relDir string) error {
	entries, err := readDirInRoot(curRoot)
	if err != nil {
		return fmt.Errorf("read private git metadata directory %q: %w", relDir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if err := validateRootEntryName(name); err != nil {
			return err
		}
		info, lstatErr := curRoot.Lstat(name)
		if lstatErr != nil {
			return fmt.Errorf("stat private git metadata %q: %w", joinSyncRel(relDir, name), lstatErr)
		}
		childRel := joinSyncRel(relDir, name)
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("private git metadata %q must not be a symlink", childRel)
		}
		if childRel == "objects/info/alternates" || childRel == "objects/info/http-alternates" {
			return fmt.Errorf("private git metadata must not contain %s", childRel)
		}
		switch {
		case info.IsDir():
			childRoot, openErr := curRoot.OpenRoot(name)
			if openErr != nil {
				return fmt.Errorf("open private git metadata directory %q: %w", childRel, openErr)
			}
			walkErr := validatePrivateGitDirRoot(childRoot, childRel)
			_ = childRoot.Close()
			if walkErr != nil {
				return walkErr
			}
		case info.Mode().IsRegular():
			continue
		default:
			return fmt.Errorf("private git metadata %q must be a regular file or directory", childRel)
		}
	}
	return nil
}

// validateWorktreeGitDirBackPointer verifies that <canonicalGitDir>/gitdir is a
// regular non-symlink file whose canonical target equals <canonicalWT>/.git.
func validateWorktreeGitDirBackPointer(canonicalGitDir string, canonicalWT string) error {
	gitDirRoot, err := openRealDirRoot(canonicalGitDir, "worktree git directory")
	if err != nil {
		return err
	}
	defer func() { _ = gitDirRoot.Close() }()

	info, err := gitDirRoot.Lstat("gitdir")
	if err != nil {
		return fmt.Errorf("stat worktree back-pointer %s/gitdir: %w", canonicalGitDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("worktree back-pointer %s/gitdir must not be a symlink", canonicalGitDir)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("worktree back-pointer %s/gitdir must be a regular file", canonicalGitDir)
	}
	rawBytes, err := readRegularFileInRoot(gitDirRoot, "gitdir")
	if err != nil {
		return fmt.Errorf("read worktree back-pointer %s/gitdir: %w", canonicalGitDir, err)
	}
	rawTarget := strings.TrimSpace(string(rawBytes))
	if rawTarget == "" {
		return fmt.Errorf("worktree back-pointer %s/gitdir is empty", canonicalGitDir)
	}
	if !filepath.IsAbs(rawTarget) {
		rawTarget = filepath.Join(canonicalGitDir, rawTarget)
	}
	canonicalBackPtr, err := filepath.EvalSymlinks(filepath.Clean(rawTarget))
	if err != nil {
		return fmt.Errorf("resolve worktree back-pointer %s/gitdir (%q): %w", canonicalGitDir, rawTarget, err)
	}
	expectedGitEntry := filepath.Join(canonicalWT, ".git")
	if canonicalBackPtr != expectedGitEntry {
		return fmt.Errorf("worktree back-pointer %s/gitdir resolves to %s, want %s", canonicalGitDir, canonicalBackPtr, expectedGitEntry)
	}
	return nil
}

// resolveValidatedWorktreeGit verifies that worktreePath's .git metadata has
// not been tampered with to redirect host-side Git operations to an unrelated
// repository (e.g. replacing a private .git directory with a gitdir: file or
// symlink, planting symlinks or alternates inside private .git, setting
// core.worktree to another directory, pointing a worktree .git file outside
// <expectedCommonGitDir>/worktrees or to a sibling worktree, or smuggling an
// external commondir). It returns the canonical pinned Git paths.
func resolveValidatedWorktreeGit(ctx context.Context, isolation string, worktreePath string, expectedCommonGitDir string) (pinnedSessionGit, error) {
	cleanWT := filepath.Clean(strings.TrimSpace(worktreePath))
	if cleanWT == "" || cleanWT == "." {
		return pinnedSessionGit{}, errors.New("worktree path is required")
	}
	wtInfo, err := os.Lstat(cleanWT)
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("stat worktree %s: %w", cleanWT, err)
	}
	if wtInfo.Mode()&os.ModeSymlink != 0 || !wtInfo.IsDir() {
		return pinnedSessionGit{}, fmt.Errorf("worktree %s must be a real directory", cleanWT)
	}
	canonicalWT, err := filepath.EvalSymlinks(cleanWT)
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("resolve canonical worktree %s: %w", cleanWT, err)
	}

	gitEntry := filepath.Join(cleanWT, ".git")
	gitInfo, err := os.Lstat(gitEntry)
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("stat git entry %s: %w", gitEntry, err)
	}
	if gitInfo.Mode()&os.ModeSymlink != 0 {
		return pinnedSessionGit{}, fmt.Errorf("git entry %s must not be a symlink", gitEntry)
	}

	iso := strings.TrimSpace(isolation)
	if iso == "" {
		iso = isolationWorktree
	}

	if iso == isolationPrivate {
		if !gitInfo.IsDir() {
			return pinnedSessionGit{}, fmt.Errorf("private repo %s .git entry must be a directory", cleanWT)
		}
		expectedGitDir := filepath.Join(canonicalWT, ".git")
		if err := validatePrivateGitDirTree(expectedGitDir); err != nil {
			return pinnedSessionGit{}, fmt.Errorf("validate private git metadata for %s: %w", cleanWT, err)
		}
		rawOut, err := runGitWithOptions(ctx, canonicalWT, gitRunOptions{NoLazyFetch: true}, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir", "--show-toplevel")
		if err != nil {
			return pinnedSessionGit{}, fmt.Errorf("resolve git dir for private repo %s: %w", cleanWT, err)
		}
		rawGitDir, rawCommonDir, rawTopLevel, err := parseGitRevParseTriple(rawOut, "private repo", cleanWT)
		if err != nil {
			return pinnedSessionGit{}, err
		}
		canonicalGitDir, err := filepath.EvalSymlinks(rawGitDir)
		if err != nil {
			return pinnedSessionGit{}, fmt.Errorf("resolve canonical git dir for private repo %s: %w", cleanWT, err)
		}
		canonicalCommonDir, err := filepath.EvalSymlinks(rawCommonDir)
		if err != nil {
			return pinnedSessionGit{}, fmt.Errorf("resolve canonical git common dir for private repo %s: %w", cleanWT, err)
		}
		canonicalTopLevel, err := filepath.EvalSymlinks(rawTopLevel)
		if err != nil {
			return pinnedSessionGit{}, fmt.Errorf("resolve canonical worktree toplevel for private repo %s: %w", cleanWT, err)
		}
		if canonicalGitDir != expectedGitDir || canonicalCommonDir != expectedGitDir {
			return pinnedSessionGit{}, fmt.Errorf("private repo %s git dir (%s / %s) escapes expected %s", cleanWT, canonicalGitDir, canonicalCommonDir, expectedGitDir)
		}
		if canonicalTopLevel != canonicalWT {
			return pinnedSessionGit{}, fmt.Errorf("private repo %s toplevel %s does not match expected %s", cleanWT, canonicalTopLevel, canonicalWT)
		}
		return pinnedSessionGit{
			WorkTree:  canonicalWT,
			GitDir:    canonicalGitDir,
			CommonDir: canonicalCommonDir,
		}, nil
	}

	if !gitInfo.Mode().IsRegular() {
		return pinnedSessionGit{}, fmt.Errorf("worktree %s .git entry must be a regular file", cleanWT)
	}
	if strings.TrimSpace(expectedCommonGitDir) == "" {
		return pinnedSessionGit{}, fmt.Errorf("worktree %s requires an expected common git directory", cleanWT)
	}
	rawOut, err := runGitWithOptions(ctx, canonicalWT, gitRunOptions{NoLazyFetch: true}, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir", "--show-toplevel")
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("resolve git dir for worktree %s: %w", cleanWT, err)
	}
	resolvedGitDir, rawCommonDir, rawTopLevel, err := parseGitRevParseTriple(rawOut, "worktree", cleanWT)
	if err != nil {
		return pinnedSessionGit{}, err
	}
	gitDirInfo, err := os.Lstat(resolvedGitDir)
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("stat resolved git dir %s for worktree %s: %w", resolvedGitDir, cleanWT, err)
	}
	if gitDirInfo.Mode()&os.ModeSymlink != 0 || !gitDirInfo.IsDir() {
		return pinnedSessionGit{}, fmt.Errorf("resolved git dir %s for worktree %s must be a real directory", resolvedGitDir, cleanWT)
	}
	canonicalGitDir, err := filepath.EvalSymlinks(resolvedGitDir)
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("resolve canonical git dir %s for worktree %s: %w", resolvedGitDir, cleanWT, err)
	}
	canonicalActualCommon, err := filepath.EvalSymlinks(rawCommonDir)
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("resolve canonical git common dir for worktree %s: %w", cleanWT, err)
	}
	canonicalTopLevel, err := filepath.EvalSymlinks(rawTopLevel)
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("resolve canonical toplevel for worktree %s: %w", cleanWT, err)
	}
	if canonicalTopLevel != canonicalWT {
		return pinnedSessionGit{}, fmt.Errorf("worktree %s toplevel %s does not match expected %s", cleanWT, canonicalTopLevel, canonicalWT)
	}
	canonicalExpectedCommon, err := filepath.EvalSymlinks(filepath.Clean(strings.TrimSpace(expectedCommonGitDir)))
	if err != nil {
		return pinnedSessionGit{}, fmt.Errorf("resolve expected common git dir %s: %w", expectedCommonGitDir, err)
	}
	if canonicalActualCommon != canonicalExpectedCommon {
		return pinnedSessionGit{}, fmt.Errorf("worktree %s git common dir %s does not match expected %s", cleanWT, canonicalActualCommon, canonicalExpectedCommon)
	}
	worktreesDir := filepath.Join(canonicalExpectedCommon, "worktrees")
	rel, err := filepath.Rel(worktreesDir, canonicalGitDir)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return pinnedSessionGit{}, fmt.Errorf("worktree %s git dir %s is outside expected worktrees directory %s", cleanWT, canonicalGitDir, worktreesDir)
	}
	if err := validateWorktreeGitDirBackPointer(canonicalGitDir, canonicalWT); err != nil {
		return pinnedSessionGit{}, fmt.Errorf("validate worktree %s back-pointer: %w", cleanWT, err)
	}
	return pinnedSessionGit{
		WorkTree:  canonicalWT,
		GitDir:    canonicalGitDir,
		CommonDir: canonicalActualCommon,
	}, nil
}

// openValidatedGitIndexRoot verifies that pinned's Git index path is the direct
// child "index" of pinned.GitDir, opens pinned.GitDir as an *os.Root, and
// rejects any non-regular or symlinked "index" entry.
func openValidatedGitIndexRoot(ctx context.Context, pinned pinnedSessionGit) (*os.Root, bool, error) {
	idxPath, err := pinned.indexPath(ctx)
	if err != nil {
		return nil, false, err
	}
	if filepath.Base(idxPath) != "index" {
		return nil, false, fmt.Errorf("git index path %s for %s is not named index", idxPath, pinned.WorkTree)
	}
	canonicalIdxParent, err := filepath.EvalSymlinks(filepath.Dir(idxPath))
	if err != nil {
		return nil, false, fmt.Errorf("resolve git index parent for %s: %w", pinned.WorkTree, err)
	}
	if canonicalIdxParent != pinned.GitDir {
		return nil, false, fmt.Errorf("git index path %s escapes validated git dir %s", idxPath, pinned.GitDir)
	}
	gitRoot, err := openRealDirRoot(pinned.GitDir, "git directory")
	if err != nil {
		return nil, false, err
	}
	info, lstatErr := gitRoot.Lstat("index")
	if errors.Is(lstatErr, os.ErrNotExist) {
		return gitRoot, false, nil
	}
	if lstatErr != nil {
		_ = gitRoot.Close()
		return nil, false, fmt.Errorf("lstat git index in %s: %w", pinned.GitDir, lstatErr)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		_ = gitRoot.Close()
		return nil, false, fmt.Errorf("git index %s must not be a symlink", idxPath)
	}
	if !info.Mode().IsRegular() {
		_ = gitRoot.Close()
		return nil, false, fmt.Errorf("git index %s must be a regular file", idxPath)
	}
	return gitRoot, true, nil
}

func gitBranchExists(ctx context.Context, repoPath string, branch string) bool {
	_, _, err := runGitCapture(ctx, repoPath, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	return err == nil
}

func gitResolveCommit(ctx context.Context, repoPath string, ref string) (string, error) {
	target := strings.TrimSpace(ref)
	if target == "" {
		target = "HEAD"
	}
	out, err := runGit(ctx, repoPath, "rev-parse", "--verify", target+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve git ref %q in %s: %w", target, repoPath, err)
	}
	return strings.TrimSpace(out), nil
}

func createLinkedWorktree(ctx context.Context, repoName string, sourceRepo string, worktreePath string, branch string, baseRef string) (attachedRepo, error) {
	canonicalSource, err := evalSymlinksOrAbs(sourceRepo)
	if err != nil {
		return attachedRepo{}, fmt.Errorf("resolve source repo %s: %w", sourceRepo, err)
	}
	gitDir, err := gitCommonDir(ctx, canonicalSource)
	if err != nil {
		return attachedRepo{}, err
	}
	if err := rejectSymlinkPathOrParent(worktreePath); err != nil {
		return attachedRepo{}, fmt.Errorf("refuse worktree path %s: %w", worktreePath, err)
	}
	parentDir := filepath.Dir(worktreePath)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return attachedRepo{}, fmt.Errorf("create worktree parent %s: %w", parentDir, err)
	}
	canonicalParent, err := evalSymlinksOrAbs(parentDir)
	if err != nil {
		return attachedRepo{}, err
	}
	canonicalWorktree := filepath.Join(canonicalParent, filepath.Base(worktreePath))
	if err := rejectSymlinkPathOrParent(canonicalWorktree); err != nil {
		return attachedRepo{}, fmt.Errorf("refuse worktree path %s: %w", canonicalWorktree, err)
	}

	var baseCommit string
	var args []string
	var branchCreated bool
	trimmedBase := strings.TrimSpace(baseRef)
	if gitBranchExists(ctx, canonicalSource, branch) {
		branchCommit, err := gitResolveCommit(ctx, canonicalSource, "refs/heads/"+branch)
		if err != nil {
			return attachedRepo{}, err
		}
		if trimmedBase != "" {
			resolvedBase, err := gitResolveCommit(ctx, canonicalSource, trimmedBase)
			if err != nil {
				return attachedRepo{}, err
			}
			if branchCommit != resolvedBase {
				return attachedRepo{}, newCLIError(
					ExitConflict,
					ErrCodeConflict,
					fmt.Sprintf(
						"branch %q already exists at %s, which conflicts with --base %q (%s)",
						branch,
						shortCommitSHA(branchCommit),
						trimmedBase,
						shortCommitSHA(resolvedBase),
					),
					nil,
				)
			}
		}
		baseCommit = branchCommit
		args = []string{"worktree", "add", "--lock", "--reason", "managed by work", canonicalWorktree, branch}
	} else {
		baseCommit, err = gitResolveCommit(ctx, canonicalSource, trimmedBase)
		if err != nil {
			return attachedRepo{}, err
		}
		args = []string{"worktree", "add", "--lock", "--reason", "managed by work", "-b", branch, canonicalWorktree, baseCommit}
		branchCreated = true
	}
	if _, err := runGit(ctx, canonicalSource, args...); err != nil {
		return attachedRepo{}, fmt.Errorf("create git worktree for %s at %s: %w", canonicalSource, canonicalWorktree, err)
	}
	return attachedRepo{
		Name:          repoName,
		SourcePath:    canonicalSource,
		WorktreePath:  canonicalWorktree,
		Branch:        branch,
		BranchCreated: boolPtr(branchCreated),
		BaseCommit:    baseCommit,
		GitDir:        gitDir,
	}, nil
}

// resolveStagedWorktreeAdminDir reads the host-private staged worktree's .git
// pointer file before it is moved into the live workspace, verifies the admin
// directory sits inside <expectedCommonGitDir>/worktrees, and ensures the .git
// file uses an absolute gitdir path so moving the worktree preserves the link.
func resolveStagedWorktreeAdminDir(stageWorktreePath string, expectedCommonGitDir string) (string, error) {
	stageRoot, err := openRealDirRoot(stageWorktreePath, "staged worktree")
	if err != nil {
		return "", err
	}
	defer func() { _ = stageRoot.Close() }()

	raw, err := readRegularFileInRoot(stageRoot, ".git")
	if err != nil {
		return "", fmt.Errorf("read staged worktree .git: %w", err)
	}
	line := strings.TrimSpace(string(raw))
	rawTarget, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return "", fmt.Errorf("staged worktree .git has unexpected format %q", line)
	}
	target := strings.TrimSpace(rawTarget)
	if target == "" {
		return "", errors.New("staged worktree .git has empty gitdir")
	}
	wasRelative := !filepath.IsAbs(target)
	if wasRelative {
		target = filepath.Clean(filepath.Join(stageWorktreePath, target))
	}
	canonicalAdmin, err := validateRealDirRoot(target)
	if err != nil {
		return "", fmt.Errorf("resolve staged worktree admin dir %s: %w", target, err)
	}
	canonicalCommon, err := validateRealDirRoot(expectedCommonGitDir)
	if err != nil {
		return "", fmt.Errorf("resolve common git dir %s: %w", expectedCommonGitDir, err)
	}
	worktreesDir := filepath.Join(canonicalCommon, "worktrees")
	rel, err := filepath.Rel(worktreesDir, canonicalAdmin)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("staged worktree admin dir %s is outside %s", canonicalAdmin, worktreesDir)
	}
	if wasRelative {
		if err := atomicWriteFileInRoot(stageRoot, ".git", []byte("gitdir: "+canonicalAdmin+"\n"), 0o644); err != nil {
			return "", fmt.Errorf("normalize staged worktree .git pointer: %w", err)
		}
	}
	return canonicalAdmin, nil
}

// updateWorktreeAdminGitDir atomically updates <adminDir>/gitdir to point at
// <finalWorktreePath>/.git after moving a staged linked worktree into place.
func updateWorktreeAdminGitDir(adminDir string, finalWorktreePath string) error {
	adminRoot, err := openRealDirRoot(adminDir, "worktree admin directory")
	if err != nil {
		return err
	}
	defer func() { _ = adminRoot.Close() }()
	gitFileTarget := filepath.Join(filepath.Clean(finalWorktreePath), ".git") + "\n"
	if err := atomicWriteFileInRoot(adminRoot, "gitdir", []byte(gitFileTarget), 0o644); err != nil {
		return fmt.Errorf("update worktree gitdir back-pointer in %s: %w", adminDir, err)
	}
	return nil
}

func removeLinkedWorktree(ctx context.Context, sourceRepo string, worktreePath string) error {
	return removeLinkedWorktreeInRoot(ctx, sourceRepo, "", worktreePath)
}

func removeLinkedWorktreeInRoot(ctx context.Context, sourceRepo string, sessionRoot string, worktreePath string) error {
	cleanSource := strings.TrimSpace(sourceRepo)
	trimmedWT := strings.TrimSpace(worktreePath)
	if cleanSource == "" || trimmedWT == "" {
		return nil
	}
	cleanWT := filepath.Clean(trimmedWT)

	var canonicalRoot string
	var relPath string
	if strings.TrimSpace(sessionRoot) != "" {
		var err error
		canonicalRoot, relPath, err = resolveSessionWorktreeRel(sessionRoot, cleanWT)
		if errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Stat(cleanSource); statErr == nil {
				unlockMissingWorktree(ctx, cleanSource, cleanWT)
				_, _ = runGit(ctx, cleanSource, "worktree", "prune")
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("refuse to remove worktree %s: %w", cleanWT, err)
		}
		if relPath == "." {
			cleanWT = canonicalRoot
		} else {
			cleanWT = filepath.Join(canonicalRoot, relPath)
		}
	} else if err := rejectSymlinkPathOrParent(cleanWT); err != nil {
		return fmt.Errorf("refuse to remove worktree %s: %w", cleanWT, err)
	}

	removeFallback := func() error {
		if canonicalRoot != "" && relPath != "" && relPath != "." {
			return removeAllInRootWithRetry(canonicalRoot, relPath)
		}
		return removeAllWithRetry(cleanWT)
	}

	if _, err := os.Stat(cleanSource); errors.Is(err, os.ErrNotExist) {
		return removeFallback()
	}
	// Unlock first so locked worktrees ("managed by work") can be removed cleanly.
	_, _ = runGit(ctx, cleanSource, "worktree", "unlock", cleanWT)
	_, err := runGit(ctx, cleanSource, "worktree", "remove", "--force", cleanWT)
	if err == nil {
		return nil
	}
	removeErr := removeFallback()
	_, pruneErr := runGit(ctx, cleanSource, "worktree", "prune")
	if removeErr == nil && pruneErr == nil {
		return nil
	}
	return errors.Join(err, removeErr, pruneErr)
}

func unlockMissingWorktree(ctx context.Context, sourceRepo string, worktreePath string) {
	if _, err := runGit(ctx, sourceRepo, "worktree", "unlock", worktreePath); err == nil {
		return
	}
	if canonical := canonicalizePathWithExistingAncestor(worktreePath); canonical != "" && canonical != worktreePath {
		_, _ = runGit(ctx, sourceRepo, "worktree", "unlock", canonical)
	}
}

func canonicalizePathWithExistingAncestor(target string) string {
	cleaned := filepath.Clean(strings.TrimSpace(target))
	if cleaned == "" {
		return ""
	}
	var tail []string
	cur := cleaned
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

const (
	repoStatusClean   = "clean"
	repoStatusDirty   = "dirty"
	repoStatusUnknown = "unknown"
)

type repoGitStatus struct {
	Name            string   `json:"name"`
	Branch          string   `json:"branch"`
	BaseCommit      string   `json:"base_commit,omitempty"`
	HeadCommit      string   `json:"head_commit,omitempty"`
	Status          string   `json:"status"`
	Dirty           bool     `json:"dirty"`
	Staged          int      `json:"staged"`
	Unstaged        int      `json:"unstaged"`
	Untracked       int      `json:"untracked"`
	Ahead           int      `json:"ahead"`
	Behind          int      `json:"behind"`
	ChangedFiles    []string `json:"changed_files"`
	InspectionError string   `json:"inspection_error,omitempty"`
}

const maxSubmoduleInspectionDepth = 8

func listGitlinkPaths(ctx context.Context, pinned pinnedSessionGit) ([]string, error) {
	raw, err := pinned.runRaw(ctx, "ls-files", "-s", "-z")
	if err != nil {
		return nil, fmt.Errorf("list gitlinks in %s: %w", pinned.WorkTree, err)
	}
	if raw == "" {
		return nil, nil
	}
	seen := make(map[string]struct{})
	var gitlinks []string
	for _, entry := range strings.Split(raw, "\x00") {
		if entry == "" {
			continue
		}
		meta, relPath, ok := strings.Cut(entry, "\t")
		if !ok || relPath == "" {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) == 0 || fields[0] != "160000" {
			continue
		}
		if _, dup := seen[relPath]; dup {
			continue
		}
		seen[relPath] = struct{}{}
		gitlinks = append(gitlinks, relPath)
	}
	sort.Strings(gitlinks)
	return gitlinks, nil
}

func isPathStrictlyUnderDir(parent string, candidate string) bool {
	rel, err := filepath.Rel(parent, candidate)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func isPathUnderSubmoduleModules(parentCommonDir string, candidate string) bool {
	if isPathStrictlyUnderDir(filepath.Join(parentCommonDir, "modules"), candidate) {
		return true
	}
	worktreesDir := filepath.Join(parentCommonDir, "worktrees")
	rel, err := filepath.Rel(worktreesDir, candidate)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	return len(parts) >= 3 && parts[0] != "" && parts[0] != "." && parts[0] != ".." && parts[1] == "modules"
}

func resolveValidatedSubmoduleGit(ctx context.Context, parentCommonDir string, subPath string) (pinnedSessionGit, bool, error) {
	canonicalSub, err := filepath.EvalSymlinks(filepath.Clean(subPath))
	if err != nil {
		return pinnedSessionGit{}, false, fmt.Errorf("resolve canonical submodule path %s: %w", subPath, err)
	}
	subRoot, err := openRealDirRoot(canonicalSub, "submodule directory")
	if err != nil {
		return pinnedSessionGit{}, false, err
	}
	gitInfo, lstatErr := subRoot.Lstat(".git")
	_ = subRoot.Close()
	if errors.Is(lstatErr, os.ErrNotExist) {
		return pinnedSessionGit{}, false, nil
	}
	if lstatErr != nil {
		return pinnedSessionGit{}, false, fmt.Errorf("stat submodule .git in %s: %w", canonicalSub, lstatErr)
	}
	if gitInfo.Mode()&os.ModeSymlink != 0 {
		return pinnedSessionGit{}, false, fmt.Errorf("submodule %s .git must not be a symlink", canonicalSub)
	}

	if gitInfo.IsDir() {
		expectedSubGitDir := filepath.Join(canonicalSub, ".git")
		if err := validatePrivateGitDirTree(expectedSubGitDir); err != nil {
			return pinnedSessionGit{}, false, fmt.Errorf("validate submodule git metadata for %s: %w", canonicalSub, err)
		}
		rawOut, err := runGitWithOptions(ctx, canonicalSub, gitRunOptions{NoLazyFetch: true}, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir", "--show-toplevel")
		if err != nil {
			return pinnedSessionGit{}, false, fmt.Errorf("resolve git dir for submodule %s: %w", canonicalSub, err)
		}
		rawGitDir, rawCommonDir, rawTopLevel, err := parseGitRevParseTriple(rawOut, "submodule", canonicalSub)
		if err != nil {
			return pinnedSessionGit{}, false, err
		}
		canonicalGitDir, err := filepath.EvalSymlinks(rawGitDir)
		if err != nil {
			return pinnedSessionGit{}, false, fmt.Errorf("resolve canonical git dir for submodule %s: %w", canonicalSub, err)
		}
		canonicalCommonDir, err := filepath.EvalSymlinks(rawCommonDir)
		if err != nil {
			return pinnedSessionGit{}, false, fmt.Errorf("resolve canonical git common dir for submodule %s: %w", canonicalSub, err)
		}
		canonicalTopLevel, err := filepath.EvalSymlinks(rawTopLevel)
		if err != nil {
			return pinnedSessionGit{}, false, fmt.Errorf("resolve canonical toplevel for submodule %s: %w", canonicalSub, err)
		}
		if canonicalGitDir != expectedSubGitDir || canonicalCommonDir != expectedSubGitDir {
			return pinnedSessionGit{}, false, fmt.Errorf("submodule %s git dir (%s / %s) escapes expected %s", canonicalSub, canonicalGitDir, canonicalCommonDir, expectedSubGitDir)
		}
		if canonicalTopLevel != canonicalSub {
			return pinnedSessionGit{}, false, fmt.Errorf("submodule %s toplevel %s does not match expected %s", canonicalSub, canonicalTopLevel, canonicalSub)
		}
		return pinnedSessionGit{
			WorkTree:  canonicalSub,
			GitDir:    canonicalGitDir,
			CommonDir: canonicalCommonDir,
		}, true, nil
	}

	if !gitInfo.Mode().IsRegular() {
		return pinnedSessionGit{}, false, fmt.Errorf("submodule %s .git must be a directory or regular file", canonicalSub)
	}
	rawOut, err := runGitWithOptions(ctx, canonicalSub, gitRunOptions{NoLazyFetch: true}, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir", "--show-toplevel")
	if err != nil {
		return pinnedSessionGit{}, false, fmt.Errorf("resolve git dir for submodule %s: %w", canonicalSub, err)
	}
	resolvedGitDir, rawCommonDir, rawTopLevel, err := parseGitRevParseTriple(rawOut, "submodule", canonicalSub)
	if err != nil {
		return pinnedSessionGit{}, false, err
	}
	gitDirInfo, err := os.Lstat(resolvedGitDir)
	if err != nil {
		return pinnedSessionGit{}, false, fmt.Errorf("stat submodule git dir %s: %w", resolvedGitDir, err)
	}
	if gitDirInfo.Mode()&os.ModeSymlink != 0 || !gitDirInfo.IsDir() {
		return pinnedSessionGit{}, false, fmt.Errorf("submodule git dir %s must be a real directory", resolvedGitDir)
	}
	canonicalGitDir, err := filepath.EvalSymlinks(resolvedGitDir)
	if err != nil {
		return pinnedSessionGit{}, false, fmt.Errorf("resolve canonical git dir %s for submodule %s: %w", resolvedGitDir, canonicalSub, err)
	}
	canonicalCommonDir, err := filepath.EvalSymlinks(rawCommonDir)
	if err != nil {
		return pinnedSessionGit{}, false, fmt.Errorf("resolve canonical common dir for submodule %s: %w", canonicalSub, err)
	}
	canonicalTopLevel, err := filepath.EvalSymlinks(rawTopLevel)
	if err != nil {
		return pinnedSessionGit{}, false, fmt.Errorf("resolve canonical toplevel for submodule %s: %w", canonicalSub, err)
	}
	if canonicalTopLevel != canonicalSub {
		return pinnedSessionGit{}, false, fmt.Errorf("submodule %s toplevel %s does not match expected %s", canonicalSub, canonicalTopLevel, canonicalSub)
	}
	if !isPathUnderSubmoduleModules(parentCommonDir, canonicalGitDir) || !isPathUnderSubmoduleModules(parentCommonDir, canonicalCommonDir) {
		return pinnedSessionGit{}, false, fmt.Errorf("submodule %s git dir (%s / %s) escapes expected modules under %s", canonicalSub, canonicalGitDir, canonicalCommonDir, parentCommonDir)
	}
	return pinnedSessionGit{
		WorkTree:  canonicalSub,
		GitDir:    canonicalGitDir,
		CommonDir: canonicalCommonDir,
	}, true, nil
}

func inspectGitlinkSubmodules(ctx context.Context, pinned pinnedSessionGit, depth int) ([]string, error) {
	if depth >= maxSubmoduleInspectionDepth {
		return nil, fmt.Errorf("nested submodule depth exceeds maximum %d in %s", maxSubmoduleInspectionDepth, pinned.WorkTree)
	}
	gitlinks, err := listGitlinkPaths(ctx, pinned)
	if err != nil {
		return nil, err
	}
	if len(gitlinks) == 0 {
		return nil, nil
	}
	var dirty []string
	for _, rel := range gitlinks {
		subPath, pathErr := validateSubpathNoSymlinks(pinned.WorkTree, rel, false)
		if pathErr != nil {
			return nil, fmt.Errorf("submodule %q path validation failed: %w", rel, pathErr)
		}
		info, statErr := os.Lstat(subPath)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return nil, fmt.Errorf("stat submodule %q: %w", rel, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("submodule %q must not be a symlink", rel)
		}
		if !info.IsDir() {
			continue
		}
		subPinned, initialized, subErr := resolveValidatedSubmoduleGit(ctx, pinned.CommonDir, subPath)
		if subErr != nil {
			return nil, fmt.Errorf("submodule %q boundary validation failed: %w", rel, subErr)
		}
		if !initialized {
			continue
		}
		porcelain, statusErr := subPinned.runRaw(ctx, "status", "--porcelain=v1", "-z", "--ignore-submodules=dirty")
		if statusErr != nil {
			return nil, fmt.Errorf("inspect submodule %q status: %w", rel, statusErr)
		}
		staged, unstaged, untracked, _ := parsePorcelainZ(porcelain)
		if staged > 0 || unstaged > 0 || untracked > 0 {
			dirty = append(dirty, rel)
			continue
		}
		nestedDirty, nestedErr := inspectGitlinkSubmodules(ctx, subPinned, depth+1)
		if nestedErr != nil {
			return nil, fmt.Errorf("submodule %q: %w", rel, nestedErr)
		}
		if len(nestedDirty) > 0 {
			dirty = append(dirty, rel)
		}
	}
	return dirty, nil
}

func inspectRepoGitStatus(ctx context.Context, isolationMode string, repo attachedRepo, fallbackBase string) (repoGitStatus, error) {
	status := repoGitStatus{
		Name:         repo.Name,
		Branch:       repo.Branch,
		BaseCommit:   repo.BaseCommit,
		Status:       repoStatusUnknown,
		ChangedFiles: []string{},
	}
	if status.BaseCommit == "" {
		status.BaseCommit = fallbackBase
	}
	if _, err := os.Stat(repo.WorktreePath); err != nil {
		status.InspectionError = err.Error()
		return status, err
	}
	pinned, err := resolveValidatedWorktreeGit(ctx, isolationMode, repo.WorktreePath, expectedCommonGitDirForRepo(ctx, isolationMode, repo))
	if err != nil {
		status.InspectionError = err.Error()
		return status, err
	}

	dirtySubmodules, subErr := inspectGitlinkSubmodules(ctx, pinned, 0)
	if subErr != nil {
		status.Dirty = true
		status.Status = repoStatusUnknown
		status.InspectionError = subErr.Error()
		return status, subErr
	}

	if branchOut, err := pinned.run(ctx, "branch", "--show-current"); err == nil && branchOut != "" {
		status.Branch = branchOut
	}
	if headOut, err := pinned.run(ctx, "rev-parse", "HEAD"); err == nil {
		status.HeadCommit = strings.TrimSpace(headOut)
	}

	porcelain, err := pinned.runRaw(ctx, "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=dirty")
	if err != nil {
		status.InspectionError = err.Error()
		return status, err
	}
	staged, unstaged, untracked, changed := parsePorcelainZ(porcelain)
	if len(dirtySubmodules) > 0 {
		seenChanged := make(map[string]struct{}, len(changed))
		for _, f := range changed {
			seenChanged[f] = struct{}{}
		}
		addedAny := false
		for _, subRel := range dirtySubmodules {
			if _, exists := seenChanged[subRel]; !exists {
				seenChanged[subRel] = struct{}{}
				changed = append(changed, subRel)
				unstaged++
				addedAny = true
			} else if unstaged == 0 {
				unstaged++
			}
		}
		if addedAny {
			sort.Strings(changed)
		}
	}
	status.Staged = staged
	status.Unstaged = unstaged
	status.Untracked = untracked
	status.Dirty = staged > 0 || unstaged > 0 || untracked > 0 || len(dirtySubmodules) > 0
	if status.Dirty {
		status.Status = repoStatusDirty
	} else {
		status.Status = repoStatusClean
	}
	status.ChangedFiles = changed

	// Compute ahead/behind relative to upstream if configured, else relative to base commit.
	behind, ahead, hasCounts := pinned.aheadBehind(ctx, "@{u}")
	if !hasCounts {
		compareBase := status.BaseCommit
		if compareBase == "" && strings.TrimSpace(repo.SourcePath) != "" {
			if srcHead, headErr := gitResolveCommit(ctx, repo.SourcePath, "HEAD"); headErr == nil {
				compareBase = srcHead
			}
		}
		if compareBase != "" {
			behind, ahead, _ = pinned.aheadBehind(ctx, compareBase)
		}
	}
	status.Ahead = ahead
	status.Behind = behind
	return status, nil
}

func parsePorcelainZ(raw string) (staged, unstaged, untracked int, changedFiles []string) {
	changedFiles = []string{}
	if raw == "" {
		return 0, 0, 0, changedFiles
	}
	parts := strings.Split(raw, "\x00")
	seen := make(map[string]struct{})
	addFile := func(p string) {
		if p == "" {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		changedFiles = append(changedFiles, p)
	}

	for i := 0; i < len(parts); i++ {
		entry := parts[i]
		if len(entry) < 4 {
			continue
		}
		x := entry[0]
		y := entry[1]
		filePath := entry[3:]
		if x == '?' && y == '?' {
			untracked++
			addFile(filePath)
			continue
		}
		if x != ' ' && x != '?' {
			staged++
		}
		if y != ' ' && y != '?' {
			unstaged++
		}
		addFile(filePath)
		// Rename/copy entries carry an extra NUL-terminated original path right after.
		if x == 'R' || x == 'C' {
			i++
		}
	}
	sort.Strings(changedFiles)
	return staged, unstaged, untracked, changedFiles
}

func parseAheadBehindOutput(out string) (behind int, ahead int, ok bool) {
	fields := strings.Fields(out)
	if len(fields) != 2 {
		return 0, 0, false
	}
	b, err1 := strconv.Atoi(fields[0])
	a, err2 := strconv.Atoi(fields[1])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return b, a, true
}

func shortCommitSHA(sha string) string {
	trimmed := strings.TrimSpace(sha)
	if len(trimmed) > 12 {
		return trimmed[:12]
	}
	return trimmed
}

func isPrivateCommitSaved(ctx context.Context, pinned pinnedSessionGit, repo attachedRepo, baseCommit string, sha string) bool {
	trimmedSHA := strings.TrimSpace(sha)
	if trimmedSHA == "" {
		return true
	}
	if strings.TrimSpace(repo.SourcePath) != "" {
		if _, statErr := os.Stat(repo.SourcePath); statErr == nil {
			stdout, _, err := runGitCapture(ctx, repo.SourcePath, "for-each-ref", "--count=1", "--contains", trimmedSHA)
			return err == nil && strings.TrimSpace(stdout) != ""
		}
	}
	trimmedBase := strings.TrimSpace(baseCommit)
	if trimmedBase == "" {
		return false
	}
	if trimmedSHA == trimmedBase {
		return true
	}
	_, _, err := pinned.runCapture(ctx, "merge-base", "--is-ancestor", trimmedSHA, trimmedBase)
	return err == nil
}

func inspectPrivateRepoUnsavedRefs(ctx context.Context, repo attachedRepo, fallbackBase string, st repoGitStatus) []string {
	var reasons []string
	baseCommit := strings.TrimSpace(repo.BaseCommit)
	if baseCommit == "" {
		baseCommit = strings.TrimSpace(fallbackBase)
	}

	pinned, err := resolveValidatedWorktreeGit(ctx, isolationPrivate, repo.WorktreePath, "")
	if err != nil {
		return []string{fmt.Sprintf("unable to validate private git boundary (%v)", err)}
	}

	if stashTip, _, stashErr := pinned.runCapture(ctx, "rev-parse", "--verify", "-q", "refs/stash"); stashErr == nil {
		hasUnsavedStash := false
		checked := make(map[string]struct{})
		checkStashSHA := func(sha string) {
			trimmed := strings.TrimSpace(sha)
			if trimmed == "" {
				return
			}
			if _, seen := checked[trimmed]; seen {
				return
			}
			checked[trimmed] = struct{}{}
			if !isPrivateCommitSaved(ctx, pinned, repo, baseCommit, trimmed) {
				hasUnsavedStash = true
			}
		}
		if stashListOut, _, listErr := pinned.runCapture(ctx, "rev-list", "-g", "refs/stash"); listErr == nil {
			for _, line := range strings.Split(stashListOut, "\n") {
				checkStashSHA(line)
				if hasUnsavedStash {
					break
				}
			}
		}
		if !hasUnsavedStash {
			checkStashSHA(stashTip)
		}
		if hasUnsavedStash {
			reasons = append(reasons, "stashed changes present")
		}
	}

	curBranchOut, curBranchErr := pinned.run(ctx, "branch", "--show-current")
	curBranch := ""
	if curBranchErr == nil {
		curBranch = strings.TrimSpace(curBranchOut)
	}

	refsOut, refsErr := pinned.runRaw(ctx, "for-each-ref", "--format=%(refname:short)\t%(objectname)", "refs/heads/")
	if refsErr != nil {
		reasons = append(reasons, fmt.Sprintf("unable to inspect local branches (%v)", refsErr))
	} else {
		var unsavedBranches []string
		for _, rawLine := range strings.Split(refsOut, "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" {
				continue
			}
			branchName, commitSHA, ok := strings.Cut(line, "\t")
			if !ok {
				continue
			}
			branchName = strings.TrimSpace(branchName)
			commitSHA = strings.TrimSpace(commitSHA)
			if branchName == "" || commitSHA == "" {
				continue
			}
			if branchName == curBranch && st.Ahead > 0 {
				continue
			}
			if !isPrivateCommitSaved(ctx, pinned, repo, baseCommit, commitSHA) {
				unsavedBranches = append(unsavedBranches, branchName)
			}
		}
		if len(unsavedBranches) > 0 {
			sort.Strings(unsavedBranches)
			reasons = append(reasons, fmt.Sprintf("unsaved branch(es): %s", strings.Join(unsavedBranches, ", ")))
		}
	}

	tagsOut, tagsErr := pinned.runRaw(
		ctx,
		"for-each-ref",
		"--format=%(refname:short)\t%(objecttype)\t%(objectname)\t%(*objecttype)\t%(*objectname)",
		"refs/tags/",
	)
	if tagsErr != nil {
		reasons = append(reasons, fmt.Sprintf("unable to inspect local tags (%v)", tagsErr))
	} else {
		var unsavedTags []string
		for _, rawLine := range strings.Split(tagsOut, "\n") {
			if strings.TrimSpace(rawLine) == "" {
				continue
			}
			fields := strings.Split(rawLine, "\t")
			if len(fields) != 5 {
				continue
			}
			tagName := strings.TrimSpace(fields[0])
			objType := strings.TrimSpace(fields[1])
			objSHA := strings.TrimSpace(fields[2])
			derefType := strings.TrimSpace(fields[3])
			derefSHA := strings.TrimSpace(fields[4])
			var commitSHA string
			switch {
			case derefType == "commit" && derefSHA != "":
				commitSHA = derefSHA
			case derefType == "" && objType == "commit" && objSHA != "":
				commitSHA = objSHA
			}
			if tagName == "" || commitSHA == "" {
				continue
			}
			if !isPrivateCommitSaved(ctx, pinned, repo, baseCommit, commitSHA) {
				unsavedTags = append(unsavedTags, tagName)
			}
		}
		if len(unsavedTags) > 0 {
			sort.Strings(unsavedTags)
			reasons = append(reasons, fmt.Sprintf("unsaved tag(s): %s", strings.Join(unsavedTags, ", ")))
		}
	}

	if curBranchErr == nil && curBranch == "" && strings.TrimSpace(st.HeadCommit) != "" {
		if !isPrivateCommitSaved(ctx, pinned, repo, baseCommit, st.HeadCommit) {
			reasons = append(reasons, fmt.Sprintf("detached HEAD at %s not in host repository", shortCommitSHA(st.HeadCommit)))
		}
	}
	return reasons
}

type repoDiffOutput struct {
	Branch              string   `json:"branch"`
	BaseCommit          string   `json:"base_commit,omitempty"`
	Diff                string   `json:"diff,omitempty"`
	Stat                string   `json:"stat,omitempty"`
	ChangedControlFiles []string `json:"changed_control_files,omitempty"`
}

func computeRepoGitDiff(ctx context.Context, isolationMode string, repo attachedRepo, fallbackBase string, statOnly bool) (repoDiffOutput, error) {
	out := repoDiffOutput{
		Branch:     repo.Branch,
		BaseCommit: repo.BaseCommit,
	}
	if out.BaseCommit == "" {
		out.BaseCommit = fallbackBase
	}
	pinned, err := resolveValidatedWorktreeGit(ctx, isolationMode, repo.WorktreePath, expectedCommonGitDirForRepo(ctx, isolationMode, repo))
	if err != nil {
		return out, fmt.Errorf("validate git boundary for %s: %w", repo.Name, err)
	}
	if branchOut, err := pinned.run(ctx, "branch", "--show-current"); err == nil && branchOut != "" {
		out.Branch = branchOut
	}
	diffBase := out.BaseCommit
	if diffBase == "" {
		diffBase = "HEAD"
	}

	statOut, err := pinned.runRaw(ctx, "diff", "--no-ext-diff", "--no-textconv", "--ignore-submodules=dirty", "--submodule=short", "--stat", diffBase)
	if err != nil {
		return out, fmt.Errorf("git diff --stat for %s: %w", repo.Name, err)
	}
	out.Stat = statOut

	if !statOnly {
		diffOut, err := pinned.runRaw(ctx, "diff", "--no-ext-diff", "--no-textconv", "--ignore-submodules=dirty", "--submodule=short", diffBase)
		if err != nil {
			return out, fmt.Errorf("git diff for %s: %w", repo.Name, err)
		}
		out.Diff = diffOut
	}
	return out, nil
}

func deleteLocalGitBranch(ctx context.Context, sourceRepo string, branch string, force bool) error {
	if strings.TrimSpace(sourceRepo) == "" || strings.TrimSpace(branch) == "" {
		return nil
	}
	if _, err := os.Stat(sourceRepo); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if !gitBranchExists(ctx, sourceRepo, branch) {
		return nil
	}
	flag := "-d"
	if force {
		flag = "-D"
	}
	_, err := runGit(ctx, sourceRepo, "branch", flag, branch)
	return err
}

func isGitRepoDir(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

func discoverChildGitRepos(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read workspace directory %s: %w", root, err)
	}
	var repos []string
	for _, entry := range entries {
		name := entry.Name()
		if _, skip := skippedWorkspaceDirs[name]; skip {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		childPath := filepath.Join(root, name)
		if isGitRepoDir(childPath) {
			repos = append(repos, name)
			continue
		}
		// Also check one level deeper for grouped repo directories (e.g. apps/web).
		if name == ".pi" || strings.HasPrefix(name, ".") {
			continue
		}
		subEntries, subErr := os.ReadDir(childPath)
		if subErr != nil {
			continue
		}
		for _, sub := range subEntries {
			subName := sub.Name()
			if _, skip := skippedWorkspaceDirs[subName]; skip {
				continue
			}
			if sub.Type()&os.ModeSymlink != 0 || !sub.IsDir() {
				continue
			}
			subPath := filepath.Join(childPath, subName)
			if isGitRepoDir(subPath) {
				repos = append(repos, filepath.ToSlash(filepath.Join(name, subName)))
			}
		}
	}
	sort.Strings(repos)
	return repos, nil
}

func createSessionDirectories(stateRoot, projectKey, id string) (string, string, string, string, error) {
	projectRoot := filepath.Join(stateRoot, projectKey)
	if err := os.MkdirAll(projectRoot, 0o700); err != nil {
		return "", "", "", "", fmt.Errorf("create project state directory %s: %w", projectRoot, err)
	}
	if err := ensurePrivateDir(projectRoot, "project state directory"); err != nil {
		return "", "", "", "", err
	}
	sessionRoot := filepath.Join(projectRoot, id)
	if err := os.Mkdir(sessionRoot, 0o700); err != nil {
		return "", "", "", "", fmt.Errorf("create session directory %s: %w", sessionRoot, err)
	}
	if err := ensurePrivateDir(sessionRoot, "session directory"); err != nil {
		return "", "", "", "", removeSessionRootOnError(sessionRoot, err)
	}
	workspacePath := filepath.Join(sessionRoot, "workspace")
	homePath := filepath.Join(sessionRoot, "home")
	logsPath := filepath.Join(sessionRoot, "logs")
	for _, dir := range []struct {
		path  string
		label string
	}{
		{path: homePath, label: "session home directory"},
		{path: logsPath, label: "session logs directory"},
	} {
		if err := os.Mkdir(dir.path, 0o700); err != nil {
			return "", "", "", "", removeSessionRootOnError(sessionRoot, fmt.Errorf("create %s %s: %w", dir.label, dir.path, err))
		}
		if err := ensurePrivateDir(dir.path, dir.label); err != nil {
			return "", "", "", "", removeSessionRootOnError(sessionRoot, err)
		}
	}
	return sessionRoot, workspacePath, homePath, logsPath, nil
}

func removeSessionRootOnError(sessionRoot string, cause error) error {
	if removeErr := os.RemoveAll(sessionRoot); removeErr != nil {
		return errors.Join(cause, fmt.Errorf("remove incomplete session directory %s: %w", sessionRoot, removeErr))
	}
	return cause
}

func projectKeyForPath(path string) string {
	cleaned := filepath.Clean(path)
	if strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, `\`) {
		cleaned = cleaned[1:]
	}
	replacer := strings.NewReplacer("/", "-", `\`, "-", ":", "-")
	return "--" + replacer.Replace(cleaned) + "--"
}

func uniquePathKey(p string) string {
	cleaned := filepath.Clean(p)
	sum := sha256.Sum256([]byte(cleaned))
	return projectKeyForPath(cleaned) + "-" + hex.EncodeToString(sum[:4])
}

func slugifyName(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	lastDash := false
	for _, r := range lower {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlphaNum {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "session"
	}
	if len(slug) > 40 {
		slug = strings.TrimRight(slug[:40], "-")
	}
	return slug
}

func defaultWorkBranch(name string, sessionID string) string {
	shortID := sessionID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	return "work/" + slugifyName(name) + "-" + shortID
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate session id: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func evalSymlinksOrAbs(path string) (string, error) {
	absPath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return absPath, nil
		}
		return absPath, nil
	}
	return resolved, nil
}
