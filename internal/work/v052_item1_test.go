package work

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCopyIgnoredFilesContainmentAndEnvGating(t *testing.T) {
	t.Run("blocks escaping ancestor and leaf symlinks on source", func(t *testing.T) {
		outsideDir := t.TempDir()
		outsideSecret := filepath.Join(outsideDir, "secret.txt")
		if err := os.WriteFile(outsideSecret, []byte("TOP_SECRET\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		srcRoot := t.TempDir()
		dstRoot := t.TempDir()
		if err := os.Symlink(outsideDir, filepath.Join(srcRoot, "sub")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideSecret, filepath.Join(srcRoot, "leaf.txt")); err != nil {
			t.Fatal(err)
		}

		if err := copyIgnoredFiles(srcRoot, dstRoot, false, []string{"sub/secret.txt"}); err == nil {
			t.Fatal("expected error for escaping ancestor symlink in sourceRoot")
		}
		if _, err := os.Lstat(filepath.Join(dstRoot, "sub", "secret.txt")); !os.IsNotExist(err) {
			t.Fatalf("expected no copied file for escaping ancestor symlink, err=%v", err)
		}

		if err := copyIgnoredFiles(srcRoot, dstRoot, false, []string{"leaf.txt"}); err == nil {
			t.Fatal("expected error for escaping leaf symlink in sourceRoot")
		}
		if _, err := os.Lstat(filepath.Join(dstRoot, "leaf.txt")); !os.IsNotExist(err) {
			t.Fatalf("expected no copied file for escaping leaf symlink, err=%v", err)
		}
	})

	t.Run("blocks ancestor and leaf symlinks on destination without modifying host target", func(t *testing.T) {
		victimDir := t.TempDir()
		victimNested := filepath.Join(victimDir, "config.json")
		victimLeaf := filepath.Join(victimDir, "shared.conf")
		if err := os.WriteFile(victimNested, []byte("precious-nested\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(victimLeaf, []byte("precious-leaf\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		srcRoot := t.TempDir()
		dstRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(srcRoot, "sub"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcRoot, "sub", "config.json"), []byte("overwrite\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcRoot, "shared.conf"), []byte("overwrite\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := os.Symlink(victimDir, filepath.Join(dstRoot, "sub")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victimLeaf, filepath.Join(dstRoot, "shared.conf")); err != nil {
			t.Fatal(err)
		}

		if err := copyIgnoredFiles(srcRoot, dstRoot, false, []string{"sub/config.json"}); err == nil {
			t.Fatal("expected error for ancestor symlink in destRoot")
		}
		gotNested, err := os.ReadFile(filepath.Clean(victimNested))
		if err != nil || string(gotNested) != "precious-nested\n" {
			t.Fatalf("victim nested file modified or deleted: content=%q err=%v", string(gotNested), err)
		}

		if err := copyIgnoredFiles(srcRoot, dstRoot, false, []string{"shared.conf"}); err == nil {
			t.Fatal("expected error for leaf symlink in destRoot")
		}
		gotLeaf, err := os.ReadFile(filepath.Clean(victimLeaf))
		if err != nil || string(gotLeaf) != "precious-leaf\n" {
			t.Fatalf("victim leaf file modified or deleted: content=%q err=%v", string(gotLeaf), err)
		}
	})

	t.Run("blocks env secrets when copyEnv is false and allows them when copyEnv is true", func(t *testing.T) {
		srcRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(srcRoot, "sub"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcRoot, ".env"), []byte("SECRET=root\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcRoot, "sub", ".env.local"), []byte("SECRET=sub\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(".env", filepath.Join(srcRoot, "sneaky")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcRoot, "local.json"), []byte(`{"ok":true}`), 0o600); err != nil {
			t.Fatal(err)
		}

		dstNoEnv := t.TempDir()
		if err := copyIgnoredFiles(srcRoot, dstNoEnv, false, []string{".env", "sub/.env.local", "sneaky", "local.json"}); err != nil {
			t.Fatalf("copyIgnoredFiles(copyEnv=false) failed: %v", err)
		}
		for _, blocked := range []string{".env", filepath.Join("sub", ".env.local"), "sneaky"} {
			if _, err := os.Lstat(filepath.Join(dstNoEnv, blocked)); !os.IsNotExist(err) {
				t.Fatalf("expected %s to be blocked when copyEnv=false, err=%v", blocked, err)
			}
		}
		gotLocal, err := os.ReadFile(filepath.Clean(filepath.Join(dstNoEnv, "local.json")))
		if err != nil || string(gotLocal) != `{"ok":true}` {
			t.Fatalf("local.json = %q, err=%v", string(gotLocal), err)
		}

		dstWithEnv := t.TempDir()
		if err := copyIgnoredFiles(srcRoot, dstWithEnv, true, []string{"sub/.env.local"}); err != nil {
			t.Fatalf("copyIgnoredFiles(copyEnv=true) failed: %v", err)
		}
		gotRootEnv, err := os.ReadFile(filepath.Clean(filepath.Join(dstWithEnv, ".env")))
		if err != nil || string(gotRootEnv) != "SECRET=root\n" {
			t.Fatalf(".env = %q, err=%v", string(gotRootEnv), err)
		}
		gotSubEnv, err := os.ReadFile(filepath.Clean(filepath.Join(dstWithEnv, "sub", ".env.local")))
		if err != nil || string(gotSubEnv) != "SECRET=sub\n" {
			t.Fatalf("sub/.env.local = %q, err=%v", string(gotSubEnv), err)
		}
	})

	t.Run("allows valid in-repo relative symlink on source", func(t *testing.T) {
		srcRoot := t.TempDir()
		dstRoot := t.TempDir()
		if err := os.MkdirAll(filepath.Join(srcRoot, "packages", "web"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcRoot, "shared.json"), []byte(`{"shared":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../shared.json", filepath.Join(srcRoot, "packages", "web", "shared.json")); err != nil {
			t.Fatal(err)
		}

		if err := copyIgnoredFiles(srcRoot, dstRoot, false, []string{"packages/web/shared.json"}); err != nil {
			t.Fatalf("expected in-repo relative symlink to be allowed, got: %v", err)
		}
		dstFile := filepath.Join(dstRoot, "packages", "web", "shared.json")
		info, err := os.Lstat(dstFile)
		if err != nil {
			t.Fatalf("stat copied file: %v", err)
		}
		if !info.Mode().IsRegular() {
			t.Fatalf("expected regular file at %s, got mode %v", dstFile, info.Mode())
		}
		got, err := os.ReadFile(filepath.Clean(dstFile))
		if err != nil || string(got) != `{"shared":1}` {
			t.Fatalf("copied content = %q, err=%v", string(got), err)
		}
	})
}

func TestDepCacheSymlinkContainmentAndInternalSymlinkPreservation(t *testing.T) {
	t.Run("capture rejects symlinked target and ancestor symlink", func(t *testing.T) {
		outsideDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(outsideDir, "node_modules"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outsideDir, "node_modules", "secret.txt"), []byte("HOST_SECRET\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		cacheDir := filepath.Join(t.TempDir(), "deps-cache")

		// Case 1: leaf symlink target (node_modules -> outsideDir/node_modules).
		wtLeaf := t.TempDir()
		if err := os.Symlink(filepath.Join(outsideDir, "node_modules"), filepath.Join(wtLeaf, "node_modules")); err != nil {
			t.Fatal(err)
		}
		specLeaf := depTargetSpec{ID: "auto-npm", Dir: ".", Paths: []string{"node_modules"}}
		if err := captureDepCacheFromWorktree(cacheDir, specLeaf, "hash-leaf", wtLeaf); err == nil {
			t.Fatal("expected captureDepCacheFromWorktree to reject symlinked leaf target")
		}
		if _, err := os.Stat(filepath.Join(cacheDir, "hash-leaf")); !os.IsNotExist(err) {
			t.Fatalf("cache entry should not be promoted on symlink rejection, err=%v", err)
		}

		// Case 2: ancestor symlink (apps/web -> outsideDir).
		wtAncestor := t.TempDir()
		if err := os.MkdirAll(filepath.Join(wtAncestor, "apps"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(wtAncestor, "apps", "web")); err != nil {
			t.Fatal(err)
		}
		specAncestor := depTargetSpec{ID: "auto-pnpm", Dir: ".", Paths: []string{"apps/web/node_modules"}}
		if err := captureDepCacheFromWorktree(cacheDir, specAncestor, "hash-ancestor", wtAncestor); err == nil {
			t.Fatal("expected captureDepCacheFromWorktree to reject ancestor symlink")
		}
		if _, err := os.Stat(filepath.Join(cacheDir, "hash-ancestor")); !os.IsNotExist(err) {
			t.Fatalf("cache entry should not be promoted on ancestor symlink rejection, err=%v", err)
		}
	})

	t.Run("capture and apply preserve internal symlinks while apply blocks ancestor and leaf symlinks", func(t *testing.T) {
		srcWorktree := t.TempDir()
		// Populate pnpm-style node_modules and .venv with internal symlinks.
		pnpmPkgDir := filepath.Join(srcWorktree, "apps", "web", "node_modules", ".pnpm", "pkg@1.0.0", "node_modules", "pkg")
		if err := os.MkdirAll(pnpmPkgDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pnpmPkgDir, "index.js"), []byte("export const ok = true;\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(srcWorktree, "apps", "web", "node_modules", ".bin"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(".pnpm/pkg@1.0.0/node_modules/pkg", filepath.Join(srcWorktree, "apps", "web", "node_modules", "pkg")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../pkg/index.js", filepath.Join(srcWorktree, "apps", "web", "node_modules", ".bin", "cli")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(srcWorktree, ".venv", "bin"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(srcWorktree, ".venv", "bin", "python3"), []byte("#!/bin/sh\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("python3", filepath.Join(srcWorktree, ".venv", "bin", "python")); err != nil {
			t.Fatal(err)
		}

		cacheDir := filepath.Join(t.TempDir(), "deps-cache")
		spec := depTargetSpec{
			ID:       "polyglot",
			Dir:      ".",
			Lockfile: "pnpm-lock.yaml",
			Command:  "pnpm install",
			Paths:    []string{"apps/web/node_modules", ".venv"},
		}
		if err := captureDepCacheFromWorktree(cacheDir, spec, "hash-ok", srcWorktree); err != nil {
			t.Fatalf("captureDepCacheFromWorktree failed: %v", err)
		}
		entryDir := filepath.Join(cacheDir, "hash-ok")
		manifest, err := readDepManifest(entryDir)
		if err != nil {
			t.Fatalf("readDepManifest: %v", err)
		}

		// Positive: apply into clean destination worktree preserves all internal symlinks.
		dstClean := t.TempDir()
		if err := applyDepCacheToWorktree(entryDir, manifest, dstClean); err != nil {
			t.Fatalf("applyDepCacheToWorktree failed: %v", err)
		}
		gotPkgLink, err := os.Readlink(filepath.Join(dstClean, "apps", "web", "node_modules", "pkg"))
		if err != nil || gotPkgLink != ".pnpm/pkg@1.0.0/node_modules/pkg" {
			t.Fatalf("node_modules/pkg symlink = %q, err=%v", gotPkgLink, err)
		}
		gotBinLink, err := os.Readlink(filepath.Join(dstClean, "apps", "web", "node_modules", ".bin", "cli"))
		if err != nil || gotBinLink != "../pkg/index.js" {
			t.Fatalf("node_modules/.bin/cli symlink = %q, err=%v", gotBinLink, err)
		}
		gotPyLink, err := os.Readlink(filepath.Join(dstClean, ".venv", "bin", "python"))
		if err != nil || gotPyLink != "python3" {
			t.Fatalf(".venv/bin/python symlink = %q, err=%v", gotPyLink, err)
		}

		// Negative 1: ancestor symlink under dst must be rejected without wiping victimDir.
		victimDir := t.TempDir()
		victimFile := filepath.Join(victimDir, "node_modules", "precious.txt")
		if err := os.MkdirAll(filepath.Dir(victimFile), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(victimFile, []byte("keep-me\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		dstAncestorAttack := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dstAncestorAttack, "apps"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victimDir, filepath.Join(dstAncestorAttack, "apps", "web")); err != nil {
			t.Fatal(err)
		}
		if err := applyDepCacheToWorktree(entryDir, manifest, dstAncestorAttack); err == nil {
			t.Fatal("expected applyDepCacheToWorktree to reject ancestor symlink")
		}
		gotVictim, err := os.ReadFile(filepath.Clean(victimFile))
		if err != nil || string(gotVictim) != "keep-me\n" {
			t.Fatalf("victim file damaged by ancestor symlink apply: content=%q err=%v", string(gotVictim), err)
		}

		// Negative 2: leaf symlink under dst must be rejected without wiping victimDir.
		victimLeafDir := t.TempDir()
		victimLeafFile := filepath.Join(victimLeafDir, "precious.txt")
		if err := os.WriteFile(victimLeafFile, []byte("keep-leaf\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		dstLeafAttack := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dstLeafAttack, "apps", "web"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victimLeafDir, filepath.Join(dstLeafAttack, "apps", "web", "node_modules")); err != nil {
			t.Fatal(err)
		}
		if err := applyDepCacheToWorktree(entryDir, manifest, dstLeafAttack); err == nil {
			t.Fatal("expected applyDepCacheToWorktree to reject leaf symlink")
		}
		gotVictimLeaf, err := os.ReadFile(filepath.Clean(victimLeafFile))
		if err != nil || string(gotVictimLeaf) != "keep-leaf\n" {
			t.Fatalf("victim leaf dir damaged by leaf symlink apply: content=%q err=%v", string(gotVictimLeaf), err)
		}
	})
}

func TestTwoLevelWorkspaceAttachAndRmSymlinkContainment(t *testing.T) {
	ctx := t.Context()

	// Build a host workspace with a 2-level child repo (apps/web), an in-workspace
	// symlink (active -> ./apps/web), and an external symlink (ext -> outsideRepo).
	wsRoot := t.TempDir()
	initTestGitRepoAt(t, filepath.Join(wsRoot, "apps", "web"))
	if err := os.Symlink("./apps/web", filepath.Join(wsRoot, "active")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".", filepath.Join(wsRoot, "self")); err != nil {
		t.Fatal(err)
	}

	outsideRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "outside-repo"))
	if err := os.Symlink(outsideRepo, filepath.Join(wsRoot, "ext")); err != nil {
		t.Fatal(err)
	}

	t.Run("validateRelativeRepoPath allows in-workspace symlink and blocks external or self symlinks", func(t *testing.T) {
		got, err := validateRelativeRepoPath(wsRoot, "active")
		if err != nil {
			t.Fatalf("expected in-workspace symlink active to succeed, got: %v", err)
		}
		if got != "active" {
			t.Fatalf("validateRelativeRepoPath(active) = %q, want active", got)
		}
		if _, err := validateRelativeRepoPath(wsRoot, "ext"); err == nil || !strings.Contains(err.Error(), "outside") {
			t.Fatalf("expected external symlink ext to be rejected, got: %v", err)
		}
		if _, err := validateRelativeRepoPath(wsRoot, "self"); err == nil {
			t.Fatal("expected self-pointing symlink to be rejected")
		}
	})

	for _, isoMode := range []string{isolationWorktree, isolationPrivate} {
		t.Run("blocks container-planted symlink on attach and rm in "+isoMode+" mode", func(t *testing.T) {
			stateRoot := filepath.Join(t.TempDir(), "state")
			cfg := testRepositoryConfig(stateRoot)
			target, err := detectWorkspaceTarget(ctx, wsRoot, true)
			if err != nil {
				t.Fatal(err)
			}

			// Create an empty workspace session (attach repos explicitly below).
			session, sessionRoot := materializeTestSessionWorkspace(
				t, cfg, ProjectConfig{}, target,
				sessionCreateOptions{
					Name:              "ws-" + isoMode,
					IsolationOverride: isoMode,
					Repos:             []string{"active"},
				},
				"debian:13-slim",
			)
			defer cleanupSessionArtifacts(ctx, session, sessionRoot)

			// Verify in-workspace symlink repo "active" was materialized cleanly.
			if len(session.AttachedRepos) != 1 || session.AttachedRepos[0].Name != "active" {
				t.Fatalf("expected active repo attached, got %+v", session.AttachedRepos)
			}

			// Attack 1 (attach): container plants session.RepoPath/apps -> victimAttachDir.
			victimAttachDir := t.TempDir()
			appsPath := filepath.Join(session.RepoPath, "apps")
			if err := os.Symlink(victimAttachDir, appsPath); err != nil {
				t.Fatal(err)
			}
			if _, err := attachReposToSession(ctx, &session, []string{"apps/web"}, "", false); err == nil {
				t.Fatal("expected attachReposToSession to reject container-planted ancestor symlink")
			}
			if _, err := os.Lstat(filepath.Join(victimAttachDir, "web")); !os.IsNotExist(err) {
				t.Fatalf("attach wrote into host victim dir via symlink, err=%v", err)
			}
			// Remove planted symlink and test leaf symlink (apps/web -> victimAttachDir).
			if err := os.Remove(appsPath); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(appsPath, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(victimAttachDir, filepath.Join(appsPath, "web")); err != nil {
				t.Fatal(err)
			}
			if _, err := attachReposToSession(ctx, &session, []string{"apps/web"}, "", false); err == nil {
				t.Fatal("expected attachReposToSession to reject container-planted leaf symlink")
			}

			// Remove leaf symlink and attach apps/web legitimately.
			if err := os.Remove(filepath.Join(appsPath, "web")); err != nil {
				t.Fatal(err)
			}
			newly, err := attachReposToSession(ctx, &session, []string{"apps/web"}, "work/apps-web-"+isoMode, false)
			if err != nil {
				t.Fatalf("legitimate 2-level attach failed: %v", err)
			}
			if len(newly) != 1 || newly[0].Name != "apps/web" {
				t.Fatalf("unexpected attached repos: %+v", newly)
			}
			attachedWeb := newly[0]

			// Attack 2 (rm): container replaces session.RepoPath/apps with symlink -> victimRmDir.
			victimRmDir := t.TempDir()
			victimWebDir := filepath.Join(victimRmDir, "web")
			victimPrecious := filepath.Join(victimWebDir, "precious.txt")
			if err := os.MkdirAll(victimWebDir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(victimPrecious, []byte("do-not-delete\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			backupApps := filepath.Join(t.TempDir(), "apps-backup")
			if err := os.Rename(appsPath, backupApps); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(victimRmDir, appsPath); err != nil {
				t.Fatal(err)
			}

			if err := checkSessionSafeToRemoveInDir(ctx, sessionRoot, session); err == nil {
				t.Fatal("expected checkSessionSafeToRemoveInDir to refuse symlink-swapped attached repo")
			}
			if err := removeAttachedRepo(ctx, session, attachedWeb); err == nil {
				t.Fatal("expected removeAttachedRepo to refuse removing through ancestor symlink")
			}
			gotPrecious, err := os.ReadFile(filepath.Clean(victimPrecious))
			if err != nil || string(gotPrecious) != "do-not-delete\n" {
				t.Fatalf("host victim directory was damaged on rm: content=%q err=%v", string(gotPrecious), err)
			}

			// Attack 3 (rm leaf symlink): real apps dir, apps/web -> victimWebDir.
			if err := os.Remove(appsPath); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(appsPath, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(victimWebDir, filepath.Join(appsPath, "web")); err != nil {
				t.Fatal(err)
			}
			if err := removeAttachedRepo(ctx, session, attachedWeb); err == nil {
				t.Fatal("expected removeAttachedRepo to refuse removing leaf symlink")
			}
			gotPrecious, err = os.ReadFile(filepath.Clean(victimPrecious))
			if err != nil || string(gotPrecious) != "do-not-delete\n" {
				t.Fatalf("host victim directory was damaged on leaf-symlink rm: content=%q err=%v", string(gotPrecious), err)
			}

			// Restore real apps dir so deferred cleanup removes worktrees cleanly.
			if err := os.RemoveAll(appsPath); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(backupApps, appsPath); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCoWAndCopyFileNoFollowGuards(t *testing.T) {
	t.Run("cloneTreeCoW rejects symlink source directory", func(t *testing.T) {
		root := t.TempDir()
		realDir := filepath.Join(root, "real")
		if err := os.Mkdir(realDir, 0o750); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(root, "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		if err := cloneTreeCoW(linkDir, filepath.Join(root, "dst")); err == nil {
			t.Fatal("expected cloneTreeCoW to reject symlink source directory")
		}
	})

	t.Run("cloneFileCoW rejects symlink source file", func(t *testing.T) {
		root := t.TempDir()
		realFile := filepath.Join(root, "real.txt")
		if err := os.WriteFile(realFile, []byte("data\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		linkFile := filepath.Join(root, "link.txt")
		if err := os.Symlink(realFile, linkFile); err != nil {
			t.Fatal(err)
		}
		if err := cloneFileCoW(linkFile, filepath.Join(root, "dst.txt"), 0o600); err == nil {
			t.Fatal("expected cloneFileCoW to reject symlink source file")
		}
	})

	t.Run("copyFile never follows destination symlink while allowing host dotfile source symlink", func(t *testing.T) {
		root := t.TempDir()
		srcReal := filepath.Join(root, "dotfile-real.json")
		if err := os.WriteFile(srcReal, []byte(`{"theme":"dark"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		srcLink := filepath.Join(root, "dotfile-link.json")
		if err := os.Symlink(srcReal, srcLink); err != nil {
			t.Fatal(err)
		}

		victimFile := filepath.Join(root, "victim.json")
		if err := os.WriteFile(victimFile, []byte("untouched\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		dstLink := filepath.Join(root, "dst.json")
		if err := os.Symlink(victimFile, dstLink); err != nil {
			t.Fatal(err)
		}

		if err := copyFile(srcLink, dstLink, 0o600); err == nil {
			t.Fatal("expected copyFile to refuse symlink destination")
		}
		gotVictim, err := os.ReadFile(filepath.Clean(victimFile))
		if err != nil || string(gotVictim) != "untouched\n" {
			t.Fatalf("victim file was modified through destination symlink: content=%q err=%v", string(gotVictim), err)
		}
		dstRegular := filepath.Join(root, "dst-regular.json")
		if err := copyFile(srcLink, dstRegular, 0o600); err != nil {
			t.Fatalf("copyFile failed for host dotfile source symlink: %v", err)
		}
		info, err := os.Lstat(dstRegular)
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("expected dst to be a regular file, info=%v err=%v", info, err)
		}
		gotDst, err := os.ReadFile(filepath.Clean(dstRegular))
		if err != nil || string(gotDst) != `{"theme":"dark"}` {
			t.Fatalf("dst content = %q, err=%v", string(gotDst), err)
		}
	})
}
