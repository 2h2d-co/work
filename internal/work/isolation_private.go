package work

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const rollbackCleanupTimeout = 15 * time.Second

var privateGitSkippedTopEntries = map[string]struct{}{
	"config":           {},
	"worktrees":        {},
	"hooks":            {},
	"index":            {},
	"index.lock":       {},
	"HEAD.lock":        {},
	"config.lock":      {},
	"commondir":        {},
	"gitdir":           {},
	"config.worktree":  {},
	"MERGE_HEAD":       {},
	"MERGE_MSG":        {},
	"MERGE_MODE":       {},
	"CHERRY_PICK_HEAD": {},
	"REBASE_HEAD":      {},
	"REVERT_HEAD":      {},
	"ORIG_HEAD":        {},
	"FETCH_HEAD":       {},
	"rebase-merge":     {},
	"rebase-apply":     {},
}

func createPrivateGitRepo(
	ctx context.Context,
	repoName string,
	sourceRepo string,
	destPath string,
	branch string,
	baseRef string,
) (attachedRepo, error) {
	return createPrivateGitRepoWithOptions(ctx, repoName, sourceRepo, destPath, branch, baseRef, false)
}

func createPrivateGitRepoWithOptions(
	ctx context.Context,
	repoName string,
	sourceRepo string,
	destPath string,
	branch string,
	baseRef string,
	preserveStash bool,
) (attachedRepo, error) {
	canonicalSource, err := evalSymlinksOrAbs(sourceRepo)
	if err != nil {
		return attachedRepo{}, fmt.Errorf("resolve source repo %s: %w", sourceRepo, err)
	}
	commonDir, err := gitCommonDir(ctx, canonicalSource)
	if err != nil {
		return attachedRepo{}, err
	}

	var baseCommit string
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
	} else {
		baseCommit, err = gitResolveCommit(ctx, canonicalSource, trimmedBase)
		if err != nil {
			return attachedRepo{}, err
		}
	}

	if err := rejectSymlinkPathOrParent(destPath); err != nil {
		return attachedRepo{}, fmt.Errorf("refuse private repo path %s: %w", destPath, err)
	}
	parentDir := filepath.Dir(destPath)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return attachedRepo{}, fmt.Errorf("create private repo parent %s: %w", parentDir, err)
	}
	canonicalParent, err := evalSymlinksOrAbs(parentDir)
	if err != nil {
		return attachedRepo{}, err
	}
	canonicalDest := filepath.Join(canonicalParent, filepath.Base(destPath))
	if err := rejectSymlinkPathOrParent(canonicalDest); err != nil {
		return attachedRepo{}, fmt.Errorf("refuse private repo path %s: %w", canonicalDest, err)
	}

	if err := os.Mkdir(canonicalDest, 0o750); err != nil {
		return attachedRepo{}, fmt.Errorf("create private repo directory %s: %w", canonicalDest, err)
	}
	cleanupOnErr := func(cause error) (attachedRepo, error) {
		_ = removeAllWithRetry(canonicalDest)
		return attachedRepo{}, cause
	}

	destGitDir := filepath.Join(canonicalDest, ".git")
	if err := clonePrivateGitDirWithContext(ctx, commonDir, destGitDir, preserveStash); err != nil {
		return cleanupOnErr(fmt.Errorf("clone git metadata for %s: %w", canonicalSource, err))
	}
	if !preserveStash {
		stripInheritedPrivateStash(ctx, canonicalDest, destGitDir)
	}
	if _, err := runGit(ctx, canonicalDest, "checkout", "--force", "-B", branch, baseCommit); err != nil {
		return cleanupOnErr(fmt.Errorf("checkout private branch %s at %s: %w", branch, canonicalDest, err))
	}

	return attachedRepo{
		Name:         repoName,
		SourcePath:   canonicalSource,
		WorktreePath: canonicalDest,
		Branch:       branch,
		BaseCommit:   baseCommit,
	}, nil
}

// clonePrivateGitDir creates an isolated CoW copy of a host repository's .git
// directory inside a host-private staging directory, writing a fresh minimal
// allowlisted .git/config and materializing any shared alternates before
// stripping unsafe/ephemeral entries and symlinks.
func clonePrivateGitDir(commonDir string, destGitDir string, preserveStash bool) error {
	return clonePrivateGitDirWithContext(context.Background(), commonDir, destGitDir, preserveStash)
}

func clonePrivateGitDirWithContext(ctx context.Context, commonDir string, destGitDir string, preserveStash bool) error {
	cleanSrc := filepath.Clean(commonDir)
	cleanDst := filepath.Clean(destGitDir)

	if err := cloneDirNative(cleanSrc, cleanDst); err == nil {
		if stripErr := stripClonedPrivateGitDir(cleanDst); stripErr != nil {
			_ = removeAllWithRetry(cleanDst)
			return stripErr
		}
	} else {
		_ = removeAllWithRetry(cleanDst)

		if err := os.Mkdir(cleanDst, 0o750); err != nil {
			return err
		}
		entries, err := os.ReadDir(cleanSrc)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if _, skip := privateGitSkippedTopEntries[name]; skip {
				continue
			}
			srcEntry := filepath.Join(cleanSrc, name)
			dstEntry := filepath.Join(cleanDst, name)
			info, lstatErr := os.Lstat(srcEntry)
			if lstatErr != nil {
				return lstatErr
			}
			if info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			switch {
			case info.IsDir():
				if err := cloneTreeCoWNoSymlinks(srcEntry, dstEntry); err != nil {
					return err
				}
			case info.Mode().IsRegular():
				if err := cloneFileCoW(srcEntry, dstEntry, info.Mode().Perm()); err != nil {
					return err
				}
			}
		}
	}

	if err := writeAllowlistedPrivateGitConfig(ctx, cleanSrc, cleanDst); err != nil {
		_ = removeAllWithRetry(cleanDst)
		return err
	}
	if !preserveStash {
		for _, rel := range []string{
			filepath.Join("refs", "stash"),
			filepath.Join("logs", "refs", "stash"),
		} {
			if err := os.Remove(filepath.Join(cleanDst, rel)); err != nil && !errors.Is(err, os.ErrNotExist) {
				_ = removeAllWithRetry(cleanDst)
				return err
			}
		}
	}
	if err := materializeSharedAlternates(ctx, cleanSrc, cleanDst); err != nil {
		_ = removeAllWithRetry(cleanDst)
		return err
	}
	if err := finalizePrivateGitDir(cleanDst, preserveStash); err != nil {
		_ = removeAllWithRetry(cleanDst)
		return err
	}
	return nil
}

func stripClonedPrivateGitDir(destGitDir string) error {
	for name := range privateGitSkippedTopEntries {
		if err := removeAllWithRetry(filepath.Join(destGitDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// Strip any symlinks that existed inside the host .git directory so the
	// cloned metadata cannot point outside the session.
	var symlinks []string
	if err := filepath.WalkDir(destGitDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == destGitDir {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			symlinks = append(symlinks, p)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, linkPath := range symlinks {
		if err := os.Remove(linkPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func isLowerHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')
}

func isGitObjectsDir(dir string) bool {
	altRoot, err := openRealDirRoot(dir, "git alternate objects")
	if err != nil {
		return false
	}
	defer func() { _ = altRoot.Close() }()
	if info, statErr := altRoot.Stat("pack"); statErr == nil && info.IsDir() {
		return true
	}
	entries, err := readDirInRoot(altRoot)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() && len(name) == 2 && isLowerHexDigit(name[0]) && isLowerHexDigit(name[1]) {
			return true
		}
	}
	return false
}

// materializeSharedAlternates repacks objects from valid host `git clone --shared`
// alternates into destGitDir BEFORE finalizePrivateGitDir strips alternates,
// using the freshly written allowlisted .git/config and with hooks disabled.
func materializeSharedAlternates(ctx context.Context, commonDir string, destGitDir string) error {
	srcRoot, err := openRealDirRoot(commonDir, "source git dir")
	if err != nil {
		return err
	}
	defer func() { _ = srcRoot.Close() }()

	srcInfoRoot, err := openRealSubpathRoot(srcRoot, "objects/info", "source git objects/info")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = srcInfoRoot.Close() }()

	data, err := readRegularFileInRoot(srcInfoRoot, "alternates")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	srcObjDir := filepath.Join(commonDir, "objects")
	var resolvedLines []string
	for _, rawLine := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		altPath := line
		if !filepath.IsAbs(altPath) {
			altPath = filepath.Clean(filepath.Join(srcObjDir, altPath))
		}
		if isGitObjectsDir(altPath) {
			resolvedLines = append(resolvedLines, altPath)
		}
	}
	if len(resolvedLines) == 0 {
		return nil
	}

	dstRoot, err := openRealDirRoot(destGitDir, "private git dir")
	if err != nil {
		return err
	}
	defer func() { _ = dstRoot.Close() }()

	dstInfoRoot, err := ensureDirInRootMode(dstRoot, "objects/info", 0o750)
	if err != nil {
		return err
	}
	defer func() { _ = dstInfoRoot.Close() }()

	if err := atomicWritePrivateFileInRoot(dstInfoRoot, "alternates", []byte(strings.Join(resolvedLines, "\n")+"\n")); err != nil {
		return err
	}
	if _, stderr, err := runGitCapture(ctx, destGitDir, "--git-dir", destGitDir, "repack", "-a", "-d", "-q"); err != nil {
		if stderr != "" {
			return fmt.Errorf("materialize shared git alternates: %w: %s", err, stderr)
		}
		return fmt.Errorf("materialize shared git alternates: %w", err)
	}
	return nil
}

func finalizePrivateGitDir(destGitDir string, preserveStash bool) error {
	for _, rel := range []string{
		filepath.Join("objects", "info", "alternates"),
		filepath.Join("objects", "info", "http-alternates"),
	} {
		if err := os.Remove(filepath.Join(destGitDir, rel)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if !preserveStash {
		for _, rel := range []string{
			filepath.Join("refs", "stash"),
			filepath.Join("logs", "refs", "stash"),
		} {
			if err := os.Remove(filepath.Join(destGitDir, rel)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	if err := os.Mkdir(filepath.Join(destGitDir, "hooks"), 0o750); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

type privateGitRemoteConfig struct {
	urls        []string
	fetches     []string
	rejectedURL bool
}

type privateGitBranchConfig struct {
	remote string
	merges []string
}

func isSafeGitConfigString(v string) bool {
	return v != "" && !strings.ContainsAny(v, "\x00\r\n")
}

func formatGitConfigSubsection(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for i := 0; i < len(name); i++ {
		switch name[i] {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteByte(name[i])
		default:
			b.WriteByte(name[i])
		}
	}
	return b.String()
}

func formatGitConfigValue(val string) string {
	needsQuote := strings.HasPrefix(val, " ") || strings.HasPrefix(val, "\t") ||
		strings.HasSuffix(val, " ") || strings.HasSuffix(val, "\t") ||
		strings.ContainsAny(val, `#;"\`)
	if !needsQuote {
		return val
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteByte(val[i])
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteByte(val[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

// writeAllowlistedPrivateGitConfig replaces destGitDir/config with a fresh
// minimal allowlisted Git config containing ONLY safe repository format,
// extension, remote, and branch tracking entries read from commonDir/config
// with --no-includes.
func writeAllowlistedPrivateGitConfig(ctx context.Context, commonDir string, destGitDir string) error {
	repoFormatVersion := "0"
	fileMode := "true"
	var objectFormat string
	var refStorage string
	remotes := make(map[string]*privateGitRemoteConfig)
	branches := make(map[string]*privateGitBranchConfig)

	srcConfig := filepath.Join(commonDir, "config")
	if info, err := os.Lstat(srcConfig); err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() {
		if raw, listErr := runGitRaw(ctx, destGitDir, "config", "--no-includes", "--file", srcConfig, "--list", "-z"); listErr == nil && raw != "" {
			for _, entry := range strings.Split(raw, "\x00") {
				if entry == "" {
					continue
				}
				key, val, hasVal := strings.Cut(entry, "\n")
				if !hasVal {
					val = "true"
				}
				lowerKey := strings.ToLower(key)
				switch {
				case lowerKey == "core.repositoryformatversion":
					if strings.TrimSpace(val) == "1" {
						repoFormatVersion = "1"
					} else {
						repoFormatVersion = "0"
					}
				case lowerKey == "core.filemode":
					switch strings.ToLower(strings.TrimSpace(val)) {
					case "true":
						fileMode = "true"
					case "false":
						fileMode = "false"
					}
				case lowerKey == "extensions.objectformat":
					switch strings.ToLower(strings.TrimSpace(val)) {
					case "sha1", "sha256":
						objectFormat = strings.ToLower(strings.TrimSpace(val))
					}
				case lowerKey == "extensions.refstorage":
					switch strings.ToLower(strings.TrimSpace(val)) {
					case "files", "reftable":
						refStorage = strings.ToLower(strings.TrimSpace(val))
					}
				case strings.HasPrefix(lowerKey, "remote.") && strings.HasSuffix(lowerKey, ".url"):
					name := key[len("remote.") : len(key)-len(".url")]
					if !isSafeGitConfigString(name) {
						continue
					}
					r := remotes[name]
					if r == nil {
						r = &privateGitRemoteConfig{}
						remotes[name] = r
					}
					trimmedVal := strings.TrimSpace(val)
					if !isSafeGitConfigString(trimmedVal) || strings.HasPrefix(strings.ToLower(trimmedVal), "ext::") {
						r.rejectedURL = true
						continue
					}
					r.urls = append(r.urls, trimmedVal)
				case strings.HasPrefix(lowerKey, "remote.") && strings.HasSuffix(lowerKey, ".fetch"):
					name := key[len("remote.") : len(key)-len(".fetch")]
					if !isSafeGitConfigString(name) || !isSafeGitConfigString(val) {
						continue
					}
					r := remotes[name]
					if r == nil {
						r = &privateGitRemoteConfig{}
						remotes[name] = r
					}
					r.fetches = append(r.fetches, val)
				case strings.HasPrefix(lowerKey, "branch.") && strings.HasSuffix(lowerKey, ".remote"):
					name := key[len("branch.") : len(key)-len(".remote")]
					if !isSafeGitConfigString(name) || !isSafeGitConfigString(val) {
						continue
					}
					b := branches[name]
					if b == nil {
						b = &privateGitBranchConfig{}
						branches[name] = b
					}
					b.remote = val
				case strings.HasPrefix(lowerKey, "branch.") && strings.HasSuffix(lowerKey, ".merge"):
					name := key[len("branch.") : len(key)-len(".merge")]
					if !isSafeGitConfigString(name) || !isSafeGitConfigString(val) {
						continue
					}
					b := branches[name]
					if b == nil {
						b = &privateGitBranchConfig{}
						branches[name] = b
					}
					b.merges = append(b.merges, val)
				}
			}
		}
	}

	var buf strings.Builder
	buf.WriteString("[core]\n")
	buf.WriteString("\trepositoryformatversion = " + repoFormatVersion + "\n")
	buf.WriteString("\tfilemode = " + fileMode + "\n")
	buf.WriteString("\tbare = false\n")
	buf.WriteString("\tlogallrefupdates = true\n")

	if repoFormatVersion == "1" && (objectFormat != "" || refStorage != "") {
		buf.WriteString("[extensions]\n")
		if objectFormat != "" {
			buf.WriteString("\tobjectformat = " + objectFormat + "\n")
		}
		if refStorage != "" {
			buf.WriteString("\trefstorage = " + refStorage + "\n")
		}
	}

	remoteNames := make([]string, 0, len(remotes))
	for name, r := range remotes {
		if r.rejectedURL && len(r.urls) == 0 {
			continue
		}
		if len(r.urls) == 0 && len(r.fetches) == 0 {
			continue
		}
		remoteNames = append(remoteNames, name)
	}
	sort.Strings(remoteNames)
	for _, name := range remoteNames {
		r := remotes[name]
		buf.WriteString("[remote \"" + formatGitConfigSubsection(name) + "\"]\n")
		for _, u := range r.urls {
			buf.WriteString("\turl = " + formatGitConfigValue(u) + "\n")
		}
		for _, f := range r.fetches {
			buf.WriteString("\tfetch = " + formatGitConfigValue(f) + "\n")
		}
	}

	branchNames := make([]string, 0, len(branches))
	for name, b := range branches {
		if b.remote == "" && len(b.merges) == 0 {
			continue
		}
		branchNames = append(branchNames, name)
	}
	sort.Strings(branchNames)
	for _, name := range branchNames {
		b := branches[name]
		buf.WriteString("[branch \"" + formatGitConfigSubsection(name) + "\"]\n")
		if b.remote != "" {
			buf.WriteString("\tremote = " + formatGitConfigValue(b.remote) + "\n")
		}
		for _, m := range b.merges {
			buf.WriteString("\tmerge = " + formatGitConfigValue(m) + "\n")
		}
	}

	gitRoot, err := openRealDirRoot(destGitDir, "private git dir")
	if err != nil {
		return err
	}
	defer func() { _ = gitRoot.Close() }()
	return atomicWritePrivateFileInRoot(gitRoot, "config", []byte(buf.String()))
}

func stripInheritedPrivateStash(ctx context.Context, repoDir string, destGitDir string) {
	_, _, _ = runGitCapture(ctx, repoDir, "--git-dir", destGitDir, "update-ref", "-d", "refs/stash")
	_ = os.Remove(filepath.Join(destGitDir, "logs", "refs", "stash"))
}

func removeAttachedRepo(_ context.Context, session sessionRecord, repo attachedRepo) error {
	if strings.TrimSpace(repo.WorktreePath) == "" {
		return nil
	}
	if strings.TrimSpace(session.RepoPath) != "" {
		canonicalRoot, rel, err := resolveSessionWorktreeRel(session.RepoPath, repo.WorktreePath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("refuse to remove attached repo %q: %w", repo.Name, err)
		}
		if rel == "." {
			return removeAllWithRetry(canonicalRoot)
		}
		return removeAllInRootWithRetry(canonicalRoot, rel)
	}
	if err := rejectSymlinkPathOrParent(filepath.Clean(repo.WorktreePath)); err != nil {
		return fmt.Errorf("refuse to remove attached repo %q: %w", repo.Name, err)
	}
	return removeAllWithRetry(repo.WorktreePath)
}

func newRollbackContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(parent), rollbackCleanupTimeout)
}

func rollbackAttachedRepo(ctx context.Context, session sessionRecord, repo attachedRepo) {
	cleanCtx, cancel := newRollbackContext(ctx)
	defer cancel()
	_ = removeAttachedRepo(cleanCtx, session, repo)
}
