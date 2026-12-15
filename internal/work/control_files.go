package work

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	controlFilesManifestName    = "control-files.json"
	copiedIgnoredManifestName   = "copied-ignored.json"
	copiedIgnoredAbsentSentinel = "__absent__"
	controlFilesDiffKey         = "control_files"
	unattachedGitRepoMarker     = "unattached-git-repo"
)

var (
	errControlFilesManifestMissing  = errors.New("control-files manifest missing; pass --force to remove")
	errCopiedIgnoredManifestMissing = errors.New("copied-ignored manifest missing; pass --force to remove")
)

type workspaceControlFileChanges struct {
	Added    []string
	Modified []string
	Deleted  []string
}

func (c workspaceControlFileChanges) Dirty() bool {
	return len(c.Added) > 0 || len(c.Modified) > 0 || len(c.Deleted) > 0
}

func (c workspaceControlFileChanges) AllChanged() []string {
	total := len(c.Added) + len(c.Modified) + len(c.Deleted)
	if total == 0 {
		return nil
	}
	seen := make(map[string]struct{}, total)
	all := make([]string, 0, total)
	for _, list := range [][]string{c.Added, c.Modified, c.Deleted} {
		for _, item := range list {
			if _, dup := seen[item]; dup {
				continue
			}
			seen[item] = struct{}{}
			all = append(all, item)
		}
	}
	sort.Strings(all)
	return all
}

func controlFilesManifestPath(sessionDir string) string {
	return filepath.Join(filepath.Clean(sessionDir), controlFilesManifestName)
}

func writeWorkspaceControlFilesManifest(sessionDir string, workspaceRoot string, attached []attachedRepo) error {
	if strings.TrimSpace(sessionDir) == "" || strings.TrimSpace(workspaceRoot) == "" {
		return nil
	}
	hashes, err := scanWorkspaceControlFiles(workspaceRoot, attached)
	if err != nil {
		return fmt.Errorf("scan workspace control files: %w", err)
	}
	data, err := json.MarshalIndent(hashes, "", "  ")
	if err != nil {
		return fmt.Errorf("encode control files manifest: %w", err)
	}
	data = append(data, '\n')
	if err := atomicWritePrivateFile(controlFilesManifestPath(sessionDir), data); err != nil {
		return fmt.Errorf("write control files manifest: %w", err)
	}
	return nil
}

func preserveOrWriteWorkspaceControlFilesManifest(
	srcSessionDir string,
	dstSessionDir string,
	dstWorkspaceRoot string,
	attached []attachedRepo,
	copySrcBaseline bool,
) error {
	if copySrcBaseline && strings.TrimSpace(srcSessionDir) != "" && strings.TrimSpace(dstSessionDir) != "" {
		srcPath := controlFilesManifestPath(srcSessionDir)
		data, err := os.ReadFile(filepath.Clean(srcPath))
		if err == nil {
			if writeErr := atomicWritePrivateFile(controlFilesManifestPath(dstSessionDir), data); writeErr != nil {
				return fmt.Errorf("copy control files manifest: %w", writeErr)
			}
			return nil
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read source control files manifest %s: %w", srcPath, err)
	}
	return writeWorkspaceControlFilesManifest(dstSessionDir, dstWorkspaceRoot, attached)
}

func readWorkspaceControlFilesManifest(sessionDir string) (map[string]string, bool, error) {
	if strings.TrimSpace(sessionDir) == "" {
		return nil, false, nil
	}
	manifestPath := controlFilesManifestPath(sessionDir)
	data, err := os.ReadFile(filepath.Clean(manifestPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read control files manifest %s: %w", manifestPath, err)
	}
	var baseline map[string]string
	if err := json.Unmarshal(data, &baseline); err != nil {
		return nil, false, fmt.Errorf("parse control files manifest %s: %w", manifestPath, err)
	}
	if baseline == nil {
		baseline = map[string]string{}
	}
	return baseline, true, nil
}

func inspectWorkspaceControlFileChanges(sessionDir string, session sessionRecord) (workspaceControlFileChanges, error) {
	var changes workspaceControlFileChanges
	if session.WorkspaceMode != workspaceModeWorkspace {
		return changes, nil
	}
	if strings.TrimSpace(sessionDir) == "" || strings.TrimSpace(session.RepoPath) == "" {
		return changes, nil
	}
	baseline, found, err := readWorkspaceControlFilesManifest(sessionDir)
	if err != nil {
		return changes, err
	}
	if _, statErr := os.Stat(filepath.Clean(session.RepoPath)); errors.Is(statErr, os.ErrNotExist) {
		return changes, nil
	} else if statErr != nil {
		return changes, fmt.Errorf("stat session workspace %s: %w", session.RepoPath, statErr)
	}

	current, err := scanWorkspaceControlFiles(session.RepoPath, session.AttachedRepos)
	if err != nil {
		return changes, fmt.Errorf("scan workspace control files in %s: %w", session.RepoPath, err)
	}
	if !found {
		if len(current) > 0 {
			return changes, errControlFilesManifestMissing
		}
		return changes, nil
	}

	for rel, curHash := range current {
		baseHash, existed := baseline[rel]
		if !existed {
			changes.Added = append(changes.Added, rel)
			continue
		}
		if curHash != baseHash {
			changes.Modified = append(changes.Modified, rel)
		}
	}
	for rel := range baseline {
		if _, exists := current[rel]; !exists {
			changes.Deleted = append(changes.Deleted, rel)
		}
	}
	sort.Strings(changes.Added)
	sort.Strings(changes.Modified)
	sort.Strings(changes.Deleted)
	return changes, nil
}

func buildAttachedRepoRelSet(canonicalRoot string, attached []attachedRepo) map[string]struct{} {
	rels := make(map[string]struct{}, len(attached))
	for _, repo := range attached {
		if trimmed := strings.TrimSpace(repo.Name); trimmed != "" {
			cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(trimmed)))
			if cleaned != "" && !strings.HasPrefix(cleaned, "..") {
				rels[cleaned] = struct{}{}
			}
		}
		if strings.TrimSpace(repo.WorktreePath) != "" {
			if canonicalWT, err := evalSymlinksOrAbs(repo.WorktreePath); err == nil {
				if rel, relErr := filepath.Rel(canonicalRoot, canonicalWT); relErr == nil {
					cleaned := filepath.ToSlash(filepath.Clean(rel))
					if cleaned != "" && !strings.HasPrefix(cleaned, "..") {
						rels[cleaned] = struct{}{}
					}
				}
			}
		}
	}
	return rels
}

func scanWorkspaceControlFiles(workspaceRoot string, attached []attachedRepo) (map[string]string, error) {
	canonicalRoot, err := validateRealDirRoot(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root %s: %w", workspaceRoot, err)
	}
	wsRoot, err := os.OpenRoot(canonicalRoot)
	if err != nil {
		return nil, fmt.Errorf("open workspace root %s: %w", canonicalRoot, err)
	}
	defer func() { _ = wsRoot.Close() }()

	attachedRels := buildAttachedRepoRelSet(canonicalRoot, attached)
	files := make(map[string]string)
	if hasGitEntryInRoot(wsRoot) {
		if _, rootAttached := attachedRels["."]; !rootAttached {
			files[".git"] = unattachedGitRepoSignatureInRoot(wsRoot, canonicalRoot)
		}
	}

	var walk func(curRoot *os.Root, relDir string) error
	walk = func(curRoot *os.Root, relDir string) error {
		entries, readErr := readDirInRoot(curRoot)
		if readErr != nil {
			return readErr
		}
		for _, entry := range entries {
			name := entry.Name()
			if err := validateRootEntryName(name); err != nil {
				continue
			}
			if _, skip := skippedWorkspaceDirs[name]; skip {
				continue
			}
			info, lstatErr := curRoot.Lstat(name)
			if lstatErr != nil {
				return lstatErr
			}
			if info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			relSlash := name
			if relDir != "" {
				relSlash = relDir + "/" + name
			}
			if info.IsDir() {
				if _, isAttached := attachedRels[relSlash]; isAttached {
					continue
				}
				childRoot, openErr := openRealSubdirRoot(curRoot, name, "workspace subdirectory")
				if openErr != nil {
					return openErr
				}
				if hasGitEntryInRoot(childRoot) {
					files[relSlash+"/.git"] = unattachedGitRepoSignatureInRoot(childRoot, filepath.Join(canonicalRoot, filepath.FromSlash(relSlash)))
					_ = childRoot.Close()
					continue
				}
				walkErr := walk(childRoot, relSlash)
				_ = childRoot.Close()
				if walkErr != nil {
					return walkErr
				}
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			sum, hashErr := sha256RegularFileInRoot(curRoot, name)
			if hashErr != nil {
				return hashErr
			}
			files[relSlash] = sum
		}
		return nil
	}
	if err := walk(wsRoot, ""); err != nil {
		return nil, err
	}
	return files, nil
}

func hasGitEntryInRoot(dirRoot *os.Root) bool {
	_, err := dirRoot.Lstat(".git")
	return err == nil
}

func runGitDiffNoIndex(ctx context.Context, args ...string) (string, error) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	fullArgs := append([]string{"diff", "--no-index", "--no-ext-diff", "--no-textconv"}, args...)
	err := runProcess(ctx, "git", gitArgsNoHooks(fullArgs...), processOptions{
		Dir:    os.TempDir(),
		Env:    safeGitEnv(),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil {
		var exitErr ExitError
		// `git diff --no-index` exits with code 1 when files differ.
		if errors.As(err, &exitErr) && exitErr.Code == 1 && (stdout.Len() > 0 || strings.TrimSpace(stderr.String()) == "") {
			return stdout.String(), nil
		}
		errText := strings.TrimSpace(stderr.String())
		if errText != "" {
			return "", fmt.Errorf("git diff --no-index failed: %w: %s", err, errText)
		}
		return "", fmt.Errorf("git diff --no-index failed: %w", err)
	}
	return stdout.String(), nil
}

func isRegularFile(path string) bool {
	info, err := os.Lstat(filepath.Clean(path))
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular()
}

func computeControlFilePairDiff(ctx context.Context, rel string, oldPath string, newPath string, statOnly bool) (string, string, error) {
	statOut, err := runGitDiffNoIndex(ctx, "--stat", "--", oldPath, newPath)
	if err != nil {
		return "", "", err
	}
	var diffOut string
	if !statOnly {
		diffOut, err = runGitDiffNoIndex(ctx, "--", oldPath, newPath)
		if err != nil {
			return "", "", err
		}
	}
	return normalizeControlFileDiffPaths(diffOut, rel, oldPath, newPath),
		normalizeControlFileDiffPaths(statOut, rel, oldPath, newPath),
		nil
}

func normalizeControlFileDiffPaths(raw string, rel string, oldPath string, newPath string) string {
	if raw == "" {
		return ""
	}
	var targets []string
	for _, p := range []string{oldPath, newPath} {
		if p == "" || p == os.DevNull {
			continue
		}
		cleaned := filepath.ToSlash(filepath.Clean(p))
		if cleaned != "" {
			targets = append(targets, cleaned)
		}
	}

	replacePrefixed := func(line string) string {
		out := line
		for _, cleaned := range targets {
			if strings.HasPrefix(cleaned, "/") {
				out = strings.ReplaceAll(out, "a"+cleaned, "a/"+rel)
				out = strings.ReplaceAll(out, "b"+cleaned, "b/"+rel)
			} else {
				out = strings.ReplaceAll(out, "a/"+cleaned, "a/"+rel)
				out = strings.ReplaceAll(out, "b/"+cleaned, "b/"+rel)
			}
		}
		return out
	}

	replaceBare := func(line string) string {
		out := line
		for _, cleaned := range targets {
			out = strings.ReplaceAll(out, cleaned, rel)
			trimmed := strings.TrimPrefix(cleaned, "/")
			if trimmed != "" && trimmed != cleaned {
				out = strings.ReplaceAll(out, trimmed, rel)
			}
		}
		return out
	}

	lines := strings.Split(raw, "\n")
	inHunk := false
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
			lines[i] = replacePrefixed(line)
		case strings.HasPrefix(line, "@@ "):
			inHunk = true
		case inHunk:
			// Never rewrite diff hunk body lines (+, -, context, or no-newline marker).
		case strings.HasPrefix(line, "--- "), strings.HasPrefix(line, "+++ "):
			lines[i] = replacePrefixed(line)
		case strings.HasPrefix(line, "rename from "), strings.HasPrefix(line, "rename to "):
			lines[i] = replaceBare(line)
		case strings.HasPrefix(line, "Binary files "):
			lines[i] = replaceBare(replacePrefixed(line))
		case strings.HasPrefix(line, " "):
			if _, right, ok := strings.Cut(line, " | "); ok {
				lines[i] = " " + rel + " | " + right
			}
		}
	}
	return strings.Join(lines, "\n")
}

func computeWorkspaceControlFilesDiff(
	ctx context.Context,
	session sessionRecord,
	changes workspaceControlFileChanges,
	statOnly bool,
) (repoDiffOutput, error) {
	allChanged := changes.AllChanged()
	out := repoDiffOutput{
		Branch:              "control-files",
		ChangedControlFiles: allChanged,
	}
	if len(allChanged) == 0 {
		return out, nil
	}

	deletedSet := make(map[string]struct{}, len(changes.Deleted))
	for _, rel := range changes.Deleted {
		deletedSet[rel] = struct{}{}
	}
	addedSet := make(map[string]struct{}, len(changes.Added))
	for _, rel := range changes.Added {
		addedSet[rel] = struct{}{}
	}

	var wsRoot *os.Root
	defer func() {
		if wsRoot != nil {
			_ = wsRoot.Close()
		}
	}()
	var diffTmpDir string
	defer func() {
		if diffTmpDir != "" {
			_ = os.RemoveAll(diffTmpDir)
		}
	}()

	materializeWorkspaceFile := func(rel string) (string, error) {
		if wsRoot == nil {
			opened, err := openRealDirRoot(session.RepoPath, "session workspace")
			if err != nil {
				return "", err
			}
			wsRoot = opened
		}
		f, info, err := openSubpathRegularFileInRoot(wsRoot, rel, "workspace control file")
		if err != nil {
			return "", err
		}
		defer func() { _ = f.Close() }()
		if info.Size() > maxControlFileSizeBytes {
			return "", fmt.Errorf("workspace control file %q exceeds %d bytes", rel, maxControlFileSizeBytes)
		}
		data, err := io.ReadAll(io.LimitReader(f, maxControlFileSizeBytes+1))
		if err != nil {
			return "", err
		}
		if int64(len(data)) > maxControlFileSizeBytes {
			return "", fmt.Errorf("workspace control file %q exceeds %d bytes", rel, maxControlFileSizeBytes)
		}
		if diffTmpDir == "" {
			dir, err := os.MkdirTemp("", "work-control-diff-*")
			if err != nil {
				return "", fmt.Errorf("create temp diff directory: %w", err)
			}
			diffTmpDir = dir
		}
		tmpFile, err := os.CreateTemp(diffTmpDir, "dst-*")
		if err != nil {
			return "", fmt.Errorf("create temp diff file: %w", err)
		}
		tmpPath := tmpFile.Name()
		if err := tmpFile.Chmod(0o600); err != nil {
			_ = tmpFile.Close()
			return "", err
		}
		if _, err := tmpFile.Write(data); err != nil {
			_ = tmpFile.Close()
			return "", err
		}
		if err := tmpFile.Close(); err != nil {
			return "", err
		}
		return tmpPath, nil
	}

	var diffBuf strings.Builder
	var statBuf strings.Builder
	for _, rel := range allChanged {
		if isUnattachedGitRepoMarkerRel(rel) {
			repoRel := strings.TrimSuffix(rel, "/.git")
			if repoRel == ".git" {
				repoRel = "."
			}
			switch {
			case isMember(deletedSet, rel):
				fmt.Fprintf(&statBuf, " %s (unattached git repository deleted)\n", repoRel)
				if !statOnly {
					fmt.Fprintf(&diffBuf, "deleted unattached git repository: %s\n", repoRel)
				}
			case isMember(addedSet, rel):
				fmt.Fprintf(&statBuf, " %s (unattached git repository added)\n", repoRel)
				if !statOnly {
					fmt.Fprintf(&diffBuf, "added unattached git repository: %s\n", repoRel)
				}
			default:
				fmt.Fprintf(&statBuf, " %s (unattached git repository modified)\n", repoRel)
				if !statOnly {
					fmt.Fprintf(&diffBuf, "modified unattached git repository: %s\n", repoRel)
				}
			}
			continue
		}

		nativeRel := filepath.FromSlash(rel)
		var srcPath string
		hasSource := false
		if strings.TrimSpace(session.SourcePath) != "" {
			candidate := filepath.Join(session.SourcePath, nativeRel)
			if isRegularFile(candidate) {
				srcPath = candidate
				hasSource = true
			}
		}

		var oldPath, newPath string
		switch {
		case isMember(deletedSet, rel):
			if !hasSource {
				fmt.Fprintf(&statBuf, " %s (deleted)\n", rel)
				if !statOnly {
					fmt.Fprintf(&diffBuf, "deleted control file: %s\n", rel)
				}
				continue
			}
			oldPath = srcPath
			newPath = os.DevNull
		case isMember(addedSet, rel):
			if hasSource {
				oldPath = srcPath
			} else {
				oldPath = os.DevNull
			}
			dstTmp, err := materializeWorkspaceFile(rel)
			if err != nil {
				return out, fmt.Errorf("read control file %s: %w", rel, err)
			}
			newPath = dstTmp
		default:
			if hasSource {
				oldPath = srcPath
			} else {
				oldPath = os.DevNull
			}
			dstTmp, err := materializeWorkspaceFile(rel)
			if err != nil {
				return out, fmt.Errorf("read control file %s: %w", rel, err)
			}
			newPath = dstTmp
		}

		diffPart, statPart, err := computeControlFilePairDiff(ctx, rel, oldPath, newPath, statOnly)
		if err != nil {
			return out, fmt.Errorf("diff control file %s: %w", rel, err)
		}
		// If a newly added or modified control file happens to match the current host
		// source file (e.g. host was edited to match), fall back to diffing against /dev/null
		// so the session change is still visible.
		if statPart == "" && diffPart == "" && oldPath != os.DevNull && newPath != os.DevNull {
			diffPart, statPart, err = computeControlFilePairDiff(ctx, rel, os.DevNull, newPath, statOnly)
			if err != nil {
				return out, fmt.Errorf("diff control file %s: %w", rel, err)
			}
		}
		statBuf.WriteString(statPart)
		diffBuf.WriteString(diffPart)
	}

	out.Stat = statBuf.String()
	if !statOnly {
		out.Diff = diffBuf.String()
	}
	return out, nil
}

func isMember(set map[string]struct{}, key string) bool {
	_, ok := set[key]
	return ok
}

func isUnattachedGitRepoMarkerRel(rel string) bool {
	return rel == ".git" || strings.HasSuffix(rel, "/.git")
}

func unattachedGitRepoSignature(repoDir string) string {
	repoRoot, err := openRealDirRoot(repoDir, "unattached git repository")
	if err != nil {
		return unattachedGitRepoMarker
	}
	defer func() { _ = repoRoot.Close() }()
	return unattachedGitRepoSignatureInRoot(repoRoot, repoDir)
}

func unattachedGitRepoSignatureInRoot(repoRoot *os.Root, repoDir string) string {
	cleanDir := filepath.Clean(repoDir)
	gitEntry := filepath.Join(cleanDir, ".git")
	info, err := repoRoot.Lstat(".git")
	if err != nil {
		return unattachedGitRepoMarker
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return unattachedGitRepoMarker
	}
	if !info.IsDir() {
		if sum, hashErr := sha256RegularFileInRoot(repoRoot, ".git"); hashErr == nil {
			return unattachedGitRepoMarker + ":" + sum
		}
		return unattachedGitRepoMarker
	}
	gitRoot, err := openRealSubdirRoot(repoRoot, ".git", "unattached git directory")
	if err != nil {
		return unattachedGitRepoMarker
	}
	defer func() { _ = gitRoot.Close() }()

	headData, readErr := readSmallRegularFileInRoot(gitRoot, "HEAD", 4096)
	if readErr != nil {
		return unattachedGitRepoMarker
	}
	h := sha256.New()
	_, _ = h.Write(headData)
	headText := strings.TrimSpace(string(headData))
	if refName, ok := strings.CutPrefix(headText, "ref:"); ok {
		refRel := path.Clean(filepath.ToSlash(strings.TrimSpace(refName)))
		if refRel != "" && refRel != "." && !strings.HasPrefix(refRel, "/") && refRel != ".." && !strings.HasPrefix(refRel, "../") {
			if refData, refErr := readSmallRegularFileInRoot(gitRoot, refRel, 4096); refErr == nil {
				_, _ = h.Write([]byte{'\n'})
				_, _ = h.Write(refData)
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if statusOut, statusErr := runGitRaw(
		ctx,
		cleanDir,
		"--git-dir", gitEntry,
		"--work-tree", cleanDir,
		"status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=dirty",
	); statusErr == nil {
		_, _ = h.Write([]byte("\x00status\x00"))
		_, _ = h.Write([]byte(statusOut))
	} else {
		_, _ = h.Write([]byte("\x00status-err\x00"))
	}

	if refsOut, refsErr := runGitRaw(
		ctx,
		cleanDir,
		"--git-dir", gitEntry,
		"for-each-ref", "--format=%(refname)=%(objectname)",
	); refsErr == nil {
		_, _ = h.Write([]byte("\x00refs\x00"))
		_, _ = h.Write([]byte(refsOut))
	} else {
		_, _ = h.Write([]byte("\x00refs-err\x00"))
	}

	return unattachedGitRepoMarker + ":" + hex.EncodeToString(h.Sum(nil))
}

func readSmallRegularFileInRoot(root *os.Root, relPath string, limit int64) ([]byte, error) {
	f, _, err := openSubpathRegularFileInRoot(root, relPath, "git metadata file")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, limit))
}

func copiedIgnoredManifestPath(sessionDir string) string {
	return filepath.Join(filepath.Clean(sessionDir), copiedIgnoredManifestName)
}

func readCopiedIgnoredManifest(sessionDir string) (map[string]string, bool, error) {
	if strings.TrimSpace(sessionDir) == "" {
		return nil, false, nil
	}
	manifestPath := copiedIgnoredManifestPath(sessionDir)
	data, err := os.ReadFile(filepath.Clean(manifestPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read copied ignored files manifest %s: %w", manifestPath, err)
	}
	var baseline map[string]string
	if err := json.Unmarshal(data, &baseline); err != nil {
		return nil, false, fmt.Errorf("parse copied ignored files manifest %s: %w", manifestPath, err)
	}
	if baseline == nil {
		baseline = map[string]string{}
	}
	return baseline, true, nil
}

func joinCopiedIgnoredRel(repoRel string, fileRel string) (string, error) {
	cleanFile := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(fileRel))))
	if cleanFile == "" || cleanFile == "." || strings.HasPrefix(cleanFile, "/") || cleanFile == ".." || strings.HasPrefix(cleanFile, "../") {
		return "", fmt.Errorf("invalid copied ignored file path %q", fileRel)
	}
	cleanRepo := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(repoRel))))
	if cleanRepo == "" || cleanRepo == "." {
		return cleanFile, nil
	}
	if strings.HasPrefix(cleanRepo, "/") || cleanRepo == ".." || strings.HasPrefix(cleanRepo, "../") {
		return "", fmt.Errorf("invalid repo relative path %q", repoRel)
	}
	return cleanRepo + "/" + cleanFile, nil
}

func recordCopiedIgnoredFiles(sessionDir string, repoRel string, copied map[string]string) error {
	if strings.TrimSpace(sessionDir) == "" {
		return nil
	}
	baseline, _, err := readCopiedIgnoredManifest(sessionDir)
	if err != nil {
		return err
	}
	if baseline == nil {
		baseline = make(map[string]string, len(copied))
	}
	for fileRel, sum := range copied {
		key, keyErr := joinCopiedIgnoredRel(repoRel, fileRel)
		if keyErr != nil {
			return keyErr
		}
		baseline[key] = sum
	}
	data, err := json.MarshalIndent(baseline, "", "  ")
	if err != nil {
		return fmt.Errorf("encode copied ignored files manifest: %w", err)
	}
	data = append(data, '\n')
	if err := atomicWritePrivateFile(copiedIgnoredManifestPath(sessionDir), data); err != nil {
		return fmt.Errorf("write copied ignored files manifest: %w", err)
	}
	return nil
}

type copiedIgnoredManifestSnapshot struct {
	sessionDir string
	existed    bool
	data       []byte
}

func snapshotCopiedIgnoredManifest(sessionDir string) (copiedIgnoredManifestSnapshot, error) {
	snap := copiedIgnoredManifestSnapshot{sessionDir: sessionDir}
	if strings.TrimSpace(sessionDir) == "" {
		return snap, nil
	}
	manifestPath := copiedIgnoredManifestPath(sessionDir)
	data, err := os.ReadFile(filepath.Clean(manifestPath))
	if errors.Is(err, os.ErrNotExist) {
		return snap, nil
	}
	if err != nil {
		return snap, fmt.Errorf("read copied ignored files manifest %s: %w", manifestPath, err)
	}
	snap.existed = true
	snap.data = data
	return snap, nil
}

func (s copiedIgnoredManifestSnapshot) restore() error {
	if strings.TrimSpace(s.sessionDir) == "" {
		return nil
	}
	manifestPath := copiedIgnoredManifestPath(s.sessionDir)
	if !s.existed {
		if err := os.Remove(manifestPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove rolled-back copied ignored files manifest %s: %w", manifestPath, err)
		}
		return nil
	}
	if err := atomicWritePrivateFile(manifestPath, s.data); err != nil {
		return fmt.Errorf("restore copied ignored files manifest %s: %w", manifestPath, err)
	}
	return nil
}

func preserveCopiedIgnoredManifest(srcSessionDir string, dstSessionDir string) error {
	if strings.TrimSpace(srcSessionDir) == "" || strings.TrimSpace(dstSessionDir) == "" {
		return nil
	}
	srcPath := copiedIgnoredManifestPath(srcSessionDir)
	data, err := os.ReadFile(filepath.Clean(srcPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read source copied ignored files manifest %s: %w", srcPath, err)
	}
	if err := atomicWritePrivateFile(copiedIgnoredManifestPath(dstSessionDir), data); err != nil {
		return fmt.Errorf("copy copied ignored files manifest: %w", err)
	}
	return nil
}

func loadSafeCopyIgnoredPatterns(dir string) []string {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	dirRoot, err := openRealDirRoot(dir, "repo directory")
	if err != nil {
		return nil
	}
	defer func() { _ = dirRoot.Close() }()
	data, err := readSmallRegularFileInRoot(dirRoot, "work.toml", 1<<20)
	if err != nil {
		return nil
	}
	cfgPath := filepath.Join(filepath.Clean(dir), "work.toml")
	cfg, err := parseProjectConfigBytes(dir, cfgPath, data)
	if err != nil {
		return nil
	}
	return cfg.effectiveCopyIgnored()
}

func findUntrackedIgnoredEnvOrConfiguredFiles(ctx context.Context, pinned pinnedSessionGit, copyIgnoredPatterns []string) ([]string, error) {
	seen := make(map[string]struct{})
	var found []string
	addMatch := func(raw string) {
		trimmed := strings.TrimSpace(strings.TrimSuffix(raw, "/"))
		if trimmed == "" {
			return
		}
		cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(trimmed)))
		if cleaned == "" || cleaned == "." || strings.HasPrefix(cleaned, "..") {
			return
		}
		if _, dup := seen[cleaned]; dup {
			return
		}
		seen[cleaned] = struct{}{}
		found = append(found, cleaned)
	}

	ignoredOut, err := pinned.runRaw(ctx, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z")
	if err != nil {
		return nil, err
	}
	for _, entry := range strings.Split(ignoredOut, "\x00") {
		if entry == "" || strings.HasSuffix(entry, "/") {
			continue
		}
		if isEnvSecretFile(filepath.Base(filepath.FromSlash(entry))) {
			addMatch(entry)
		}
	}

	var existingPatterns []string
	patSeen := make(map[string]struct{}, len(copyIgnoredPatterns))
	for _, raw := range copyIgnoredPatterns {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.ContainsRune(trimmed, '\x00') || filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
			continue
		}
		cleaned := filepath.Clean(filepath.FromSlash(trimmed))
		if cleaned == "" || cleaned == "." || filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
			continue
		}
		slash := filepath.ToSlash(cleaned)
		if _, dup := patSeen[slash]; dup {
			continue
		}
		patSeen[slash] = struct{}{}
		if _, lstatErr := os.Lstat(filepath.Join(pinned.WorkTree, cleaned)); lstatErr == nil {
			existingPatterns = append(existingPatterns, slash)
		}
	}
	if len(existingPatterns) > 0 {
		args := append([]string{"ls-files", "--others", "--ignored", "--exclude-standard", "-z", "--"}, existingPatterns...)
		patOut, patErr := pinned.runRaw(ctx, args...)
		if patErr != nil {
			return nil, patErr
		}
		for _, entry := range strings.Split(patOut, "\x00") {
			if entry == "" {
				continue
			}
			addMatch(entry)
		}
	}

	sort.Strings(found)
	return found, nil
}

func detectMissingCopiedIgnoredManifestRisk(ctx context.Context, session sessionRecord) ([]string, error) {
	repos := sessionReposForSnapshot(session)
	if len(repos) == 0 {
		return nil, nil
	}
	var sessionPatterns []string
	if session.WorkspaceMode != workspaceModeWorkspace {
		sessionPatterns = append(sessionPatterns, loadSafeCopyIgnoredPatterns(session.SourcePath)...)
		sessionPatterns = append(sessionPatterns, loadSafeCopyIgnoredPatterns(session.RepoPath)...)
	}

	seen := make(map[string]struct{})
	var present []string
	for _, repo := range repos {
		if strings.TrimSpace(repo.WorktreePath) == "" {
			continue
		}
		if _, statErr := os.Stat(repo.WorktreePath); errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		pinned, err := resolveValidatedSessionRepoGit(ctx, session, repo)
		if err != nil {
			continue
		}
		patterns := append([]string(nil), sessionPatterns...)
		patterns = append(patterns, loadSafeCopyIgnoredPatterns(repo.SourcePath)...)
		patterns = append(patterns, loadSafeCopyIgnoredPatterns(pinned.WorkTree)...)

		matches, err := findUntrackedIgnoredEnvOrConfiguredFiles(ctx, pinned, patterns)
		if err != nil {
			return nil, err
		}
		repoRel := "."
		if session.WorkspaceMode == workspaceModeWorkspace {
			repoRel = repo.Name
		}
		for _, match := range matches {
			key, keyErr := joinCopiedIgnoredRel(repoRel, match)
			if keyErr != nil {
				key = match
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			present = append(present, key)
		}
	}
	sort.Strings(present)
	return present, nil
}

func inspectCopiedIgnoredFileChanges(ctx context.Context, sessionDir string, session sessionRecord) (workspaceControlFileChanges, error) {
	var changes workspaceControlFileChanges
	if strings.TrimSpace(sessionDir) == "" || strings.TrimSpace(session.RepoPath) == "" {
		return changes, nil
	}
	cleanRoot := filepath.Clean(session.RepoPath)
	if _, statErr := os.Lstat(cleanRoot); errors.Is(statErr, os.ErrNotExist) {
		return changes, nil
	}
	wsRoot, err := openRealDirRoot(cleanRoot, "session workspace")
	if err != nil {
		return changes, err
	}
	defer func() { _ = wsRoot.Close() }()

	baseline, found, err := readCopiedIgnoredManifest(sessionDir)
	if err != nil {
		return changes, err
	}
	if !found {
		present, detectErr := detectMissingCopiedIgnoredManifestRisk(ctx, session)
		if detectErr != nil {
			return changes, detectErr
		}
		if len(present) > 0 {
			return changes, fmt.Errorf("%w (present: %s)", errCopiedIgnoredManifestMissing, strings.Join(present, ", "))
		}
		return changes, nil
	}
	if len(baseline) == 0 {
		return changes, nil
	}

	for rel, baseHash := range baseline {
		cleanRel := path.Clean(filepath.ToSlash(strings.TrimSpace(rel)))
		if cleanRel == "" || cleanRel == "." || strings.HasPrefix(cleanRel, "/") || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") {
			return changes, fmt.Errorf("invalid path %q in copied ignored files manifest", rel)
		}
		parentRel := path.Dir(cleanRel)
		leaf := path.Base(cleanRel)
		if err := validateRootEntryName(leaf); err != nil {
			return changes, fmt.Errorf("invalid path %q in copied ignored files manifest: %w", rel, err)
		}
		isAbsentBaseline := baseHash == copiedIgnoredAbsentSentinel || baseHash == ""

		parentRoot := wsRoot
		var openedParent *os.Root
		if parentRel != "." {
			sub, subErr := openRealSubpathRoot(wsRoot, parentRel, "copied ignored file directory")
			if errors.Is(subErr, os.ErrNotExist) {
				if !isAbsentBaseline {
					changes.Deleted = append(changes.Deleted, cleanRel)
				}
				continue
			}
			if subErr != nil {
				return changes, fmt.Errorf("inspect copied ignored file %s: %w", cleanRel, subErr)
			}
			openedParent = sub
			parentRoot = sub
		}

		lstatInfo, lstatErr := parentRoot.Lstat(leaf)
		if isAbsentBaseline {
			if openedParent != nil {
				_ = openedParent.Close()
			}
			if errors.Is(lstatErr, os.ErrNotExist) {
				continue
			}
			if lstatErr != nil {
				return changes, fmt.Errorf("stat copied ignored file %s: %w", cleanRel, lstatErr)
			}
			changes.Added = append(changes.Added, cleanRel)
			continue
		}
		if errors.Is(lstatErr, os.ErrNotExist) {
			if openedParent != nil {
				_ = openedParent.Close()
			}
			changes.Deleted = append(changes.Deleted, cleanRel)
			continue
		}
		if lstatErr != nil {
			if openedParent != nil {
				_ = openedParent.Close()
			}
			return changes, fmt.Errorf("stat copied ignored file %s: %w", cleanRel, lstatErr)
		}
		if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
			if openedParent != nil {
				_ = openedParent.Close()
			}
			changes.Modified = append(changes.Modified, cleanRel)
			continue
		}

		f, openErr := parentRoot.OpenFile(leaf, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if openedParent != nil {
			_ = openedParent.Close()
		}
		if errors.Is(openErr, os.ErrNotExist) {
			changes.Deleted = append(changes.Deleted, cleanRel)
			continue
		}
		if errors.Is(openErr, syscall.ELOOP) || errors.Is(openErr, syscall.EISDIR) {
			changes.Modified = append(changes.Modified, cleanRel)
			continue
		}
		if openErr != nil {
			return changes, fmt.Errorf("open copied ignored file %s: %w", cleanRel, openErr)
		}

		info, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return changes, fmt.Errorf("stat copied ignored file %s: %w", cleanRel, statErr)
		}
		if !info.Mode().IsRegular() {
			_ = f.Close()
			changes.Modified = append(changes.Modified, cleanRel)
			continue
		}

		h := sha256.New()
		_, copyErr := io.Copy(h, f)
		closeErr := f.Close()
		if copyErr != nil {
			return changes, fmt.Errorf("hash copied ignored file %s: %w", cleanRel, copyErr)
		}
		if closeErr != nil {
			return changes, fmt.Errorf("close copied ignored file %s: %w", cleanRel, closeErr)
		}
		if hex.EncodeToString(h.Sum(nil)) != baseHash {
			changes.Modified = append(changes.Modified, cleanRel)
		}
	}
	sort.Strings(changes.Added)
	sort.Strings(changes.Modified)
	sort.Strings(changes.Deleted)
	return changes, nil
}
