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
	repoStatusClean   = "clean"
	repoStatusDirty   = "dirty"
	repoStatusUnknown = "unknown"
)

var skippedWorkspaceDirs = map[string]struct{}{
	".git":         {},
	".work":        {},
	"node_modules": {},
	".venv":        {},
	"venv":         {},
	"target":       {},
	"dist":         {},
	"build":        {},
	".cache":       {},
}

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

type repoDiffOutput struct {
	Branch              string   `json:"branch"`
	BaseCommit          string   `json:"base_commit,omitempty"`
	Diff                string   `json:"diff,omitempty"`
	Stat                string   `json:"stat,omitempty"`
	ChangedControlFiles []string `json:"changed_control_files,omitempty"`
}

type gitNoLazyFetchContextKey struct{}

// withNoLazyFetch returns a context instructing host Git invocations to set
// GIT_NO_LAZY_FETCH=1 so read-only queries (such as --plan) never trigger
// promisor fetches or mutate partial-clone object stores.
func withNoLazyFetch(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, gitNoLazyFetchContextKey{}, true)
}

func isNoLazyFetchContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(gitNoLazyFetchContextKey{}).(bool)
	return v
}

type gitConfigKV struct {
	Key   string
	Value string
}

// safeGitEnv returns a minimal hardened environment for host-side Git commands
// executed strictly on trusted host source repositories or host-private staging
// directories (never on container-writable session workspaces).
func safeGitEnv() []string {
	blockedPrefixes := []string{
		"GIT_DIR=",
		"GIT_WORK_TREE=",
		"GIT_INDEX_FILE=",
		"GIT_OBJECT_DIRECTORY=",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=",
		"GIT_COMMON_DIR=",
		"GIT_CONFIG=",
		"GIT_CONFIG_PARAMETERS=",
		"GIT_CONFIG_COUNT=",
		"GIT_CONFIG_KEY_",
		"GIT_CONFIG_VALUE_",
		"GIT_CONFIG_GLOBAL=",
		"GIT_CONFIG_SYSTEM=",
		"GIT_CONFIG_NOSYSTEM=",
		"GIT_ATTR_NOSYSTEM=",
		"GIT_SSH=",
		"GIT_SSH_COMMAND=",
		"GIT_EXTERNAL_DIFF=",
		"GIT_PAGER=",
		"GIT_EDITOR=",
		"GIT_ASKPASS=",
		"GIT_TERMINAL_PROMPT=",
	}
	base := os.Environ()
	env := make([]string, 0, len(base)+4)
	for _, entry := range base {
		skip := false
		for _, prefix := range blockedPrefixes {
			if strings.HasPrefix(entry, prefix) {
				skip = true
				break
			}
		}
		if !skip {
			env = append(env, entry)
		}
	}
	env = append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	return env
}

func safeGitEnvForContext(ctx context.Context) []string {
	env := safeGitEnv()
	if !isNoLazyFetchContext(ctx) {
		return env
	}
	filtered := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if strings.HasPrefix(entry, "GIT_NO_LAZY_FETCH=") {
			continue
		}
		filtered = append(filtered, entry)
	}
	return append(filtered, "GIT_NO_LAZY_FETCH=1")
}

// appendGitConfigEnv merges key/value Git config overrides into env using
// GIT_CONFIG_COUNT / GIT_CONFIG_KEY_<N> / GIT_CONFIG_VALUE_<N>. Unlike CLI -c
// flags, GIT_CONFIG_KEY_<N> does not split subsection names on '=' (e.g.
// [hook "x=y"]). Fails closed if any key or value cannot be represented in an
// environment variable.
func appendGitConfigEnv(env []string, pairs []gitConfigKV) ([]string, error) {
	if len(pairs) == 0 {
		return env, nil
	}
	existingCount := 0
	out := make([]string, 0, len(env)+len(pairs)*2+1)
	for _, entry := range env {
		if rawCount, ok := strings.CutPrefix(entry, "GIT_CONFIG_COUNT="); ok {
			n, err := strconv.Atoi(strings.TrimSpace(rawCount))
			if err != nil || n < 0 {
				return nil, fmt.Errorf("invalid existing GIT_CONFIG_COUNT %q", rawCount)
			}
			existingCount = n
			continue
		}
		out = append(out, entry)
	}
	idx := existingCount
	for _, kv := range pairs {
		if kv.Key == "" || strings.ContainsAny(kv.Key, "\x00\r\n") {
			return nil, fmt.Errorf("refuse unrepresentable git config key %q in GIT_CONFIG_KEY", kv.Key)
		}
		if strings.ContainsRune(kv.Value, '\x00') {
			return nil, fmt.Errorf("refuse NUL byte in git config value for %q", kv.Key)
		}
		out = append(out,
			fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", idx, kv.Key),
			fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", idx, kv.Value),
		)
		idx++
	}
	out = append(out, fmt.Sprintf("GIT_CONFIG_COUNT=%d", idx))
	return out, nil
}

func gitArgsNoHooks(args ...string) []string {
	out := make([]string, 0, len(args)+8)
	out = append(out,
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.sshCommand=false",
	)
	out = append(out, args...)
	return out
}

func isMutatingGitSubcommand(args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "-c", "-C", "--git-dir", "--work-tree", "--namespace", "--super-prefix", "--config-env":
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		switch arg {
		case "fetch", "checkout", "commit", "update-ref", "add", "merge", "rebase", "pull", "push", "repack", "reset", "switch", "restore", "init", "clone":
			return true
		default:
			return false
		}
	}
	return false
}

// gitHookDisableConfigEntries enumerates any local or included Git 2.52+
// [hook "<name>"] entries in dir and returns GIT_CONFIG_KEY/VALUE overrides
// that neutralize every entry's command, event, and enabled flag without
// executing hooks (including subsection names containing '=').
func gitHookDisableConfigEntries(ctx context.Context, dir string) ([]gitConfigKV, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if runProcess(ctx, "git", gitArgsNoHooks("config", "--includes", "--list", "--name-only", "-z"), processOptions{
		Dir:    dir,
		Env:    safeGitEnvForContext(ctx),
		Stdout: &stdout,
		Stderr: &stderr,
	}) == nil {
		return buildGitHookDisableConfigEntries(parseNullSeparatedGitConfigKeys(stdout.String()))
	}
	return nil, nil
}

func buildGitHookDisableConfigEntries(keys []string) ([]gitConfigKV, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	seenFriendly := make(map[string]struct{})
	seenPlain := make(map[string]struct{})
	var out []gitConfigKV
	for _, key := range keys {
		lower := strings.ToLower(key)
		if !strings.HasPrefix(lower, "hook.") {
			continue
		}
		if strings.ContainsAny(key, "\x00\r\n") {
			return nil, fmt.Errorf("refuse unrepresentable git hook config key %q", key)
		}
		firstDot := strings.IndexByte(key, '.')
		lastDot := strings.LastIndexByte(key, '.')
		if firstDot > 0 && lastDot > firstDot {
			friendly := key[firstDot+1 : lastDot]
			if friendly == "" {
				continue
			}
			if _, dup := seenFriendly[friendly]; dup {
				continue
			}
			seenFriendly[friendly] = struct{}{}
			out = append(out,
				gitConfigKV{Key: "hook." + friendly + ".command", Value: ""},
				gitConfigKV{Key: "hook." + friendly + ".event", Value: ""},
				gitConfigKV{Key: "hook." + friendly + ".enabled", Value: "false"},
			)
		} else if firstDot > 0 {
			if _, dup := seenPlain[lower]; dup {
				continue
			}
			seenPlain[lower] = struct{}{}
			out = append(out, gitConfigKV{Key: key, Value: ""})
		}
	}
	return out, nil
}

func runGitCapture(ctx context.Context, dir string, args ...string) (string, string, error) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	env := safeGitEnvForContext(ctx)
	if isMutatingGitSubcommand(args) {
		hookEntries, hookErr := gitHookDisableConfigEntries(ctx, dir)
		if hookErr != nil {
			return "", "", hookErr
		}
		var envErr error
		env, envErr = appendGitConfigEnv(env, hookEntries)
		if envErr != nil {
			return "", "", envErr
		}
	}
	err := runProcess(ctx, "git", gitArgsNoHooks(args...), processOptions{
		Dir:    dir,
		Env:    env,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), err
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	stdout, stderr, err := runGitCapture(ctx, dir, args...)
	if err != nil {
		if stderr != "" {
			return stdout, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, stderr)
		}
		return stdout, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout, nil
}

func runGitRaw(ctx context.Context, dir string, args ...string) (string, error) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	env := safeGitEnvForContext(ctx)
	if isMutatingGitSubcommand(args) {
		hookEntries, hookErr := gitHookDisableConfigEntries(ctx, dir)
		if hookErr != nil {
			return "", hookErr
		}
		var envErr error
		env, envErr = appendGitConfigEnv(env, hookEntries)
		if envErr != nil {
			return "", envErr
		}
	}
	err := runProcess(ctx, "git", gitArgsNoHooks(args...), processOptions{
		Dir:    dir,
		Env:    env,
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		errText := strings.TrimSpace(stderr.String())
		if errText != "" {
			return stdout.String(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, errText)
		}
		return stdout.String(), fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

func parseNullSeparatedGitConfigKeys(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "\x00")
	keys := make([]string, 0, len(parts))
	for _, entry := range parts {
		if entry == "" {
			continue
		}
		keys = append(keys, entry)
	}
	return keys
}

func gitTopLevel(ctx context.Context, dir string) (string, bool, error) {
	out, _, revErr := runGitCapture(ctx, dir, "rev-parse", "--show-toplevel")
	if revErr == nil && out != "" {
		canonical, evalErr := evalSymlinksOrAbs(out)
		if evalErr != nil {
			return "", false, evalErr
		}
		return canonical, true, nil
	}
	return "", false, nil
}

func gitCommonDir(ctx context.Context, repoPath string) (string, error) {
	out, err := runGit(ctx, repoPath, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("resolve git common dir for %s: %w", repoPath, err)
	}
	return evalSymlinksOrAbs(out)
}

func gitBranchExists(ctx context.Context, repoPath string, branch string) bool {
	if strings.TrimSpace(branch) == "" {
		return false
	}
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
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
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
	if removeErr := removeAllWithRetry(sessionRoot); removeErr != nil {
		return errors.Join(cause, fmt.Errorf("remove incomplete session directory %s: %w", sessionRoot, removeErr))
	}
	return cause
}

func projectKeyForPath(p string) string {
	cleaned := filepath.Clean(p)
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

func evalSymlinksOrAbs(p string) (string, error) {
	absPath, err := filepath.Abs(filepath.Clean(p))
	if err != nil {
		return "", err
	}
	if resolved, evalErr := filepath.EvalSymlinks(absPath); evalErr == nil {
		return resolved, nil
	}
	return absPath, nil
}
