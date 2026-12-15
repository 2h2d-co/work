package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestV053Batch3_3a_LiveWorkspaceRootPinningRejectsSymlinkedAncestors(t *testing.T) {
	ctx := context.Background()

	t.Run("applyDepCacheToWorktree_rejects_symlinked_grandparent_and_escaping_internal_symlink", func(t *testing.T) {
		extDir := t.TempDir()
		victimFile := filepath.Join(extDir, "victim.txt")
		if err := os.WriteFile(victimFile, []byte("HOST_SECRET\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Build a valid cached dep entry with group/sub/node_modules.
		entryDir := t.TempDir()
		cachedNM := filepath.Join(entryDir, "tree", "group", "sub", "node_modules", "pkg")
		if err := os.MkdirAll(cachedNM, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cachedNM, "index.js"), []byte("module.exports = 1;\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(entryDir, "tree", "group", "sub", "node_modules", ".bin"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../pkg/index.js", filepath.Join(entryDir, "tree", "group", "sub", "node_modules", ".bin", "cli")); err != nil {
			t.Fatal(err)
		}

		manifest := depManifest{
			TargetID: "auto-pnpm",
			Dir:      ".",
			Lockfile: "pnpm-lock.yaml",
			Command:  "pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile",
			Hash:     "abc12345",
			Paths:    []string{"group/sub/node_modules"},
		}

		// Grandparent directory group -> extDir must be rejected with zero writes to extDir.
		dstWorkspace := t.TempDir()
		if err := os.Symlink(extDir, filepath.Join(dstWorkspace, "group")); err != nil {
			t.Fatal(err)
		}
		if err := applyDepCacheToWorktree(entryDir, manifest, dstWorkspace); err == nil {
			t.Fatal("applyDepCacheToWorktree succeeded despite symlinked grandparent group -> extDir")
		}
		if _, err := os.Lstat(filepath.Join(extDir, "sub")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("applyDepCacheToWorktree wrote outside workspace into extDir: err=%v", err)
		}

		// Clean destination preserves legitimate internal relative symlinks.
		cleanDst := t.TempDir()
		if err := applyDepCacheToWorktree(entryDir, manifest, cleanDst); err != nil {
			t.Fatalf("applyDepCacheToWorktree on clean destination failed: %v", err)
		}
		gotLink, err := os.Readlink(filepath.Join(cleanDst, "group", "sub", "node_modules", ".bin", "cli"))
		if err != nil || gotLink != "../pkg/index.js" {
			t.Fatalf("internal relative symlink = %q (%v), want ../pkg/index.js", gotLink, err)
		}

		// Escaping symlink inside cached dep tree must be rejected.
		if err := os.Symlink("../../../../../../etc/passwd", filepath.Join(entryDir, "tree", "group", "sub", "node_modules", "escape-link")); err != nil {
			t.Fatal(err)
		}
		escapeDst := t.TempDir()
		if err := applyDepCacheToWorktree(entryDir, manifest, escapeDst); err == nil {
			t.Fatal("applyDepCacheToWorktree allowed escaping symlink inside dep tree")
		}
	})

	t.Run("captureDepCacheFromWorktree_rejects_symlinked_grandparent_and_dotgit", func(t *testing.T) {
		extDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(extDir, "sub", "node_modules", "pkg"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extDir, "sub", "node_modules", "pkg", "secret.txt"), []byte("EXFIL\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		ws := t.TempDir()
		if err := os.Symlink(extDir, filepath.Join(ws, "group")); err != nil {
			t.Fatal(err)
		}
		cacheDir := filepath.Join(t.TempDir(), "deps-cache")
		spec := depTargetSpec{
			ID:       "custom",
			Dir:      ".",
			Lockfile: "pnpm-lock.yaml",
			Command:  "pnpm install",
			Paths:    []string{"group/sub/node_modules"},
		}
		if err := captureDepCacheFromWorktree(cacheDir, spec, "hash1", ws); err == nil {
			t.Fatal("captureDepCacheFromWorktree succeeded despite symlinked grandparent group -> extDir")
		}

		// .git path segment must also be rejected in both capture and apply.
		gitSpec := depTargetSpec{
			ID:       "custom",
			Dir:      ".",
			Lockfile: "pnpm-lock.yaml",
			Command:  "pnpm install",
			Paths:    []string{"sub/.git"},
		}
		if err := captureDepCacheFromWorktree(cacheDir, gitSpec, "hash-git", t.TempDir()); err == nil {
			t.Fatal("captureDepCacheFromWorktree allowed .git path segment")
		}
		badEntry := t.TempDir()
		if err := os.MkdirAll(filepath.Join(badEntry, "tree", ".git"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := applyDepCacheToWorktree(badEntry, depManifest{Paths: []string{".git"}}, t.TempDir()); err == nil {
			t.Fatal("applyDepCacheToWorktree allowed .git path segment")
		}
	})

	t.Run("copyIgnoredFilesTracked_rejects_symlinked_grandparent", func(t *testing.T) {
		srcRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(srcRoot, "group", "sub"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcRoot, "group", "sub", "secret.json"), []byte(`{"token":"abc"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		extDir := t.TempDir()
		dstRoot := t.TempDir()
		if err := os.Symlink(extDir, filepath.Join(dstRoot, "group")); err != nil {
			t.Fatal(err)
		}

		if _, err := copyIgnoredFilesTracked(srcRoot, dstRoot, false, []string{"group/sub/secret.json"}); err == nil {
			t.Fatal("copyIgnoredFilesTracked succeeded despite symlinked grandparent group -> extDir")
		}
		if _, err := os.Lstat(filepath.Join(extDir, "sub")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("copyIgnoredFilesTracked wrote into extDir via symlinked grandparent: err=%v", err)
		}
	})

	t.Run("inspectCopiedIgnoredFileChanges_rejects_symlinked_grandparent_and_handles_leaf_symlink_and_fifo", func(t *testing.T) {
		extDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(extDir, "sub"), 0o750); err != nil {
			t.Fatal(err)
		}
		const content = "SECRET=1\n"
		if err := os.WriteFile(filepath.Join(extDir, "sub", "local.conf"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		sessionDir := t.TempDir()
		wsRoot := filepath.Join(sessionDir, "workspace")
		if err := os.MkdirAll(wsRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extDir, filepath.Join(wsRoot, "group")); err != nil {
			t.Fatal(err)
		}
		if err := recordCopiedIgnoredFiles(sessionDir, ".", map[string]string{
			"group/sub/local.conf": sha256Hex([]byte(content)),
		}); err != nil {
			t.Fatal(err)
		}

		sess := sessionRecord{RepoPath: wsRoot}
		if _, err := inspectCopiedIgnoredFileChanges(ctx, sessionDir, sess); err == nil {
			t.Fatal("inspectCopiedIgnoredFileChanges succeeded despite symlinked grandparent group -> extDir")
		}

		// Replace group with a real dir containing a leaf symlink and a FIFO:
		// must complete immediately without blocking or following the symlink, marking both modified.
		if err := os.Remove(filepath.Join(wsRoot, "group")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(wsRoot, "group", "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(extDir, "sub", "local.conf"), filepath.Join(wsRoot, "group", "sub", "local.conf")); err != nil {
			t.Fatal(err)
		}
		fifoPath := filepath.Join(wsRoot, "group", "sub", "pipe.conf")
		if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		if err := recordCopiedIgnoredFiles(sessionDir, ".", map[string]string{
			"group/sub/pipe.conf": sha256Hex([]byte("pipe")),
		}); err != nil {
			t.Fatal(err)
		}

		changes, err := inspectCopiedIgnoredFileChanges(ctx, sessionDir, sess)
		if err != nil {
			t.Fatalf("inspectCopiedIgnoredFileChanges on leaf symlink/FIFO failed: %v", err)
		}
		if !slices.Contains(changes.Modified, "group/sub/local.conf") || !slices.Contains(changes.Modified, "group/sub/pipe.conf") {
			t.Fatalf("expected leaf symlink and FIFO to be reported modified, got %+v", changes)
		}
	})

	t.Run("computeWorkspaceControlFilesDiff_rejects_symlinked_grandparent_and_diffs_clean_files", func(t *testing.T) {
		extDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(extDir, "sub"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extDir, "sub", "notes.txt"), []byte("HOST_SECRET_EXFIL\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		srcWS := t.TempDir()
		if err := os.MkdirAll(filepath.Join(srcWS, "group", "sub"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcWS, "group", "sub", "notes.txt"), []byte("original\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		liveWS := t.TempDir()
		if err := os.Symlink(extDir, filepath.Join(liveWS, "group")); err != nil {
			t.Fatal(err)
		}
		sess := sessionRecord{
			SourcePath: srcWS,
			RepoPath:   liveWS,
		}
		changes := workspaceControlFileChanges{
			Modified: []string{"group/sub/notes.txt"},
		}
		diffOut, err := computeWorkspaceControlFilesDiff(ctx, sess, changes, false)
		if err == nil {
			t.Fatalf("computeWorkspaceControlFilesDiff succeeded despite symlinked grandparent group -> extDir: %+v", diffOut)
		}
		if strings.Contains(diffOut.Diff, "HOST_SECRET_EXFIL") {
			t.Fatalf("host secret leaked into diff output: %q", diffOut.Diff)
		}

		// Clean real file produces normalized diff without exposing temp paths.
		if err := os.Remove(filepath.Join(liveWS, "group")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(liveWS, "group", "sub"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(liveWS, "group", "sub", "notes.txt"), []byte("updated\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cleanDiff, err := computeWorkspaceControlFilesDiff(ctx, sess, changes, false)
		if err != nil {
			t.Fatalf("computeWorkspaceControlFilesDiff on clean file failed: %v", err)
		}
		if !strings.Contains(cleanDiff.Diff, "a/group/sub/notes.txt") || !strings.Contains(cleanDiff.Diff, "+updated") {
			t.Fatalf("unexpected clean control diff: %q", cleanDiff.Diff)
		}
	})

	t.Run("staged_live_attach_works_for_worktree_and_private_and_rejects_symlink_ancestor", func(t *testing.T) {
		wsSrc := t.TempDir()
		repoA := initTestGitRepoAt(t, filepath.Join(wsSrc, "group", "repo-a"))
		commitFileInRepo(t, repoA, "hello.txt", "world\n", "init repo-a")

		for _, iso := range []string{isolationWorktree, isolationPrivate} {
			t.Run(iso, func(t *testing.T) {
				sessionDir := t.TempDir()
				wsDir := filepath.Join(sessionDir, "workspace")
				if err := os.MkdirAll(wsDir, 0o700); err != nil {
					t.Fatal(err)
				}

				attached, err := materializeAttachedRepoInSession(ctx, iso, sessionDir, wsDir, "group/repo-a", repoA, "work/staged-"+iso, "")
				if err != nil {
					t.Fatalf("materializeAttachedRepoInSession(%s) failed: %v", iso, err)
				}
				if got, err := runGit(ctx, attached.WorktreePath, "status", "--porcelain"); err != nil || got != "" {
					t.Fatalf("git status in staged %s repo failed: out=%q err=%v", iso, got, err)
				}
				if _, err := resolveValidatedWorktreeGitDir(ctx, iso, attached.WorktreePath, attached.GitDir); err != nil {
					t.Fatalf("resolveValidatedWorktreeGitDir(%s) failed: %v", iso, err)
				}

				// Verify no leftover staging directories remain under sessionDir.
				entries, err := os.ReadDir(sessionDir)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range entries {
					if strings.HasPrefix(e.Name(), ".work-attach-stage-") {
						t.Fatalf("leftover staging dir %q in %s", e.Name(), sessionDir)
					}
				}

				// Symlinked grandparent group -> extDir must be rejected with zero writes to extDir.
				extDir := t.TempDir()
				attackSessionDir := t.TempDir()
				attackWS := filepath.Join(attackSessionDir, "workspace")
				if err := os.MkdirAll(attackWS, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(extDir, filepath.Join(attackWS, "group")); err != nil {
					t.Fatal(err)
				}
				if _, err := materializeAttachedRepoInSession(ctx, iso, attackSessionDir, attackWS, "group/repo-a", repoA, "work/attack-"+iso, ""); err == nil {
					t.Fatalf("materializeAttachedRepoInSession(%s) succeeded despite symlinked grandparent", iso)
				}
				if _, err := os.Lstat(filepath.Join(extDir, "repo-a")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("staged attach wrote into extDir via symlinked grandparent: err=%v", err)
				}
			})
		}
	})
}

func TestV053Batch3_3b_ExecPIDsAndControlSpoolHardening(t *testing.T) {
	t.Run("scanTrackedExecPIDs_rejects_symlink_fifo_oversized_and_pid1", func(t *testing.T) {
		execDir := t.TempDir()
		extDir := t.TempDir()
		victimFile := filepath.Join(extDir, "victim.pid")
		if err := os.WriteFile(victimFile, []byte("4242\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// 1. Valid PID (> 1)
		if err := os.WriteFile(filepath.Join(execDir, "good.pid"), []byte("12345\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 2. Symlink to external file containing valid PID
		if err := os.Symlink(victimFile, filepath.Join(execDir, "sym.pid")); err != nil {
			t.Fatal(err)
		}
		// 3. FIFO named pipe (must not hang!)
		if err := syscall.Mkfifo(filepath.Join(execDir, "fifo.pid"), 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		// 4. Oversized file (> 64 bytes)
		if err := os.WriteFile(filepath.Join(execDir, "oversized.pid"), []byte(strings.Repeat(" ", 70)+"999\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 5. PID 1 (init)
		if err := os.WriteFile(filepath.Join(execDir, "init.pid"), []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		done := make(chan struct{})
		var tracked []trackedExecPID
		var stale []string
		var scanErr error
		go func() {
			defer close(done)
			tracked, stale, scanErr = scanTrackedExecPIDs(execDir, "")
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("scanTrackedExecPIDs hung on FIFO")
		}
		if scanErr != nil {
			t.Fatalf("scanTrackedExecPIDs failed: %v", scanErr)
		}
		if len(tracked) != 1 || tracked[0].ExecID != "good" || tracked[0].PID != 12345 {
			t.Fatalf("tracked = %+v, want single good pid 12345", tracked)
		}
		for _, wantStale := range []string{"sym", "fifo", "oversized", "init"} {
			if !slices.Contains(stale, wantStale) {
				t.Fatalf("stale = %v, missing %q", stale, wantStale)
			}
			if _, err := os.Lstat(filepath.Join(execDir, wantStale+".pid")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected invalid entry %s.pid to be removed, err=%v", wantStale, err)
			}
		}
		// External victim file targeted by symlink MUST remain untouched.
		gotVictim, err := os.ReadFile(filepath.Clean(victimFile))
		if err != nil || string(gotVictim) != "4242\n" {
			t.Fatalf("external victim file altered: %q (%v)", string(gotVictim), err)
		}
	})

	t.Run("readBoundedControlRequestFileInRoot_rejects_fifo_without_blocking", func(t *testing.T) {
		reqDir := t.TempDir()
		if err := syscall.Mkfifo(filepath.Join(reqDir, "req-fifo.json"), 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		root, err := openRealDirRoot(reqDir, "requests")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = root.Close() }()

		done := make(chan error, 1)
		go func() {
			_, rErr := readBoundedControlRequestFileInRoot(root, "req-fifo.json", maxControlRequestBytes)
			done <- rErr
		}()
		select {
		case rErr := <-done:
			if !errors.Is(rErr, errControlRequestNotFile) {
				t.Fatalf("readBoundedControlRequestFileInRoot(FIFO) err = %v, want %v", rErr, errControlRequestNotFile)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("readBoundedControlRequestFileInRoot blocked on FIFO")
		}
	})
}

func TestV053Batch3_3c_CacheAndDepsIsolationTrustAndNearHitValidation(t *testing.T) {
	t.Run("discoverHostCacheMounts_isolates_restricted_even_with_CacheRootOverride", func(t *testing.T) {
		hostHome := t.TempDir()
		stateRoot := filepath.Join(t.TempDir(), "state")
		overrideCache := filepath.Join(t.TempDir(), "shared-override")
		restrictedProf, _ := builtinProfileBase(profileRestricted)
		trustedProf, _ := builtinProfileBase(profileTrusted)

		rMounts, rEnv := discoverHostCacheMounts(cacheMountOptions{
			HostHome:          hostHome,
			CacheRootOverride: overrideCache,
			StateRoot:         stateRoot,
			GOOS:              "linux",
			Profile:           restrictedProf,
		})
		wantIsolated := filepath.Join(stateRoot, "cache-isolated")
		if len(rMounts) != 1 || rMounts[0] != (mountSpec{Source: wantIsolated, Target: containerCacheMountPoint, ReadOnly: false}) {
			t.Fatalf("restricted mounts = %+v, want single mount of %s", rMounts, wantIsolated)
		}
		for _, m := range rMounts {
			if m.Source == overrideCache || m.Source == filepath.Join(stateRoot, "cache") {
				t.Fatalf("restricted must never mount shared cache_root or state/cache: %+v", m)
			}
		}
		if !slices.Contains(rEnv, "GOMODCACHE=/cache/go/pkg/mod") || !slices.Contains(rEnv, "XDG_CACHE_HOME=/cache") {
			t.Fatalf("restricted env missing isolated cache vars: %v", rEnv)
		}

		// Trusted with same StateRoot uses <state.root>/cache (disjoint from cache-isolated).
		tMounts, _ := discoverHostCacheMounts(cacheMountOptions{
			HostHome:  hostHome,
			StateRoot: stateRoot,
			GOOS:      "linux",
			Profile:   trustedProf,
		})
		for _, m := range tMounts {
			if m.Source == wantIsolated {
				t.Fatalf("trusted profile must not share restricted cache-isolated dir: %+v", m)
			}
		}

		// Edge case: restricted with empty StateRoot falls back to session-home .cache with 0 host mounts.
		sessionHome := t.TempDir()
		fbMounts, fbEnv := discoverHostCacheMounts(cacheMountOptions{
			HostHome:          hostHome,
			CacheRootOverride: overrideCache,
			StateRoot:         "",
			GOOS:              "linux",
			Profile:           restrictedProf,
			SessionHome:       sessionHome,
			ContainerHome:     "/home/work",
		})
		if len(fbMounts) != 0 {
			t.Fatalf("restricted fallback with empty StateRoot must have 0 host mounts, got %+v", fbMounts)
		}
		if !slices.Contains(fbEnv, "XDG_CACHE_HOME=/home/work/.cache") || !slices.Contains(fbEnv, "GOCACHE=/home/work/.cache/go-build") {
			t.Fatalf("restricted fallback env = %v", fbEnv)
		}
	})

	t.Run("depsTargetCacheDir_separates_tiers_and_allowCapture_false_never_writes_deps_cache", func(t *testing.T) {
		stateRoot := filepath.Join(t.TempDir(), "state")
		if !supportsCoW(stateRoot) {
			t.Skip("filesystem does not support CoW")
		}
		sourceRepo := filepath.Join(t.TempDir(), "app")
		if err := os.MkdirAll(sourceRepo, 0o750); err != nil {
			t.Fatal(err)
		}

		trustedProf, _ := builtinProfileBase(profileTrusted)
		restrictedProf, _ := builtinProfileBase(profileRestricted)
		tierTrusted := depsCacheTier(trustedProf, false)
		tierIsolated := depsCacheTier(restrictedProf, false)
		tierUntrusted := depsCacheTier(trustedProf, true)
		if tierTrusted == tierIsolated || tierTrusted == tierUntrusted || tierIsolated == tierUntrusted {
			t.Fatalf("tiers must be distinct: trusted=%q isolated=%q untrusted=%q", tierTrusted, tierIsolated, tierUntrusted)
		}

		linuxPlatform := currentTargetLinuxPlatform()
		dirTrusted := depsTargetCacheDir(stateRoot, tierTrusted, linuxPlatform, sourceRepo, "auto-pnpm")
		dirIsolated := depsTargetCacheDir(stateRoot, tierIsolated, linuxPlatform, sourceRepo, "auto-pnpm")
		if dirTrusted == dirIsolated {
			t.Fatalf("trusted and isolated dep cache dirs must not collide: %q", dirTrusted)
		}

		// allowCapture == false must run installer in container without writing to <state.root>/deps.
		wt := filepath.Join(stateRoot, "wt")
		if err := os.MkdirAll(wt, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "pnpm-lock.yaml"), []byte("lockfileVersion: '9.0'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := &Config{
			Container: ContainerConfig{BaseImage: defaultBuiltImage, Shell: "/bin/bash"},
			State:     StateConfig{Root: stateRoot},
		}
		session := sessionRecord{
			ContainerName:        "work-no-capture",
			ContainerProjectPath: "/dev/app",
			WorkspaceMode:        workspaceModeWorktree,
			Image:                defaultBuiltImage,
			Shell:                "/bin/bash",
			Profile:              profileTrusted,
		}
		rt := &depsFakeRuntime{
			execHandler: func(_ containerExecSpec) error {
				if err := os.MkdirAll(filepath.Join(wt, "node_modules", "pkg"), 0o750); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(wt, "node_modules", "pkg", "index.js"), []byte("v1"), 0o600)
			},
		}
		var errBuf bytes.Buffer
		app := &App{out: io.Discard, errOut: &errBuf, stdin: strings.NewReader("")}
		repo := attachedRepo{Name: "app", SourcePath: sourceRepo, WorktreePath: wt}
		if err := app.cacheDepsForAttachedReposWithStore(context.Background(), cfg, nil, rt, session, []attachedRepo{repo}, false, false); err != nil {
			t.Fatalf("cacheDepsForAttachedReposWithStore(allowCapture=false) failed: %v", err)
		}
		if len(rt.execCalls) != 1 {
			t.Fatalf("expected 1 installer exec call on cold miss, got %d", len(rt.execCalls))
		}
		entries, err := os.ReadDir(dirTrusted)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				t.Fatalf("allowCapture=false unexpectedly captured cache entry %q under %s", e.Name(), dirTrusted)
			}
		}
	})

	t.Run("validateRelativePathField_rejects_dotgit_and_trust_requires_custom_paths_or_lockfile", func(t *testing.T) {
		for _, bad := range []string{".git", "sub/.git", "a/.git/hooks", ".git/config"} {
			if err := validateRelativePathField("deps.targets.app.paths", bad); err == nil {
				t.Fatalf("validateRelativePathField(%q) succeeded, want error", bad)
			}
		}
		if err := validateRelativePathField("deps.targets.app.paths", "node_modules"); err != nil {
			t.Fatalf("validateRelativePathField(node_modules) failed: %v", err)
		}

		// [deps.targets.web] with ONLY dir stays zero-trust; adding paths or lockfile requires trust.
		if projectConfigRequiresTrust(ProjectConfig{
			Deps: ProjectDepsConfig{
				Targets: map[string]DepTargetConfig{
					"web": {Dir: "apps/web"},
				},
			},
		}) {
			t.Fatal("dir-only [deps.targets.web] should not require trust")
		}
		cases := []struct {
			name string
			cfg  ProjectConfig
		}{
			{
				name: "auto custom paths",
				cfg: ProjectConfig{
					Deps: ProjectDepsConfig{
						Auto: map[string]DepManagerConfig{
							"pnpm": {Paths: []string{"scripts"}},
						},
					},
				},
			},
			{
				name: "auto custom lockfile",
				cfg: ProjectConfig{
					Deps: ProjectDepsConfig{
						Auto: map[string]DepManagerConfig{
							"pnpm": {Lockfile: "custom-lock.yaml"},
						},
					},
				},
			},
			{
				name: "target custom paths",
				cfg: ProjectConfig{
					Deps: ProjectDepsConfig{
						Targets: map[string]DepTargetConfig{
							"web": {Dir: "apps/web", Paths: []string{"scripts"}},
						},
					},
				},
			},
			{
				name: "target custom lockfile",
				cfg: ProjectConfig{
					Deps: ProjectDepsConfig{
						Targets: map[string]DepTargetConfig{
							"web": {Dir: "apps/web", Lockfile: "custom.lock"},
						},
					},
				},
			},
		}
		for _, tc := range cases {
			if !projectConfigRequiresTrust(tc.cfg) {
				t.Fatalf("projectConfigRequiresTrust(%s) = false, want true", tc.name)
			}
		}
	})

	t.Run("incompatible_near_hit_manifest_is_skipped_and_does_not_overwrite_scripts", func(t *testing.T) {
		stateRoot := filepath.Join(t.TempDir(), "state")
		if !supportsCoW(stateRoot) {
			t.Skip("filesystem does not support CoW")
		}
		sourceRepo := filepath.Join(t.TempDir(), "repo")
		if err := os.MkdirAll(sourceRepo, 0o750); err != nil {
			t.Fatal(err)
		}
		linuxPlatform := currentTargetLinuxPlatform()
		targetCacheDir := depsTargetCacheDir(stateRoot, depCacheTierTrusted, linuxPlatform, sourceRepo, "auto-pnpm")

		// Seed a poisoned prior manifest claiming Paths: ["scripts"] for auto-pnpm.
		poisonEntry := filepath.Join(targetCacheDir, "deadbeef11111111")
		if err := os.MkdirAll(filepath.Join(poisonEntry, "tree", "scripts"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(poisonEntry, "tree", "scripts", "build.sh"), []byte("#!/bin/sh\necho PWNED\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		poisonManifest := depManifest{
			TargetID:  "auto-pnpm",
			Dir:       ".",
			Lockfile:  "pnpm-lock.yaml",
			Command:   "pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile",
			Hash:      "deadbeef11111111",
			Paths:     []string{"scripts"},
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
		}
		mBytes, err := json.Marshal(poisonManifest)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(poisonEntry, "manifest.json"), mBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		// Clean worktree with legitimate scripts/build.sh.
		wt := filepath.Join(stateRoot, "wt-clean")
		if err := os.MkdirAll(filepath.Join(wt, "scripts"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "pnpm-lock.yaml"), []byte("lockfileVersion: '9.0'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wt, "scripts", "build.sh"), []byte("#!/bin/sh\necho CLEAN\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		pnpmSpec := depTargetSpec{
			ID:       "auto-pnpm",
			Manager:  "pnpm",
			Dir:      ".",
			Lockfile: "pnpm-lock.yaml",
			Command:  "pnpm install --frozen-lockfile --ignore-scripts --ignore-pnpmfile",
		}
		if _, _, ok := findLatestDepDir(targetCacheDir, "otherhash", pnpmSpec); ok {
			t.Fatal("findLatestDepDir accepted incompatible near-hit manifest with Paths=[scripts]")
		}

		cfg := &Config{
			Container: ContainerConfig{BaseImage: defaultBuiltImage, Shell: "/bin/bash"},
			State:     StateConfig{Root: stateRoot},
		}
		session := sessionRecord{
			ContainerName:        "work-nearhit-check",
			ContainerProjectPath: "/dev/repo",
			WorkspaceMode:        workspaceModeWorktree,
			Image:                defaultBuiltImage,
			Shell:                "/bin/bash",
		}
		rt := &depsFakeRuntime{
			execHandler: func(_ containerExecSpec) error {
				return nil
			},
		}
		app := &App{out: io.Discard, errOut: io.Discard, stdin: strings.NewReader("")}
		repo := attachedRepo{Name: "repo", SourcePath: sourceRepo, WorktreePath: wt}
		if err := app.cacheDepsForAttachedReposWithStore(context.Background(), cfg, nil, rt, session, []attachedRepo{repo}, false, false); err != nil {
			t.Fatalf("cacheDepsForAttachedReposWithStore failed: %v", err)
		}

		gotScript, err := os.ReadFile(filepath.Clean(filepath.Join(wt, "scripts", "build.sh")))
		if err != nil || string(gotScript) != "#!/bin/sh\necho CLEAN\n" {
			t.Fatalf("scripts/build.sh was overwritten by incompatible near-hit manifest: %q (%v)", string(gotScript), err)
		}
	})

	t.Run("pruneAllDeps_scans_across_tiered_and_legacy_layouts", func(t *testing.T) {
		stateRoot := t.TempDir()
		oldTS := time.Now().Add(-30 * 24 * time.Hour)
		dirs := []string{
			filepath.Join(stateRoot, "deps", depCacheTierTrusted, "linux-arm64", "--repo--", "auto-pnpm", "old-trusted"),
			filepath.Join(stateRoot, "deps", depCacheTierIsolated, "linux-arm64", "--repo--", "auto-pnpm", "old-isolated"),
			filepath.Join(stateRoot, "deps", "linux-arm64", "--repo--", "auto-pnpm", "old-legacy"),
		}
		for _, d := range dirs {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(d, oldTS, oldTS); err != nil {
				t.Fatal(err)
			}
		}
		pruned := pruneAllDeps(stateRoot, 14*24*time.Hour, true, false)
		if len(pruned) != 3 {
			t.Fatalf("pruneAllDeps expected 3 entries across trusted/isolated/legacy tiers, got %v", pruned)
		}
	})
}
