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
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	controlFilesManifestName  = "control-files.json"
	copiedIgnoredManifestName = "copied-ignored.json"
	controlFilesDiffKey       = "control_files"
	unattachedGitRepoMarker   = "unattached-git-repo"
)

var errControlFilesManifestMissing = errors.New("control-files manifest missing; pass --force to remove")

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
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read source control files manifest %s: %w", srcPath, err)
		}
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
			if cleaned != "" && cleaned != "." && !strings.HasPrefix(cleaned, "..") {
				rels[cleaned] = struct{}{}
			}
		}
		if strings.TrimSpace(repo.WorktreePath) != "" {
			if canonicalWT, err := evalSymlinksOrAbs(repo.WorktreePath); err == nil {
				if rel, relErr := filepath.Rel(canonicalRoot, canonicalWT); relErr == nil {
					cleaned := filepath.ToSlash(filepath.Clean(rel))
					if cleaned != "" && cleaned != "." && !strings.HasPrefix(cleaned, "..") {
						rels[cleaned] = struct{}{}
					}
				}
			}
		}
	}
	return rels
}

func scanWorkspaceControlFiles(workspaceRoot string, attached []attachedRepo) (map[string]string, error) {
	canonicalRoot, err := evalSymlinksOrAbs(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve workspace root %s: %w", workspaceRoot, err)
	}
	attachedRels := buildAttachedRepoRelSet(canonicalRoot, attached)
	files := make(map[string]string)

	walkErr := filepath.WalkDir(canonicalRoot, func(currentPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if currentPath == canonicalRoot {
			return nil
		}
		name := d.Name()
		if _, skip := skippedWorkspaceDirs[name]; skip {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		relNative, relErr := filepath.Rel(canonicalRoot, currentPath)
		if relErr != nil {
			return relErr
		}
		relSlash := filepath.ToSlash(filepath.Clean(relNative))
		if d.IsDir() {
			if _, isAttached := attachedRels[relSlash]; isAttached {
				return filepath.SkipDir
			}
			if isGitRepoDir(currentPath) {
				files[relSlash+"/.git"] = unattachedGitRepoSignature(currentPath)
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		sum, hashErr := sha256FileHex(currentPath)
		if hashErr != nil {
			return hashErr
		}
		files[relSlash] = sum
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	return files, nil
}

func sha256FileHex(filePath string) (string, error) {
	f, err := os.Open(filepath.Clean(filePath))
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func runGitDiffNoIndex(ctx context.Context, args ...string) (string, error) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	fullArgs := append([]string{"diff", "--no-index", "--no-ext-diff", "--no-textconv"}, args...)
	err := runProcess(ctx, "git", gitArgsNoHooks(fullArgs...), processOptions{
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
		dstPath := filepath.Join(session.RepoPath, nativeRel)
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
			newPath = dstPath
		default:
			if hasSource {
				oldPath = srcPath
			} else {
				oldPath = os.DevNull
			}
			newPath = dstPath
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
	gitEntry := filepath.Join(filepath.Clean(repoDir), ".git")
	info, err := os.Lstat(gitEntry)
	if err != nil {
		return unattachedGitRepoMarker
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return unattachedGitRepoMarker
	}
	if !info.IsDir() {
		if sum, hashErr := sha256FileHex(gitEntry); hashErr == nil {
			return unattachedGitRepoMarker + ":" + sum
		}
		return unattachedGitRepoMarker
	}
	headPath := filepath.Join(gitEntry, "HEAD")
	headData, readErr := readSmallRegularFile(headPath, 4096)
	if readErr != nil {
		return unattachedGitRepoMarker
	}
	h := sha256.New()
	_, _ = h.Write(headData)
	headText := strings.TrimSpace(string(headData))
	if refName, ok := strings.CutPrefix(headText, "ref:"); ok {
		refRel := filepath.Clean(filepath.FromSlash(strings.TrimSpace(refName)))
		if refRel != "" && refRel != "." && !filepath.IsAbs(refRel) && !strings.HasPrefix(refRel, "..") {
			if refData, refErr := readSmallRegularFile(filepath.Join(gitEntry, refRel), 4096); refErr == nil {
				_, _ = h.Write([]byte{'\n'})
				_, _ = h.Write(refData)
			}
		}
	}
	return unattachedGitRepoMarker + ":" + hex.EncodeToString(h.Sum(nil))
}

func readSmallRegularFile(filePath string, limit int64) ([]byte, error) {
	cleaned := filepath.Clean(filePath)
	info, err := os.Lstat(cleaned)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := os.Open(cleaned)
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
	if strings.TrimSpace(sessionDir) == "" || len(copied) == 0 {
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

func inspectCopiedIgnoredFileChanges(sessionDir string, session sessionRecord) (workspaceControlFileChanges, error) {
	var changes workspaceControlFileChanges
	if strings.TrimSpace(sessionDir) == "" || strings.TrimSpace(session.RepoPath) == "" {
		return changes, nil
	}
	baseline, found, err := readCopiedIgnoredManifest(sessionDir)
	if err != nil {
		return changes, err
	}
	if !found || len(baseline) == 0 {
		return changes, nil
	}
	cleanRoot := filepath.Clean(session.RepoPath)
	if _, statErr := os.Stat(cleanRoot); errors.Is(statErr, os.ErrNotExist) {
		return changes, nil
	} else if statErr != nil {
		return changes, fmt.Errorf("stat session workspace %s: %w", session.RepoPath, statErr)
	}

	for rel, baseHash := range baseline {
		cleanRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(strings.TrimSpace(rel))))
		if cleanRel == "" || cleanRel == "." || strings.HasPrefix(cleanRel, "/") || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") {
			return changes, fmt.Errorf("invalid path %q in copied ignored files manifest", rel)
		}
		fullPath := filepath.Join(cleanRoot, filepath.FromSlash(cleanRel))
		info, lstatErr := os.Lstat(fullPath)
		if errors.Is(lstatErr, os.ErrNotExist) {
			changes.Deleted = append(changes.Deleted, cleanRel)
			continue
		}
		if lstatErr != nil {
			return changes, fmt.Errorf("stat copied ignored file %s: %w", cleanRel, lstatErr)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			changes.Modified = append(changes.Modified, cleanRel)
			continue
		}
		curHash, hashErr := sha256FileHex(fullPath)
		if hashErr != nil {
			return changes, fmt.Errorf("hash copied ignored file %s: %w", cleanRel, hashErr)
		}
		if curHash != baseHash {
			changes.Modified = append(changes.Modified, cleanRel)
		}
	}
	sort.Strings(changes.Modified)
	sort.Strings(changes.Deleted)
	return changes, nil
}
