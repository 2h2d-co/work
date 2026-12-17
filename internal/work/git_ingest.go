package work

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	hexObjectDirPattern = regexp.MustCompile(`^[0-9a-f]{2}$`)
	gitSHAPattern       = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	scpRemotePattern    = regexp.MustCompile(`^[a-zA-Z0-9._-]+@[a-zA-Z0-9._-]+:[^\s]+$`)
)

// safeGitEnv returns an unconditionally hardened environment for host-side Git
// commands. Every invocation disables lazy fetches, user-triggered protocols,
// replace objects, system/global config, and interactive prompts.
func safeGitEnv() []string {
	blockedPrefixes := []string{
		"GIT_DIR=", "GIT_WORK_TREE=", "GIT_INDEX_FILE=", "GIT_OBJECT_DIRECTORY=",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=", "GIT_COMMON_DIR=", "GIT_CONFIG=",
		"GIT_CONFIG_PARAMETERS=", "GIT_CONFIG_COUNT=", "GIT_CONFIG_KEY_", "GIT_CONFIG_VALUE_",
		"GIT_CONFIG_GLOBAL=", "GIT_CONFIG_SYSTEM=", "GIT_CONFIG_NOSYSTEM=", "GIT_ATTR_NOSYSTEM=",
		"GIT_SSH=", "GIT_SSH_COMMAND=", "GIT_EXTERNAL_DIFF=", "GIT_PAGER=", "GIT_EDITOR=",
		"GIT_ASKPASS=", "GIT_TERMINAL_PROMPT=", "GIT_NO_LAZY_FETCH=", "GIT_PROTOCOL_FROM_USER=",
		"GIT_NO_REPLACE_OBJECTS=", "LC_ALL=",
	}
	base := os.Environ()
	env := make([]string, 0, len(base)+8)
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
	return append(env,
		"GIT_NO_LAZY_FETCH=1",
		"GIT_PROTOCOL_FROM_USER=0",
		"GIT_NO_REPLACE_OBJECTS=1",
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
}

func hardenedGitArgs(args ...string) []string {
	out := make([]string, 0, len(args)+26)
	out = append(out,
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.sshCommand=false",
		"-c", "core.askPass=false",
		"-c", "core.gitProxy=false",
		"-c", "core.alternateRefsCommand=",
		"-c", "diff.external=",
		"-c", "gc.auto=0",
		"-c", "gc.recentObjectsHook=",
		"-c", "maintenance.auto=false",
		"-c", "credential.helper=",
		"-c", "protocol.allow=never",
		"-c", "protocol.ext.allow=never",
	)
	out = append(out, args...)
	return out
}

type gitConfigKV struct {
	Key   string
	Value string
}

// appendGitConfigEnv appends GIT_CONFIG_KEY_<N> / GIT_CONFIG_VALUE_<N> /
// GIT_CONFIG_COUNT overrides to env. Unlike CLI -c flags, GIT_CONFIG_KEY_<N>
// preserves subsection names containing '=' (e.g. Git 2.56+ [hook "x=y"]).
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
			return nil, fmt.Errorf("refuse unrepresentable git config key %q", kv.Key)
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

func gitSubcommandName(args []string) string {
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
		return arg
	}
	return ""
}

func gitNeutralizeConfigEntries(ctx context.Context, dir string) ([]gitConfigKV, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	if err := runProcess(ctx, "git", hardenedGitArgs("config", "--includes", "--list", "--name-only", "-z"), processOptions{
		Dir:    dir,
		Env:    safeGitEnv(),
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		return nil, fmt.Errorf("inspect git config in %s: %w: %s", dir, err, strings.TrimSpace(stderr.String()))
	}
	if stdout.Len() == 0 {
		return nil, nil
	}
	return buildGitNeutralizeConfigEntries(strings.Split(stdout.String(), "\x00"))
}

func buildGitNeutralizeConfigEntries(keys []string) ([]gitConfigKV, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{})
	add := func(out *[]gitConfigKV, k string, v string) {
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		*out = append(*out, gitConfigKV{Key: k, Value: v})
	}
	var out []gitConfigKV
	for _, key := range keys {
		if key == "" {
			continue
		}
		firstDot := strings.IndexByte(key, '.')
		if firstDot <= 0 {
			continue
		}
		section := strings.ToLower(key[:firstDot])
		if section != "hook" && section != "filter" && section != "diff" && section != "merge" && section != "credential" {
			continue
		}
		if strings.ContainsAny(key, "\x00\r\n") {
			return nil, fmt.Errorf("refuse unrepresentable git config key %q", key)
		}
		lastDot := strings.LastIndexByte(key, '.')
		if lastDot > firstDot {
			sub := key[firstDot+1 : lastDot]
			switch section {
			case "hook":
				add(&out, "hook."+sub+".command", "")
				add(&out, "hook."+sub+".event", "")
				add(&out, "hook."+sub+".enabled", "false")
			case "filter":
				add(&out, "filter."+sub+".clean", "")
				add(&out, "filter."+sub+".smudge", "")
				add(&out, "filter."+sub+".process", "")
			case "diff":
				add(&out, "diff."+sub+".command", "")
				add(&out, "diff."+sub+".textconv", "")
			case "merge":
				add(&out, "merge."+sub+".driver", "")
			case "credential":
				add(&out, "credential."+sub+".helper", "")
			}
		} else if section == "hook" {
			add(&out, key, "")
		}
	}
	return out, nil
}

func runGitExec(ctx context.Context, dir string, stdin string, args ...string) (string, string, error) {
	env := safeGitEnv()
	if sub := gitSubcommandName(args); strings.TrimSpace(dir) != "" && sub != "config" && sub != "init" {
		neutralize, err := gitNeutralizeConfigEntries(ctx, dir)
		if err != nil {
			return "", "", err
		}
		env, err = appendGitConfigEnv(env, neutralize)
		if err != nil {
			return "", "", err
		}
	}
	workDir := strings.TrimSpace(dir)
	if workDir == "" {
		workDir = "/"
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	opts := processOptions{
		Dir:    workDir,
		Env:    env,
		Stdout: &stdout,
		Stderr: &stderr,
	}
	if stdin != "" {
		opts.Stdin = strings.NewReader(stdin)
	}
	err := runProcess(ctx, "git", hardenedGitArgs(args...), opts)
	return stdout.String(), strings.TrimSpace(stderr.String()), err
}

func runGitCapture(ctx context.Context, dir string, args ...string) (string, string, error) {
	stdout, stderr, err := runGitExec(ctx, dir, "", args...)
	return strings.TrimSpace(stdout), stderr, err
}

func formatGitErr(args []string, err error, stderr string) error {
	if stderr != "" {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, stderr)
	}
	return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	stdout, stderr, err := runGitCapture(ctx, dir, args...)
	if err != nil {
		return stdout, formatGitErr(args, err, stderr)
	}
	return stdout, nil
}

func runGitRaw(ctx context.Context, dir string, args ...string) (string, error) {
	stdout, stderr, err := runGitExec(ctx, dir, "", args...)
	if err != nil {
		return stdout, formatGitErr(args, err, stderr)
	}
	return stdout, nil
}

func runGitWithStdin(ctx context.Context, dir string, stdin string, args ...string) (string, error) {
	stdout, stderr, err := runGitExec(ctx, dir, stdin, args...)
	if err != nil {
		return stdout, formatGitErr(args, err, stderr)
	}
	return strings.TrimSpace(stdout), nil
}

// isRealGitRepoDir checks via os.Lstat that dir/.git is a real directory
// (never a symlink and never a gitdir: pointer file).
func isRealGitRepoDir(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, ".git"))
	if err != nil {
		return false
	}
	return info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

// isInsideGitDirOrBare detects bare Git repositories or directories inside .git.
func isInsideGitDirOrBare(dir string) bool {
	cleaned := filepath.Clean(dir)
	for _, seg := range strings.Split(filepath.ToSlash(cleaned), "/") {
		if seg == ".git" {
			return true
		}
	}
	// Bare repository heuristic: HEAD file + objects/ + refs/ directly in dir.
	if headInfo, err := os.Lstat(filepath.Join(cleaned, "HEAD")); err == nil && headInfo.Mode().IsRegular() {
		if objInfo, err := os.Lstat(filepath.Join(cleaned, "objects")); err == nil && objInfo.IsDir() {
			if refInfo, err := os.Lstat(filepath.Join(cleaned, "refs")); err == nil && refInfo.IsDir() {
				return true
			}
		}
	}
	return false
}

// validateSourceGitRepo enforces Rule 3: source/.git MUST be a real directory
// (structurally rejecting gitdir: pointer files, .git symlinks, bare repos,
// and .git subdirectories).
func validateSourceGitRepo(src string) error {
	cleaned := filepath.Clean(strings.TrimSpace(src))
	if cleaned == "" {
		return errors.New("source repository path is required")
	}
	if isInsideGitDirOrBare(cleaned) {
		return fmt.Errorf("source path %s is a bare repository or inside .git; pass a repository working tree", cleaned)
	}
	gitPath := filepath.Join(cleaned, ".git")
	info, err := os.Lstat(gitPath)
	if err != nil {
		return fmt.Errorf("source %s is not a git repository (missing .git directory): %w", cleaned, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refuse symlinked .git entry in %s", cleaned)
	}
	if !info.IsDir() {
		return fmt.Errorf("refuse non-directory .git file in %s (linked worktrees and gitdir pointer files are not supported)", cleaned)
	}
	return nil
}

type ingestRepoOptions struct {
	SourceRepo string
	RelPath    string
	RepoName   string
	StageRepo  string
	ReviewDir  string
	Branch     string
	BaseRef    string
	CopyEnv    bool
}

func reviewRepoKeyForRel(relPath string) string {
	cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(relPath))))
	if cleaned == "" || cleaned == "." {
		return "root"
	}
	sum := sha256.Sum256([]byte(cleaned))
	return slugifyName(cleaned) + "-" + hex.EncodeToString(sum[:4])
}

func wrapGitPrepError(msg string, err error) error {
	if err == nil {
		return nil
	}
	if _, ok := extractCLIError(err); ok {
		return err
	}
	return newCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Sprintf("%s: %v", msg, err), err)
}

// checkNotShallowOrPromisor rejects shallow clones and partial/promisor clones
// because objects-only ingestion requires a complete local object database.
func checkNotShallowOrPromisor(ctx context.Context, srcRepo string) error {
	srcGitDir := filepath.Join(filepath.Clean(srcRepo), ".git")
	gitRoot, err := openRealDirRoot(srcGitDir, "source .git directory")
	if err != nil {
		return wrapGitPrepError("inspect source .git directory", err)
	}
	defer func() { _ = gitRoot.Close() }()

	if shallowInfo, statErr := gitRoot.Lstat("shallow"); statErr == nil {
		if shallowInfo.Mode()&os.ModeSymlink != 0 || !shallowInfo.Mode().IsRegular() {
			return newCLIError(
				ExitPrepFailed,
				ErrCodePrepFailed,
				fmt.Sprintf("source repository %s has a non-regular .git/shallow entry; a full clone is required", srcRepo),
				nil,
			)
		}
		shallowBytes, readErr := gitRoot.ReadFile("shallow")
		if readErr != nil {
			return wrapGitPrepError("read source .git/shallow", readErr)
		}
		if strings.TrimSpace(string(shallowBytes)) != "" {
			return newCLIError(
				ExitPrepFailed,
				ErrCodePrepFailed,
				fmt.Sprintf("source repository %s is a shallow clone (.git/shallow is non-empty); run `git fetch --unshallow` or use a full clone", srcRepo),
				nil,
			)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return wrapGitPrepError("stat source .git/shallow", statErr)
	}

	packDir := filepath.Join(srcGitDir, "objects", "pack")
	if packEntries, readErr := os.ReadDir(packDir); readErr == nil {
		for _, entry := range packEntries {
			if strings.HasSuffix(entry.Name(), ".promisor") {
				return newCLIError(
					ExitPrepFailed,
					ErrCodePrepFailed,
					fmt.Sprintf("source repository %s is a partial/promisor clone (found objects/pack/%s); a full clone is required (run `git fetch --unshallow` or re-clone without --filter)", srcRepo, entry.Name()),
					nil,
				)
			}
		}
	}

	srcConfigPath := filepath.Join(srcGitDir, "config")
	if cfgInfo, statErr := gitRoot.Lstat("config"); statErr == nil && cfgInfo.Mode()&os.ModeSymlink == 0 && cfgInfo.Mode().IsRegular() {
		raw, cfgErr := runGitRaw(ctx, "", "config", "--no-includes", "--file", srcConfigPath, "--list", "-z")
		if cfgErr == nil && raw != "" {
			for _, entry := range strings.Split(raw, "\x00") {
				if entry == "" {
					continue
				}
				key, val, ok := strings.Cut(entry, "\n")
				if !ok {
					continue
				}
				lowerKey := strings.ToLower(strings.TrimSpace(key))
				trimmedVal := strings.TrimSpace(val)
				if (strings.HasSuffix(lowerKey, ".promisor") && strings.EqualFold(trimmedVal, "true")) ||
					(lowerKey == "extensions.partialclone" && trimmedVal != "") {
					return newCLIError(
						ExitPrepFailed,
						ErrCodePrepFailed,
						fmt.Sprintf("source repository %s is a partial/promisor clone (%s = %s); a full clone is required (run `git fetch --unshallow` or re-clone without --filter)", srcRepo, key, trimmedVal),
						nil,
					)
				}
			}
		}
	}

	return nil
}

// ingestPrivateRepo implements Rule 3 Objects-Only Private Git Ingestion:
//  1. Validates src/.git is a real directory (Lstat IsDir && !Symlink) and rejects shallow/promisor repos.
//  2. Initializes a fresh git repo in StageRepo.
//  3. CoW-copies ONLY objects/pack/* and objects/[0-9a-f][0-9a-f]/* (or falls
//     back to `fetch --no-tags --no-recurse-submodules` when alternates exist).
//  4. Transfers refs/heads, refs/tags, refs/remotes via `for-each-ref | update-ref --stdin`.
//  5. Writes a clean static .git/config preserving only validated identity and non-ext:: remotes.
//  6. Checks out `-B <branch> <baseCommit>` with `-c core.attributesFile=/dev/null`.
//  7. Seeds the host-private bare review repo under ReviewDir/<key>.git with baseCommit.
func ingestPrivateRepo(ctx context.Context, opts ingestRepoOptions) (SessionRepo, error) {
	if err := validateSourceGitRepo(opts.SourceRepo); err != nil {
		return SessionRepo{}, wrapGitPrepError("validate source repository", err)
	}
	if err := checkNotShallowOrPromisor(ctx, opts.SourceRepo); err != nil {
		return SessionRepo{}, err
	}

	baseRef := strings.TrimSpace(opts.BaseRef)
	if baseRef == "" {
		baseRef = "HEAD"
	}
	baseCommit, err := gitResolveCommit(ctx, opts.SourceRepo, baseRef)
	if err != nil {
		return SessionRepo{}, wrapGitPrepError("resolve base commit", err)
	}
	if !gitSHAPattern.MatchString(baseCommit) {
		return SessionRepo{}, newCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Sprintf("unexpected commit hash %q resolved from %q", baseCommit, baseRef), nil)
	}

	if err := os.MkdirAll(opts.StageRepo, 0o700); err != nil {
		return SessionRepo{}, fmt.Errorf("create staged repo dir: %w", err)
	}
	if _, err := runGit(ctx, opts.StageRepo, "init", "--quiet"); err != nil {
		return SessionRepo{}, wrapGitPrepError("init private repo", err)
	}

	srcGitDir := filepath.Join(opts.SourceRepo, ".git")
	stageGitDir := filepath.Join(opts.StageRepo, ".git")
	alternatesPath := filepath.Join(srcGitDir, "objects", "info", "alternates")
	_, altErr := os.Lstat(alternatesPath)
	hasAlternates := altErr == nil

	if hasAlternates {
		// Never copy host alternates; fetch only the required commit objects cleanly.
		if _, err := runGit(ctx, opts.StageRepo,
			"-c", "protocol.file.allow=always",
			"fetch", "--no-tags", "--no-recurse-submodules", "--", opts.SourceRepo, baseCommit,
		); err != nil {
			return SessionRepo{}, wrapGitPrepError(fmt.Sprintf("fetch objects from alternates repo %s", opts.SourceRepo), err)
		}
		if _, err := runGit(ctx, opts.StageRepo, "update-ref", "refs/heads/"+opts.Branch, baseCommit); err != nil {
			return SessionRepo{}, wrapGitPrepError(fmt.Sprintf("pin branch ref %s", opts.Branch), err)
		}
	} else {
		if err := copyGitObjectsOnly(filepath.Join(srcGitDir, "objects"), filepath.Join(stageGitDir, "objects")); err != nil {
			return SessionRepo{}, wrapGitPrepError(fmt.Sprintf("copy git objects from %s", opts.SourceRepo), err)
		}
		if err := copySafeRefs(ctx, opts.SourceRepo, opts.StageRepo); err != nil {
			return SessionRepo{}, wrapGitPrepError(fmt.Sprintf("copy git refs from %s", opts.SourceRepo), err)
		}
	}

	cleanConfig := buildCleanPrivateGitConfig(ctx, filepath.Join(srcGitDir, "config"))
	if err := atomicWritePrivateFile(filepath.Join(stageGitDir, "config"), []byte(cleanConfig)); err != nil {
		return SessionRepo{}, fmt.Errorf("write private git config: %w", err)
	}

	if _, err := runGit(ctx, opts.StageRepo,
		"-c", "core.attributesFile=/dev/null",
		"checkout", "--force", "-B", opts.Branch, baseCommit,
	); err != nil {
		return SessionRepo{}, wrapGitPrepError(fmt.Sprintf("checkout %s at %s", opts.Branch, shortCommitSHA(baseCommit)), err)
	}

	reviewKey := reviewRepoKeyForRel(opts.RelPath)
	if err := initReviewRepo(ctx, opts.ReviewDir, reviewKey, filepath.Join(stageGitDir, "objects"), opts.StageRepo, baseCommit); err != nil {
		return SessionRepo{}, wrapGitPrepError(fmt.Sprintf("initialize review repo for %s", opts.RepoName), err)
	}

	if opts.CopyEnv {
		if err := copyEnvFilesSafely(opts.SourceRepo, opts.StageRepo); err != nil {
			return SessionRepo{}, wrapGitPrepError(fmt.Sprintf("copy .env files from %s", opts.SourceRepo), err)
		}
	}

	return SessionRepo{
		Name:          opts.RepoName,
		RelPath:       opts.RelPath,
		SourcePath:    opts.SourceRepo,
		Branch:        opts.Branch,
		BaseCommit:    baseCommit,
		ReviewRepoKey: reviewKey,
	}, nil
}

// copyGitObjectsOnly copies ONLY regular files under objects/pack/* and
// objects/[0-9a-f][0-9a-f]/* via CoW, skipping all symlinks, info/alternates,
// hooks, modules, and every non-object administrative file.
func copyGitObjectsOnly(srcObjectsDir string, dstObjectsDir string) error {
	entries, err := os.ReadDir(srcObjectsDir)
	if err != nil {
		return fmt.Errorf("read git objects dir %s: %w", srcObjectsDir, err)
	}
	var jobs []cloneFileJob
	for _, entry := range entries {
		name := entry.Name()
		if name != "pack" && !hexObjectDirPattern.MatchString(name) {
			continue
		}
		srcSub := filepath.Join(srcObjectsDir, name)
		subInfo, statErr := os.Lstat(srcSub)
		if statErr != nil || subInfo.Mode()&os.ModeSymlink != 0 || !subInfo.IsDir() {
			continue
		}
		dstSub := filepath.Join(dstObjectsDir, name)
		if err := os.MkdirAll(dstSub, 0o700); err != nil {
			return err
		}
		subEntries, readErr := os.ReadDir(srcSub)
		if readErr != nil {
			return readErr
		}
		for _, sub := range subEntries {
			subName := sub.Name()
			if err := validateRootEntryName(subName); err != nil {
				continue
			}
			srcFile := filepath.Join(srcSub, subName)
			fileInfo, fErr := os.Lstat(srcFile)
			if fErr != nil || fileInfo.Mode()&os.ModeSymlink != 0 || !fileInfo.Mode().IsRegular() {
				continue
			}
			jobs = append(jobs, cloneFileJob{
				srcPath: srcFile,
				dstPath: filepath.Join(dstSub, subName),
				perm:    0o600,
			})
		}
	}
	return runCloneFileJobs(jobs, cloneFileCoW)
}

func isAllowedIngestRef(refName string) bool {
	if strings.ContainsAny(refName, " \t\r\n\x00") || strings.Contains(refName, "..") {
		return false
	}
	return strings.HasPrefix(refName, "refs/heads/") ||
		strings.HasPrefix(refName, "refs/tags/") ||
		strings.HasPrefix(refName, "refs/remotes/")
}

func copySafeRefs(ctx context.Context, srcRepo string, dstRepo string) error {
	out, err := runGitRaw(ctx, srcRepo,
		"for-each-ref",
		"--format=%(objectname) %(refname)",
		"refs/heads", "refs/tags", "refs/remotes",
	)
	if err != nil {
		return err
	}
	var stdinBuf strings.Builder
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		sha, refName, ok := strings.Cut(trimmed, " ")
		if !ok || !gitSHAPattern.MatchString(sha) || !isAllowedIngestRef(refName) {
			continue
		}
		_, _ = fmt.Fprintf(&stdinBuf, "update %s %s\n", refName, sha)
	}
	if stdinBuf.Len() == 0 {
		return nil
	}
	_, err = runGitWithStdin(ctx, dstRepo, stdinBuf.String(), "update-ref", "--stdin")
	return err
}

func isSafeGitRemoteURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "-") || !isSafeGitConfigValue(trimmed) {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "ext::") || strings.Contains(lower, "fd::") || strings.HasPrefix(lower, "file:") {
		return false
	}
	for _, prefix := range []string{"https://", "http://", "ssh://", "git://"} {
		if strings.HasPrefix(lower, prefix) {
			parsed, err := url.Parse(trimmed)
			if err != nil || parsed.Host == "" {
				return false
			}
			if parsed.User != nil {
				if prefix != "ssh://" {
					return false
				}
				if _, hasPass := parsed.User.Password(); hasPass {
					return false
				}
			}
			return true
		}
	}
	return scpRemotePattern.MatchString(trimmed)
}

func isSafeGitConfigValue(val string) bool {
	for i := 0; i < len(val); i++ {
		if val[i] < 0x20 || val[i] == 0x7f {
			return false
		}
	}
	return true
}

func formatGitConfigValue(val string) string {
	var b strings.Builder
	b.Grow(len(val) + 2)
	b.WriteByte('"')
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		default:
			b.WriteByte(val[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

func isValidGitRemoteName(name string) bool {
	if name == "" || !isSafeGitConfigValue(name) || strings.ContainsAny(name, " \t\"\\[]") {
		return false
	}
	return true
}

// buildCleanPrivateGitConfig reads ONLY allowlisted identity and safe remote
// URLs directly from srcConfigPath (with --no-includes) and synthesizes a
// clean static .git/config containing zero hooks, filters, or arbitrary keys.
func buildCleanPrivateGitConfig(ctx context.Context, srcConfigPath string) string {
	var userName, userEmail, pushDefault string
	type remoteInfo struct {
		url     string
		pushURL string
	}
	remotes := make(map[string]*remoteInfo)

	if info, statErr := os.Lstat(srcConfigPath); statErr == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
		raw, err := runGitRaw(ctx, "", "config", "--no-includes", "--file", srcConfigPath, "--list", "-z")
		if err == nil && raw != "" {
			for _, entry := range strings.Split(raw, "\x00") {
				if entry == "" {
					continue
				}
				key, val, ok := strings.Cut(entry, "\n")
				if !ok || !isSafeGitConfigValue(val) {
					continue
				}
				switch {
				case key == "user.name":
					userName = val
				case key == "user.email":
					userEmail = val
				case key == "remote.pushdefault":
					if isValidGitRemoteName(val) {
						pushDefault = val
					}
				case strings.HasPrefix(key, "remote."):
					rest := strings.TrimPrefix(key, "remote.")
					lastDot := strings.LastIndexByte(rest, '.')
					if lastDot <= 0 || lastDot == len(rest)-1 {
						continue
					}
					rName := rest[:lastDot]
					field := rest[lastDot+1:]
					if !isValidGitRemoteName(rName) || !isSafeGitRemoteURL(val) {
						continue
					}
					ri := remotes[rName]
					if ri == nil {
						ri = &remoteInfo{}
						remotes[rName] = ri
					}
					switch field {
					case "url":
						ri.url = val
					case "pushurl":
						ri.pushURL = val
					}
				}
			}
		}
	}

	var b strings.Builder
	b.WriteString("[core]\n")
	b.WriteString("\trepositoryformatversion = 0\n")
	b.WriteString("\tfilemode = true\n")
	b.WriteString("\tbare = false\n")
	b.WriteString("\tlogallrefupdates = true\n")
	if userName != "" || userEmail != "" {
		b.WriteString("[user]\n")
		if userName != "" {
			_, _ = fmt.Fprintf(&b, "\tname = %s\n", formatGitConfigValue(userName))
		}
		if userEmail != "" {
			_, _ = fmt.Fprintf(&b, "\temail = %s\n", formatGitConfigValue(userEmail))
		}
	}
	if pushDefault != "" {
		_, _ = fmt.Fprintf(&b, "[remote]\n\tpushDefault = %s\n", formatGitConfigValue(pushDefault))
	}
	remoteNames := make([]string, 0, len(remotes))
	for rName := range remotes {
		remoteNames = append(remoteNames, rName)
	}
	sort.Strings(remoteNames)
	for _, rName := range remoteNames {
		ri := remotes[rName]
		if ri.url == "" && ri.pushURL == "" {
			continue
		}
		_, _ = fmt.Fprintf(&b, "[remote %q]\n", rName)
		if ri.url != "" {
			_, _ = fmt.Fprintf(&b, "\turl = %s\n", formatGitConfigValue(ri.url))
			_, _ = fmt.Fprintf(&b, "\tfetch = +refs/heads/*:refs/remotes/%s/*\n", rName)
		}
		if ri.pushURL != "" {
			_, _ = fmt.Fprintf(&b, "\tpushurl = %s\n", formatGitConfigValue(ri.pushURL))
		}
	}
	return b.String()
}

// initReviewRepo creates a host-private bare Git repository under reviewDir/<key>.git
// seeded with baseCommit so host status/diff/fetch never touch container .git metadata.
func initReviewRepo(ctx context.Context, reviewDir string, repoKey string, cleanObjectsDir string, stageRepo string, baseCommit string) error {
	if err := os.MkdirAll(reviewDir, 0o700); err != nil {
		return err
	}
	reviewRepo := filepath.Join(reviewDir, repoKey+".git")
	if err := os.MkdirAll(reviewRepo, 0o700); err != nil {
		return err
	}
	if _, err := runGit(ctx, reviewRepo, "init", "--bare", "--quiet"); err != nil {
		return err
	}
	if err := copyGitObjectsOnly(cleanObjectsDir, filepath.Join(reviewRepo, "objects")); err != nil {
		if _, fetchErr := runGit(ctx, reviewRepo,
			"-c", "protocol.file.allow=always",
			"fetch", "--no-tags", "--no-recurse-submodules", "--", stageRepo, baseCommit,
		); fetchErr != nil {
			return errors.Join(err, fetchErr)
		}
	}
	if _, err := runGit(ctx, reviewRepo, "update-ref", "refs/work-base/commit", baseCommit); err != nil {
		return err
	}
	return nil
}

// copyEnvFilesSafely copies top-level .env and .env.* regular files from srcDir
// into dstDir strictly through *os.Root without following symlinks.
func copyEnvFilesSafely(srcDir string, dstDir string) error {
	srcRoot, err := openRealDirRoot(srcDir, "source directory")
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()
	dstRoot, err := openRealDirRoot(dstDir, "destination directory")
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()

	entries, err := readDirInRoot(srcRoot)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name != ".env" && !strings.HasPrefix(name, ".env.") {
			continue
		}
		info, lstatErr := srcRoot.Lstat(name)
		if lstatErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		srcPath := filepath.Join(srcDir, name)
		if err := copyFileToRoot(srcPath, dstRoot, name, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func validateBaseRef(ref string) error {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "-") {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid --base ref %q: must not start with '-'", ref), nil)
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] <= 0x20 || trimmed[i] == 0x7f {
			return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid --base ref %q: must not contain whitespace or control characters", ref), nil)
		}
	}
	return nil
}

func gitResolveCommit(ctx context.Context, repoPath string, ref string) (string, error) {
	if err := validateBaseRef(ref); err != nil {
		return "", err
	}
	target := strings.TrimSpace(ref)
	if target == "" {
		target = "HEAD"
	}
	out, err := runGit(ctx, repoPath, "rev-parse", "--verify", "--end-of-options", target+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve git ref %q in %s: %w", target, repoPath, err)
	}
	return strings.TrimSpace(out), nil
}

func shortCommitSHA(sha string) string {
	trimmed := strings.TrimSpace(sha)
	if len(trimmed) > 12 {
		return trimmed[:12]
	}
	return trimmed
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

func defaultWorkBranch(sessionName string) string {
	return "work/" + slugifyName(sessionName)
}

var skippedWorkspaceDirs = map[string]struct{}{
	".git": {}, "node_modules": {}, ".venv": {}, "venv": {},
	"target": {}, "dist": {}, "build": {}, ".cache": {},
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
		if isRealGitRepoDir(childPath) {
			repos = append(repos, name)
			continue
		}
		if strings.HasPrefix(name, ".") {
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
			if isRealGitRepoDir(subPath) {
				repos = append(repos, filepath.ToSlash(filepath.Join(name, subName)))
			}
		}
	}
	sort.Strings(repos)
	return repos, nil
}
