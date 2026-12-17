package work

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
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
			if err := validateSessionName(newName); err != nil {
				return err
			}
			if err := requireSupportedPlatform(); err != nil {
				return err
			}
			cfg, store, err := a.loadConfigAndStore()
			if err != nil {
				return err
			}

			srcSpec, srcDir, err := store.Get(sourceName)
			if err != nil {
				return err
			}
			unlockSrc, err := store.LockSession(sourceName)
			if err != nil {
				return err
			}
			defer unlockSrc()

			rt, err := a.resolveAvailableRuntime(cmd.Context(), cfg, srcSpec)
			if err != nil {
				return err
			}

			state, err := rt.InspectState(cmd.Context(), srcSpec.ContainerName)
			if err != nil {
				return err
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
					return err
				}
				cleanupSessionSSHRelayDir(store.Root(), srcSpec)
			}

			if err := checkNoGitIndexLocks(srcDir, srcSpec); err != nil {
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
				if _, statErr := os.Lstat(srcSub); os.IsNotExist(statErr) {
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
			forkSpec.ContainerName = containerNameForSession(newName)
			forkSpec.Repos = slices.Clone(srcSpec.Repos)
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

func checkNoGitIndexLocks(sessionDir string, spec SessionSpec) error {
	for _, repo := range spec.Repos {
		lockPath := filepath.Join(sessionRepoHostPath(sessionDir, repo), ".git", "index.lock")
		if _, err := os.Lstat(lockPath); err == nil {
			return newCLIError(
				ExitConflict,
				ErrCodeConflict,
				fmt.Sprintf("source session %q has an active Git lock (%s); wait for Git to finish before forking", spec.Name, lockPath),
				nil,
			)
		}
	}
	return nil
}
