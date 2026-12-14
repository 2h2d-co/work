package work

import (
	"bytes"
	"context"
	"crypto/rand"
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
	{Key: "core.pager", Value: "cat"},
	{Key: "core.editor", Value: "false"},
	{Key: "diff.external", Value: "false"},
	{Key: "core.attributesFile", Value: "/dev/null"},
	{Key: "core.alternateRefsCommand", Value: ""},
	{Key: "credential.helper", Value: ""},
	{Key: "protocol.ext.allow", Value: "never"},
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
	base := os.Environ()
	env := make([]string, 0, len(base)+4+1+len(safeGitStaticOverrides)*2)
	for _, kv := range base {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch {
		case key == "GIT_CONFIG_NOSYSTEM",
			key == "GIT_CONFIG_GLOBAL",
			key == "GIT_CONFIG_SYSTEM",
			key == "GIT_ATTR_NOSYSTEM",
			key == "GIT_CONFIG_PARAMETERS",
			key == "GIT_CONFIG_COUNT",
			key == "GIT_EXTERNAL_DIFF",
			key == "GIT_PAGER",
			key == "GIT_SSH",
			key == "GIT_SSH_COMMAND",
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
	env = append(env, formatGitConfigEnv(safeGitStaticOverrides)...)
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

// repoUnsafeConfigOverrides inspects a repository's effective local config keys
// (following [include]/[includeIf]) and returns -c overrides that neutralize any
// attacker-controlled filter, diff driver, or merge driver commands.
func repoUnsafeConfigOverrides(ctx context.Context, dir string) []string {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	var stdout bytes.Buffer
	err := runProcess(ctx, "git", gitArgsNoHooks("config", "--includes", "--list", "--name-only"), processOptions{
		Dir:    dir,
		Env:    safeGitEnv(),
		Stdout: &stdout,
	})
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{})
	var keys []string
	for _, raw := range strings.Split(stdout.String(), "\n") {
		key := strings.TrimSpace(raw)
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

	var overrides []string
	for _, key := range keys {
		lower := strings.ToLower(key)
		switch {
		case strings.HasPrefix(lower, "filter."):
			switch {
			case strings.HasSuffix(lower, ".clean"),
				strings.HasSuffix(lower, ".smudge"),
				strings.HasSuffix(lower, ".process"):
				overrides = append(overrides, "-c", key+"=")
			case strings.HasSuffix(lower, ".required"):
				overrides = append(overrides, "-c", key+"=false")
			}
		case strings.HasPrefix(lower, "diff."):
			if strings.HasSuffix(lower, ".command") || strings.HasSuffix(lower, ".textconv") {
				overrides = append(overrides, "-c", key+"=false")
			}
		case strings.HasPrefix(lower, "merge.") && strings.HasSuffix(lower, ".driver"):
			overrides = append(overrides, "-c", key+"=false")
		}
	}
	return overrides
}

func safeGitArgs(ctx context.Context, dir string, args ...string) []string {
	subIdx, sub := gitSubcommandIndex(args)
	var extra []string
	if dir != "" && sub != "config" && sub != "init" {
		extra = repoUnsafeConfigOverrides(ctx, dir)
	}
	out := make([]string, 0, len(safeGitStaticOverrides)*2+len(extra)+len(args)+2)
	for _, ov := range safeGitStaticOverrides {
		out = append(out, "-c", ov.Key+"="+ov.Value)
	}
	out = append(out, extra...)
	if sub == "diff" && subIdx >= 0 {
		out = append(out, args[:subIdx+1]...)
		out = append(out, "--no-ext-diff", "--no-textconv")
		out = append(out, args[subIdx+1:]...)
		return out
	}
	out = append(out, args...)
	return out
}

func runGitCapture(ctx context.Context, dir string, args ...string) (string, string, error) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := runProcess(ctx, "git", safeGitArgs(ctx, dir, args...), processOptions{
		Dir:    dir,
		Env:    safeGitEnv(),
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
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := runProcess(ctx, "git", safeGitArgs(ctx, dir, args...), processOptions{
		Dir:    dir,
		Env:    safeGitEnv(),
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
	}
	if _, err := runGit(ctx, canonicalSource, args...); err != nil {
		return attachedRepo{}, fmt.Errorf("create git worktree for %s at %s: %w", canonicalSource, canonicalWorktree, err)
	}
	return attachedRepo{
		Name:         repoName,
		SourcePath:   canonicalSource,
		WorktreePath: canonicalWorktree,
		Branch:       branch,
		BaseCommit:   baseCommit,
		GitDir:       gitDir,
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

func inspectRepoGitStatus(ctx context.Context, repo attachedRepo, fallbackBase string) (repoGitStatus, error) {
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

type repoDiffOutput struct {
	Branch              string   `json:"branch"`
	BaseCommit          string   `json:"base_commit,omitempty"`
	Diff                string   `json:"diff,omitempty"`
	Stat                string   `json:"stat,omitempty"`
	ChangedControlFiles []string `json:"changed_control_files,omitempty"`
}

func computeRepoGitDiff(ctx context.Context, repo attachedRepo, fallbackBase string, statOnly bool) (repoDiffOutput, error) {
	out := repoDiffOutput{
		Branch:     repo.Branch,
		BaseCommit: repo.BaseCommit,
	}
	if out.BaseCommit == "" {
		out.BaseCommit = fallbackBase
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
