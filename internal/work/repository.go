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

func safeGitEnv() []string {
	return safeGitEnvWithOverrides(nil)
}

func safeGitEnvWithOverrides(extra []gitConfigOverride) []string {
	base := os.Environ()
	overrides := make([]gitConfigOverride, 0, len(safeGitStaticOverrides)+len(extra))
	overrides = append(overrides, safeGitStaticOverrides...)
	overrides = append(overrides, extra...)

	env := make([]string, 0, len(base)+4+1+len(overrides)*2)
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

func listGitConfigKeys(ctx context.Context, dir string, configFile string) ([]string, error) {
	var args []string
	runDir := dir
	if configFile != "" {
		args = gitArgsNoHooks("config", "--file", configFile, "--includes", "--list", "--name-only", "-z")
		runDir = filepath.Dir(configFile)
	} else {
		args = gitArgsNoHooks("config", "--includes", "--list", "--name-only", "-z")
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := runProcess(ctx, "git", args, processOptions{
		Dir:    runDir,
		Env:    safeGitEnv(),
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

func discoverSubmoduleConfigFiles(ctx context.Context, dir string) ([]string, error) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := runProcess(ctx, "git", gitArgsNoHooks("rev-parse", "--path-format=absolute", "--git-common-dir"), processOptions{
		Dir:    dir,
		Env:    safeGitEnv(),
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
	return walkSubmoduleConfigFiles(filepath.Join(commonDir, "modules"))
}

// walkSubmoduleConfigFiles finds all regular `config` files under
// `<gitCommonDir>/modules/**` without following any symlinks.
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
			if entry.Name() == "config" && entry.Type()&os.ModeSymlink == 0 && entry.Type().IsRegular() {
				configs = append(configs, filepath.Join(cur, "config"))
				hasConfig = true
				break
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
		}
	}
	return overrides
}

// repoUnsafeConfigOverrides inspects a repository's effective local config keys
// (following [include]/[includeIf]) and any submodule configs under
// `<gitCommonDir>/modules/**/config`, returning GIT_CONFIG_* overrides that
// neutralize attacker-controlled filter, diff driver, or merge driver commands.
// Fails closed if any repository or submodule config cannot be parsed.
func repoUnsafeConfigOverrides(ctx context.Context, dir string) ([]gitConfigOverride, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}
	allKeys, err := listGitConfigKeys(ctx, dir, "")
	if err != nil {
		return nil, err
	}
	subConfigs, err := discoverSubmoduleConfigFiles(ctx, dir)
	if err != nil {
		return nil, err
	}
	for _, subCfg := range subConfigs {
		subKeys, subErr := listGitConfigKeys(ctx, "", subCfg)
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

func prepareSafeGitCommand(ctx context.Context, dir string, args ...string) ([]string, []string, error) {
	subIdx, sub := gitSubcommandIndex(args)
	var extra []gitConfigOverride
	if strings.TrimSpace(dir) != "" && sub != "config" && sub != "init" && sub != "clone" {
		var err error
		extra, err = repoUnsafeConfigOverrides(ctx, dir)
		if err != nil {
			return nil, nil, err
		}
	}
	return safeGitArgs(subIdx, sub, args...), safeGitEnvWithOverrides(extra), nil
}

func runGitCapture(ctx context.Context, dir string, args ...string) (string, string, error) {
	cmdArgs, cmdEnv, err := prepareSafeGitCommand(ctx, dir, args...)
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

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	stdout, stderr, err := runGitCapture(ctx, dir, args...)
	if err != nil {
		if stderr != "" {
			return "", fmt.Errorf("git command failed: %w: %s", err, stderr)
		}
		return "", fmt.Errorf("git command failed: %w", err)
	}
	return stdout, nil
}

// runGitRaw executes git with host hooks and untrusted repo execution disabled
// and returns stdout untouched (preserving leading whitespace and NUL bytes
// needed by porcelain/diff parsers).
func runGitRaw(ctx context.Context, dir string, args ...string) (string, error) {
	cmdArgs, cmdEnv, err := prepareSafeGitCommand(ctx, dir, args...)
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
	_, err := resolveValidatedSessionRepoGitDir(ctx, session, repo)
	return err
}

func resolveValidatedSessionRepoGitDir(ctx context.Context, session sessionRecord, repo attachedRepo) (string, error) {
	iso := effectiveSessionIsolationMode(session)
	expectedCommon := expectedCommonGitDirForRepo(ctx, iso, repo)
	return resolveValidatedWorktreeGitDir(ctx, iso, repo.WorktreePath, expectedCommon)
}

func validateWorktreeGitBoundary(ctx context.Context, isolation string, worktreePath string, expectedCommonGitDir string) error {
	_, err := resolveValidatedWorktreeGitDir(ctx, isolation, worktreePath, expectedCommonGitDir)
	return err
}

// resolveValidatedWorktreeGitDir verifies that worktreePath's .git metadata has
// not been tampered with to redirect host-side Git operations to an unrelated
// repository (e.g. replacing a private .git directory with a gitdir: file or
// symlink, pointing a worktree .git file outside <expectedCommonGitDir>/worktrees,
// or smuggling an external commondir). It returns the canonical resolved git dir.
func resolveValidatedWorktreeGitDir(ctx context.Context, isolation string, worktreePath string, expectedCommonGitDir string) (string, error) {
	cleanWT := filepath.Clean(strings.TrimSpace(worktreePath))
	if cleanWT == "" || cleanWT == "." {
		return "", errors.New("worktree path is required")
	}
	wtInfo, err := os.Lstat(cleanWT)
	if err != nil {
		return "", fmt.Errorf("stat worktree %s: %w", cleanWT, err)
	}
	if wtInfo.Mode()&os.ModeSymlink != 0 || !wtInfo.IsDir() {
		return "", fmt.Errorf("worktree %s must be a real directory", cleanWT)
	}
	canonicalWT, err := filepath.EvalSymlinks(cleanWT)
	if err != nil {
		return "", fmt.Errorf("resolve canonical worktree %s: %w", cleanWT, err)
	}

	gitEntry := filepath.Join(cleanWT, ".git")
	gitInfo, err := os.Lstat(gitEntry)
	if err != nil {
		return "", fmt.Errorf("stat git entry %s: %w", gitEntry, err)
	}
	if gitInfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("git entry %s must not be a symlink", gitEntry)
	}

	iso := strings.TrimSpace(isolation)
	if iso == "" {
		iso = isolationWorktree
	}

	if iso == isolationPrivate {
		if !gitInfo.IsDir() {
			return "", fmt.Errorf("private repo %s .git entry must be a directory", cleanWT)
		}
		rawOut, err := runGit(ctx, cleanWT, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
		if err != nil {
			return "", fmt.Errorf("resolve git dir for private repo %s: %w", cleanWT, err)
		}
		lines := strings.Split(strings.TrimSpace(rawOut), "\n")
		if len(lines) != 2 {
			return "", fmt.Errorf("unexpected git rev-parse output for private repo %s", cleanWT)
		}
		canonicalGitDir, err := filepath.EvalSymlinks(filepath.Clean(strings.TrimSpace(lines[0])))
		if err != nil {
			return "", fmt.Errorf("resolve canonical git dir for private repo %s: %w", cleanWT, err)
		}
		canonicalCommonDir, err := filepath.EvalSymlinks(filepath.Clean(strings.TrimSpace(lines[1])))
		if err != nil {
			return "", fmt.Errorf("resolve canonical git common dir for private repo %s: %w", cleanWT, err)
		}
		expectedGitDir := filepath.Join(canonicalWT, ".git")
		if canonicalGitDir != expectedGitDir || canonicalCommonDir != expectedGitDir {
			return "", fmt.Errorf("private repo %s git dir (%s / %s) escapes expected %s", cleanWT, canonicalGitDir, canonicalCommonDir, expectedGitDir)
		}
		return canonicalGitDir, nil
	}

	if !gitInfo.Mode().IsRegular() {
		return "", fmt.Errorf("worktree %s .git entry must be a regular file", cleanWT)
	}
	rawOut, err := runGit(ctx, cleanWT, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("resolve git dir for worktree %s: %w", cleanWT, err)
	}
	lines := strings.Split(strings.TrimSpace(rawOut), "\n")
	if len(lines) != 2 {
		return "", fmt.Errorf("unexpected git rev-parse output for worktree %s", cleanWT)
	}
	resolvedGitDir := filepath.Clean(strings.TrimSpace(lines[0]))
	gitDirInfo, err := os.Lstat(resolvedGitDir)
	if err != nil {
		return "", fmt.Errorf("stat resolved git dir %s for worktree %s: %w", resolvedGitDir, cleanWT, err)
	}
	if gitDirInfo.Mode()&os.ModeSymlink != 0 || !gitDirInfo.IsDir() {
		return "", fmt.Errorf("resolved git dir %s for worktree %s must be a real directory", resolvedGitDir, cleanWT)
	}
	canonicalGitDir, err := filepath.EvalSymlinks(resolvedGitDir)
	if err != nil {
		return "", fmt.Errorf("resolve canonical git dir %s for worktree %s: %w", resolvedGitDir, cleanWT, err)
	}
	canonicalActualCommon, err := filepath.EvalSymlinks(filepath.Clean(strings.TrimSpace(lines[1])))
	if err != nil {
		return "", fmt.Errorf("resolve canonical git common dir for worktree %s: %w", cleanWT, err)
	}
	if strings.TrimSpace(expectedCommonGitDir) != "" {
		canonicalExpectedCommon, err := filepath.EvalSymlinks(filepath.Clean(strings.TrimSpace(expectedCommonGitDir)))
		if err != nil {
			return "", fmt.Errorf("resolve expected common git dir %s: %w", expectedCommonGitDir, err)
		}
		if canonicalActualCommon != canonicalExpectedCommon {
			return "", fmt.Errorf("worktree %s git common dir %s does not match expected %s", cleanWT, canonicalActualCommon, canonicalExpectedCommon)
		}
		worktreesDir := filepath.Join(canonicalExpectedCommon, "worktrees")
		rel, err := filepath.Rel(worktreesDir, canonicalGitDir)
		if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return "", fmt.Errorf("worktree %s git dir %s is outside expected worktrees directory %s", cleanWT, canonicalGitDir, worktreesDir)
		}
	}
	return canonicalGitDir, nil
}

// openValidatedGitIndexRoot verifies that worktreePath's Git index path is the
// direct child "index" of validatedGitDir, opens validatedGitDir as an *os.Root,
// and rejects any non-regular or symlinked "index" entry.
func openValidatedGitIndexRoot(ctx context.Context, worktreePath string, validatedGitDir string) (*os.Root, bool, error) {
	idxPath, err := gitIndexPath(ctx, worktreePath)
	if err != nil {
		return nil, false, err
	}
	if filepath.Base(idxPath) != "index" {
		return nil, false, fmt.Errorf("git index path %s for %s is not named index", idxPath, worktreePath)
	}
	canonicalIdxParent, err := filepath.EvalSymlinks(filepath.Dir(idxPath))
	if err != nil {
		return nil, false, fmt.Errorf("resolve git index parent for %s: %w", worktreePath, err)
	}
	if canonicalIdxParent != validatedGitDir {
		return nil, false, fmt.Errorf("git index path %s escapes validated git dir %s", idxPath, validatedGitDir)
	}
	gitRoot, err := openRealDirRoot(validatedGitDir, "git directory")
	if err != nil {
		return nil, false, err
	}
	info, lstatErr := gitRoot.Lstat("index")
	if errors.Is(lstatErr, os.ErrNotExist) {
		return gitRoot, false, nil
	}
	if lstatErr != nil {
		_ = gitRoot.Close()
		return nil, false, fmt.Errorf("lstat git index in %s: %w", validatedGitDir, lstatErr)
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
	if gitBranchExists(ctx, canonicalSource, branch) {
		if strings.TrimSpace(baseRef) != "" {
			baseCommit, err = gitResolveCommit(ctx, canonicalSource, baseRef)
		} else {
			baseCommit, err = gitResolveCommit(ctx, canonicalSource, "refs/heads/"+branch)
		}
		if err != nil {
			return attachedRepo{}, err
		}
		args = []string{"worktree", "add", "--lock", "--reason", "managed by work", canonicalWorktree, branch}
	} else {
		baseCommit, err = gitResolveCommit(ctx, canonicalSource, baseRef)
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
		BranchCreated: branchCreated,
		BaseCommit:    baseCommit,
		GitDir:        gitDir,
	}, nil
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
		return os.RemoveAll(cleanWT)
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
	if err := validateWorktreeGitBoundary(ctx, isolationMode, repo.WorktreePath, expectedCommonGitDirForRepo(ctx, isolationMode, repo)); err != nil {
		status.InspectionError = err.Error()
		return status, err
	}

	if branchOut, err := runGit(ctx, repo.WorktreePath, "branch", "--show-current"); err == nil && branchOut != "" {
		status.Branch = branchOut
	}
	if headOut, err := runGit(ctx, repo.WorktreePath, "rev-parse", "HEAD"); err == nil {
		status.HeadCommit = strings.TrimSpace(headOut)
	}

	porcelain, err := runGitRaw(ctx, repo.WorktreePath, "status", "--porcelain=v1", "-z")
	if err != nil {
		status.InspectionError = err.Error()
		return status, err
	}
	staged, unstaged, untracked, changed := parsePorcelainZ(porcelain)
	status.Staged = staged
	status.Unstaged = unstaged
	status.Untracked = untracked
	status.Dirty = staged > 0 || unstaged > 0 || untracked > 0
	if status.Dirty {
		status.Status = repoStatusDirty
	} else {
		status.Status = repoStatusClean
	}
	status.ChangedFiles = changed

	// Compute ahead/behind relative to upstream if configured, else relative to base commit.
	behind, ahead, hasCounts := gitAheadBehind(ctx, repo.WorktreePath, "@{u}")
	if !hasCounts {
		compareBase := status.BaseCommit
		if compareBase == "" && strings.TrimSpace(repo.SourcePath) != "" {
			if srcHead, headErr := gitResolveCommit(ctx, repo.SourcePath, "HEAD"); headErr == nil {
				compareBase = srcHead
			}
		}
		if compareBase != "" {
			behind, ahead, _ = gitAheadBehind(ctx, repo.WorktreePath, compareBase)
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

func gitAheadBehind(ctx context.Context, repoPath string, ref string) (behind int, ahead int, ok bool) {
	out, err := runGit(ctx, repoPath, "rev-list", "--left-right", "--count", ref+"...HEAD")
	if err != nil {
		return 0, 0, false
	}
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

func isPrivateCommitSaved(ctx context.Context, repo attachedRepo, baseCommit string, sha string) bool {
	trimmedSHA := strings.TrimSpace(sha)
	if trimmedSHA == "" {
		return true
	}
	if strings.TrimSpace(repo.SourcePath) != "" {
		if _, statErr := os.Stat(repo.SourcePath); statErr == nil {
			_, _, err := runGitCapture(ctx, repo.SourcePath, "cat-file", "-e", trimmedSHA+"^{commit}")
			return err == nil
		}
	}
	trimmedBase := strings.TrimSpace(baseCommit)
	if trimmedBase == "" {
		return false
	}
	if trimmedSHA == trimmedBase {
		return true
	}
	_, _, err := runGitCapture(ctx, repo.WorktreePath, "merge-base", "--is-ancestor", trimmedSHA, trimmedBase)
	return err == nil
}

func inspectPrivateRepoUnsavedRefs(ctx context.Context, repo attachedRepo, fallbackBase string, st repoGitStatus) []string {
	var reasons []string
	baseCommit := strings.TrimSpace(repo.BaseCommit)
	if baseCommit == "" {
		baseCommit = strings.TrimSpace(fallbackBase)
	}

	if _, _, stashErr := runGitCapture(ctx, repo.WorktreePath, "rev-parse", "--verify", "-q", "refs/stash"); stashErr == nil {
		reasons = append(reasons, "stashed changes present")
	}

	curBranchOut, curBranchErr := runGit(ctx, repo.WorktreePath, "branch", "--show-current")
	curBranch := ""
	if curBranchErr == nil {
		curBranch = strings.TrimSpace(curBranchOut)
	}

	refsOut, refsErr := runGitRaw(ctx, repo.WorktreePath, "for-each-ref", "--format=%(refname:short)\t%(objectname)", "refs/heads/")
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
			if !isPrivateCommitSaved(ctx, repo, baseCommit, commitSHA) {
				unsavedBranches = append(unsavedBranches, branchName)
			}
		}
		if len(unsavedBranches) > 0 {
			sort.Strings(unsavedBranches)
			reasons = append(reasons, fmt.Sprintf("unsaved branch(es): %s", strings.Join(unsavedBranches, ", ")))
		}
	}

	if curBranchErr == nil && curBranch == "" && strings.TrimSpace(st.HeadCommit) != "" {
		if !isPrivateCommitSaved(ctx, repo, baseCommit, st.HeadCommit) {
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
	if err := validateWorktreeGitBoundary(ctx, isolationMode, repo.WorktreePath, expectedCommonGitDirForRepo(ctx, isolationMode, repo)); err != nil {
		return out, fmt.Errorf("validate git boundary for %s: %w", repo.Name, err)
	}
	if branchOut, err := runGit(ctx, repo.WorktreePath, "branch", "--show-current"); err == nil && branchOut != "" {
		out.Branch = branchOut
	}
	diffBase := out.BaseCommit
	if diffBase == "" {
		diffBase = "HEAD"
	}

	statOut, err := runGitRaw(ctx, repo.WorktreePath, "diff", "--no-ext-diff", "--no-textconv", "--stat", diffBase)
	if err != nil {
		return out, fmt.Errorf("git diff --stat for %s: %w", repo.Name, err)
	}
	out.Stat = statOut

	if !statOnly {
		diffOut, err := runGitRaw(ctx, repo.WorktreePath, "diff", "--no-ext-diff", "--no-textconv", diffBase)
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
