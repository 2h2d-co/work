package work

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

func (a *App) newForkCommand() *cobra.Command {
	var detach bool
	var jsonOutput bool
	var stopSource bool

	cmd := &cobra.Command{
		Use:     "fork SOURCE NEW_NAME",
		Short:   "Fork a stopped session via copy-on-write cloning",
		Long:    "Clone a stopped session's workspace, private home, and review repositories via APFS clonefile or Linux FICLONE into a new isolated session.",
		Example: "  work fork warm-base feat-auth\n  work fork warm-base feat-auth -d --json",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			sourceName := args[0]
			newName := args[1]
			if err := validateSessionName(sourceName); err != nil {
				return err
			}
			if err := validateSessionName(newName); err != nil {
				return err
			}
			if sourceName == newName {
				return newCLIError(
					ExitConflict,
					ErrCodeConflict,
					fmt.Sprintf("cannot fork session %q onto itself", sourceName),
					errSessionConflict,
				)
			}
			if err := requireSupportedPlatform(); err != nil {
				return err
			}
			cfg, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}

			// Acquire store-level per-session locks in deterministic sorted order
			// before reading session.json to avoid AB-BA deadlocks and races.
			firstLock, secondLock := sourceName, newName
			if secondLock < firstLock {
				firstLock, secondLock = secondLock, firstLock
			}
			unlockFirst, err := store.LockSessionName(firstLock)
			if err != nil {
				return err
			}
			defer unlockFirst()
			unlockSecond, err := store.LockSessionName(secondLock)
			if err != nil {
				return err
			}
			defer unlockSecond()

			srcSpec, srcDir, err := store.Get(sourceName)
			if err != nil {
				return err
			}
			if _, statErr := os.Lstat(store.SessionDir(newName)); statErr == nil {
				return newCLIError(ExitConflict, ErrCodeConflict, fmt.Sprintf("session %q already exists", newName), errSessionConflict)
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("stat destination session %q: %w", newName, statErr)
			}

			rt, err := a.resolveAvailableRuntime(cmd.Context(), cfg, srcSpec)
			if err != nil {
				return err
			}

			state, err := rt.InspectState(cmd.Context(), srcSpec.ContainerName)
			if err != nil {
				return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
			}
			if state == containerStateRunning || state == containerStateStopped {
				if err := verifyContainerOwnership(cmd.Context(), rt, store.Root(), srcSpec); err != nil {
					return err
				}
			}
			if state == containerStateRunning {
				if !stopSource {
					return newCLIError(
						ExitConflict,
						ErrCodeConflict,
						fmt.Sprintf("source session %q is running; stop it first with `work stop %s` or pass --stop", sourceName, sourceName),
						nil,
					)
				}
				if err := rt.Remove(cmd.Context(), srcSpec.ContainerName); err != nil {
					return wrapCLIError(ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable, err)
				}
				cleanupSessionSSHRelayDir(store.Root(), srcSpec)
			}

			if err := checkNoGitIndexLocks(srcDir, srcSpec); err != nil {
				return err
			}

			forkBranch := defaultSessionBranch(newName)
			if err := validateBranchName(cmd.Context(), forkBranch); err != nil {
				return err
			}
			sessionID, err := newSessionID()
			if err != nil {
				return err
			}

			stageDir, err := store.CreateStage(newName)
			if err != nil {
				return err
			}
			published := false
			defer func() {
				if !published {
					_ = removeAllWithRetry(stageDir)
				}
			}()

			// Replace empty staged subdirectories with CoW clones from source.
			for _, sub := range []string{"workspace", "home", "review"} {
				srcSub := filepath.Join(srcDir, sub)
				dstSub := filepath.Join(stageDir, sub)
				if _, statErr := os.Lstat(srcSub); errors.Is(statErr, os.ErrNotExist) {
					continue
				}
				if err := removeAllWithRetry(dstSub); err != nil {
					return fmt.Errorf("prepare staged %s: %w", sub, err)
				}
				if err := cloneTreeCoW(srcSub, dstSub); err != nil {
					return fmt.Errorf("clone %s from %q: %w", sub, sourceName, err)
				}
			}

			now := time.Now().UTC()
			forkSpec := srcSpec
			forkSpec.Name = newName
			forkSpec.SessionID = sessionID
			forkSpec.ContainerName = containerNameForSession(store.Root(), newName, sessionID)
			forkSpec.Repos = slices.Clone(srcSpec.Repos)
			for i := range forkSpec.Repos {
				forkSpec.Repos[i].Branch = forkBranch
				if err := switchForkedRepoBranchInRoot(stageDir, forkSpec.Repos[i], forkBranch); err != nil {
					return wrapCLIError(ExitPrepFailed, ErrCodePrepFailed, fmt.Errorf("assign branch %s for forked repo %s: %w", forkBranch, forkSpec.Repos[i].Name, err))
				}
			}
			forkSpec.Ports = slices.Clone(srcSpec.Ports)
			forkSpec.EnvPassthrough = slices.Clone(srcSpec.EnvPassthrough)
			forkSpec.Labels = maps.Clone(srcSpec.Labels)
			forkSpec.CreatedAt = now
			forkSpec.UpdatedAt = now
			forkSpec.ArchivedAt = nil
			forkSpec.ArchivedID = ""

			newDir, err := store.PublishStage(stageDir, forkSpec)
			if err != nil {
				return err
			}
			published = true

			status := "stopped"
			var ports []publishedPort
			if !detach {
				if err := a.ensureSessionRunning(cmd.Context(), cfg, rt, forkSpec, newDir); err != nil {
					return err
				}
				status = string(containerStateRunning)
				ports = a.inspectSessionPublishedPorts(cmd.Context(), rt, forkSpec)
			}

			if jsonOutput {
				return json.NewEncoder(a.out).Encode(makeSessionSummary(forkSpec, newDir, rt.Name(), status, ports))
			}
			_, _ = fmt.Fprintf(a.out, "Forked %s -> %s (%s)\n", sourceName, newName, status)
			return nil
		},
	}

	cmd.Flags().BoolVarP(&detach, "detach", "d", false, "create the forked session without starting its container")
	cmd.Flags().BoolVar(&stopSource, "stop", false, "stop the source session container before forking")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output")
	return cmd
}

func repoGitRelPath(repo SessionRepo) string {
	repoRel := path.Clean(filepath.ToSlash(strings.TrimSpace(repo.RelPath)))
	if repoRel == "" || repoRel == "." {
		return ".git"
	}
	return path.Join(repoRel, ".git")
}

func checkNoGitIndexLocks(sessionDir string, spec SessionSpec) error {
	sessRoot, err := openRealDirRoot(sessionDir, "session directory")
	if err != nil {
		return err
	}
	defer func() { _ = sessRoot.Close() }()

	wsRoot, err := openRealSubpathRoot(sessRoot, "workspace", "session workspace")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = wsRoot.Close() }()

	for _, repo := range spec.Repos {
		gitRel := repoGitRelPath(repo)
		gitRoot, err := openRealSubpathRoot(wsRoot, gitRel, "repository .git directory")
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return newCLIError(
				ExitConflict,
				ErrCodeConflict,
				fmt.Sprintf("source session %q repository %q has invalid .git path: %v", spec.Name, repo.Name, err),
				err,
			)
		}
		_, lstatErr := gitRoot.Lstat("index.lock")
		_ = gitRoot.Close()
		if lstatErr == nil {
			return newCLIError(
				ExitConflict,
				ErrCodeConflict,
				fmt.Sprintf("source session %q has an active Git lock (%s/index.lock); wait for Git to finish before forking", spec.Name, gitRel),
				nil,
			)
		}
		if !errors.Is(lstatErr, os.ErrNotExist) {
			return fmt.Errorf("check Git index lock for %q: %w", repo.Name, lstatErr)
		}
	}
	return nil
}

// switchForkedRepoBranchInRoot creates refs/heads/<branch> pointing at the
// cloned repository's current HEAD commit and updates .git/HEAD strictly via
// *os.Root without executing host Git against container-writable workspace data.
func switchForkedRepoBranchInRoot(stageDir string, repo SessionRepo, branch string) error {
	stageRoot, err := openRealDirRoot(stageDir, "staged session directory")
	if err != nil {
		return err
	}
	defer func() { _ = stageRoot.Close() }()

	wsRoot, err := openRealSubpathRoot(stageRoot, "workspace", "staged workspace")
	if err != nil {
		return err
	}
	defer func() { _ = wsRoot.Close() }()

	gitRoot, err := openRealSubpathRoot(wsRoot, repoGitRelPath(repo), "staged repository .git directory")
	if err != nil {
		return err
	}
	defer func() { _ = gitRoot.Close() }()

	headSHA, err := resolveGitHeadCommitInRoot(gitRoot)
	if err != nil {
		return err
	}
	fullRef := "refs/heads/" + branch
	if headSHA != "" {
		refDir := path.Dir(fullRef)
		refLeaf := path.Base(fullRef)
		parentRoot, err := ensureDirInRoot(gitRoot, refDir)
		if err != nil {
			return fmt.Errorf("prepare branch ref dir %s: %w", refDir, err)
		}
		writeErr := atomicWritePrivateFileInRoot(parentRoot, refLeaf, []byte(headSHA+"\n"))
		_ = parentRoot.Close()
		if writeErr != nil {
			return fmt.Errorf("write branch ref %s: %w", fullRef, writeErr)
		}
	}
	if err := atomicWritePrivateFileInRoot(gitRoot, "HEAD", []byte("ref: "+fullRef+"\n")); err != nil {
		return fmt.Errorf("update HEAD to %s: %w", fullRef, err)
	}
	return nil
}

func readRegularFileInRoot(root *os.Root, relPath string, maxBytes int64) ([]byte, error) {
	cleaned := path.Clean(strings.TrimSpace(relPath))
	if cleaned == "" || cleaned == "." || strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return nil, fmt.Errorf("invalid relative file path %q", relPath)
	}
	dir := path.Dir(cleaned)
	leaf := path.Base(cleaned)
	targetRoot := root
	var openedDir *os.Root
	if dir != "." {
		sub, err := openRealSubpathRoot(root, dir, "git metadata directory")
		if err != nil {
			return nil, err
		}
		openedDir = sub
		targetRoot = sub
	}
	defer func() {
		if openedDir != nil {
			_ = openedDir.Close()
		}
	}()
	if err := validateRootEntryName(leaf); err != nil {
		return nil, err
	}
	info, err := targetRoot.Lstat(leaf)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("git metadata file %q must be a regular file", relPath)
	}
	f, err := targetRoot.OpenFile(leaf, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

func resolveGitHeadCommitInRoot(gitRoot *os.Root) (string, error) {
	rawHead, err := readRegularFileInRoot(gitRoot, "HEAD", 4096)
	if err != nil {
		return "", fmt.Errorf("read HEAD: %w", err)
	}
	cur := strings.TrimSpace(string(rawHead))
	for depth := 0; depth < 8; depth++ {
		if gitSHAPattern.MatchString(cur) {
			return cur, nil
		}
		refTarget, isSym := strings.CutPrefix(cur, "ref:")
		if !isSym {
			return "", fmt.Errorf("unexpected HEAD content %q", cur)
		}
		refName := strings.TrimSpace(refTarget)
		if !strings.HasPrefix(refName, "refs/") || strings.Contains(refName, "..") {
			return "", fmt.Errorf("invalid symbolic ref target %q", refName)
		}
		loose, looseErr := readRegularFileInRoot(gitRoot, refName, 4096)
		if looseErr == nil {
			cur = strings.TrimSpace(string(loose))
			continue
		}
		if !errors.Is(looseErr, os.ErrNotExist) {
			return "", fmt.Errorf("read ref %s: %w", refName, looseErr)
		}
		if packedSHA, ok, packErr := lookupPackedRefInRoot(gitRoot, refName); packErr != nil {
			return "", packErr
		} else if ok {
			return packedSHA, nil
		}
		// Unborn branch: no commit yet.
		return "", nil
	}
	return "", errors.New("symbolic ref chain in HEAD exceeded maximum depth")
}

func lookupPackedRefInRoot(gitRoot *os.Root, refName string) (string, bool, error) {
	data, err := readRegularFileInRoot(gitRoot, "packed-refs", 16*1024*1024)
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read packed-refs: %w", err)
	}
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
			continue
		}
		sha, name, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		if strings.TrimSpace(name) == refName && gitSHAPattern.MatchString(sha) {
			return sha, true, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", false, fmt.Errorf("scan packed-refs: %w", err)
	}
	return "", false, nil
}
