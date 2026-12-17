package work

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestWritableMountRuleAllProfiles(t *testing.T) {
	tmp := t.TempDir()
	hostHome := filepath.Join(tmp, "host-home")
	stateRoot := filepath.Join(tmp, "state")

	// Populate host $HOME with agent dirs, cloud dirs, and package caches.
	mustWriteFile := func(p string, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	mustWriteFile(filepath.Join(hostHome, ".pi/agent/auth.json"), `{"token":"pi"}`)
	mustWriteFile(filepath.Join(hostHome, ".pi/agent/sessions/host-only.jsonl"), "secret")
	mustWriteFile(filepath.Join(hostHome, ".claude/.credentials.json"), `{"token":"claude"}`)
	mustWriteFile(filepath.Join(hostHome, ".claude.json"), `{"ok":true}`)
	mustWriteFile(filepath.Join(hostHome, ".claude/projects/host-only.jsonl"), "secret")
	mustWriteFile(filepath.Join(hostHome, ".codex/auth.json"), `{"token":"codex"}`)
	mustWriteFile(filepath.Join(hostHome, ".gemini/antigravity-cli/settings.json"), `{"theme":"dark"}`)
	mustWriteFile(filepath.Join(hostHome, ".gemini/oauth_creds.json"), `{"token":"agy"}`)
	mustWriteFile(filepath.Join(hostHome, ".config/gh/hosts.yml"), "github.com:\n")
	mustWriteFile(filepath.Join(hostHome, ".azure/accessTokens.json"), "azure")
	mustWriteFile(filepath.Join(hostHome, ".wrangler/config/default.toml"), "wrangler")
	mustWriteFile(filepath.Join(hostHome, "go/pkg/mod/cache.txt"), "gomod")
	mustWriteFile(filepath.Join(hostHome, ".npm/cache.txt"), "npm")

	// Add a user-owned symlink dotfile (Stow/Nix style) for Pi settings.json.
	stowTarget := filepath.Join(tmp, "stow-settings.json")
	mustWriteFile(stowTarget, `{"stowed":true}`)
	if err := os.Symlink(stowTarget, filepath.Join(hostHome, ".pi/agent/settings.json")); err != nil {
		t.Fatalf("symlink stowed settings: %v", err)
	}

	store, err := openSessionStore(stateRoot)
	if err != nil {
		t.Fatalf("openSessionStore: %v", err)
	}
	canonStateRoot := store.Root()

	t.Setenv("MY_ALLOWED_TOKEN", "secret-val")

	wsDir := filepath.Join(tmp, "demo-ws")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{
		Container: ContainerConfig{
			Runtime:        runtimeDocker,
			BaseImage:      defaultBuiltImage,
			Shell:          "/bin/bash",
			CanonicalRoot:  "/dev",
			Home:           "/home/work",
			SSH:            true,
			ReadOnlyRoot:   true,
			EnvPassthrough: []string{"MY_ALLOWED_TOKEN"},
		},
		State: StateConfig{Root: stateRoot},
		Workspaces: map[string]WorkspaceConfig{
			"demo": {
				Path:           wsDir,
				EnvPassthrough: []string{"MY_ALLOWED_TOKEN"},
			},
		},
	}

	profiles := []string{profileTrusted, profileRestricted, profileReview}
	for _, prof := range profiles {
		t.Run(prof, func(t *testing.T) {
			sessName := "sess-" + prof
			stageDir, err := store.CreateStage(sessName)
			if err != nil {
				t.Fatalf("CreateStage: %v", err)
			}
			resolvedProf, err := resolveProfile(cfg, prof)
			if err != nil {
				t.Fatalf("resolveProfile: %v", err)
			}
			var envPass []string
			if resolvedProf.EnvPassthrough != nil {
				envPass = resolvedProf.EnvPassthrough
			} else {
				envPass = cfg.Container.EnvPassthrough
			}
			sshOn := cfg.Container.SSH
			if resolvedProf.SSHExplicit {
				sshOn = resolvedProf.SSH
			}
			spec := SessionSpec{
				Name:                 sessName,
				SessionID:            "0123456789abcdef0123456789abcdef",
				ContainerName:        containerNameForSession(canonStateRoot, sessName, "0123456789abcdef0123456789abcdef"),
				Runtime:              runtimeDocker,
				Image:                defaultBuiltImage,
				Shell:                "/bin/bash",
				SourcePath:           wsDir,
				ContainerProjectPath: "/dev/demo",
				ContainerHome:        "/home/work",
				Profile:              prof,
				Offline:              resolvedProf.Network == networkNone,
				SSH:                  sshOn,
				ReadOnlyRoot:         true,
				EnvPassthrough:       envPass,
			}
			sessionDir, err := store.PublishStage(stageDir, spec)
			if err != nil {
				t.Fatalf("PublishStage: %v", err)
			}

			startSpec, err := buildContainerStartSpec(cfg, spec, sessionDir, hostHome)
			if err != nil {
				t.Fatalf("buildContainerStartSpec(%s): %v", prof, err)
			}

			// RULE 1 INVARIANT: EVERY mount must be read-only OR strictly within canonicalStateRoot.
			for _, m := range startSpec.Mounts {
				if !m.ReadOnly && !isPathWithin(m.Source, canonStateRoot) {
					t.Errorf("Rule 1 VIOLATION in profile %s: writable mount %q -> %q outside stateRoot %q",
						prof, m.Source, m.Target, canonStateRoot)
				}
				if strings.Contains(m.Source, filepath.Join(hostHome, ".codex")) ||
					strings.Contains(m.Source, filepath.Join(hostHome, ".gemini")) ||
					strings.Contains(m.Source, filepath.Join(hostHome, ".pi")) ||
					strings.Contains(m.Source, filepath.Join(hostHome, ".claude")) ||
					strings.Contains(m.Source, filepath.Join(hostHome, ".azure")) ||
					strings.Contains(m.Source, filepath.Join(hostHome, ".wrangler")) ||
					strings.Contains(m.Source, filepath.Join(hostHome, "go")) ||
					strings.Contains(m.Source, filepath.Join(hostHome, ".npm")) {
					t.Errorf("unexpected host $HOME mount in profile %s: %+v", prof, m)
				}
			}

			// Verify NO placeholder files were created in host ~/.codex or ~/.gemini/antigravity-cli.
			for _, shouldNotExist := range []string{
				filepath.Join(hostHome, ".codex/hooks.json"),
				filepath.Join(hostHome, ".codex/config.toml"),
				filepath.Join(hostHome, ".gemini/antigravity-cli/statusline.sh"),
			} {
				if _, err := os.Lstat(shouldNotExist); !os.IsNotExist(err) {
					t.Errorf("host $HOME was polluted with %s", shouldNotExist)
				}
			}

			// Verify all 4 agents seeded allowlisted files into <session>/home.
			sessHome := filepath.Join(sessionDir, "home")
			for _, rel := range []string{
				".pi/agent/auth.json",
				".pi/agent/settings.json",
				".claude/.credentials.json",
				".claude.json",
				".codex/auth.json",
				".gemini/antigravity-cli/settings.json",
				".gemini/oauth_creds.json",
			} {
				if _, err := os.Stat(filepath.Join(sessHome, filepath.FromSlash(rel))); err != nil {
					t.Errorf("expected seeded file %s in session home: %v", rel, err)
				}
			}

			// Verify host transcripts were NOT copied.
			if _, err := os.Stat(filepath.Join(sessHome, ".pi/agent/sessions/host-only.jsonl")); !os.IsNotExist(err) {
				t.Errorf("host pi transcripts must not be copied into session home")
			}

			// Verify profile-specific constraints.
			hasEnv := func(kv string) bool { return slices.Contains(startSpec.Env, kv) }
			if !hasEnv("MISE_IGNORED_CONFIG_PATHS=/dev/demo") {
				t.Errorf("expected MISE_IGNORED_CONFIG_PATHS=/dev/demo by default, got env: %v", startSpec.Env)
			}
			if !hasEnv("MISE_TRUSTED_CONFIG_PATHS=/home/work:/mise") {
				t.Errorf("expected MISE_TRUSTED_CONFIG_PATHS=/home/work:/mise by default, got env: %v", startSpec.Env)
			}

			switch prof {
			case profileTrusted:
				if !hasEnv("MY_ALLOWED_TOKEN=secret-val") {
					t.Errorf("trusted should pass configured env_passthrough")
				}
				foundGH := false
				for _, m := range startSpec.Mounts {
					if m.Target == "/home/work/.config/gh" {
						foundGH = true
						if !m.ReadOnly {
							t.Errorf("gh config mount must be read-only")
						}
					}
				}
				if !foundGH {
					t.Errorf("trusted should mount ~/.config/gh read-only")
				}
			case profileRestricted:
				if startSpec.SSH {
					t.Errorf("restricted must disable SSH")
				}
				if hasEnv("MY_ALLOWED_TOKEN=secret-val") {
					t.Errorf("restricted must default env_passthrough to empty")
				}
				foundIsolated := false
				for _, m := range startSpec.Mounts {
					if m.Target == "/cache" && strings.HasSuffix(m.Source, "cache-isolated") && !m.ReadOnly {
						foundIsolated = true
					}
				}
				if !foundIsolated {
					t.Errorf("restricted should use isolated cache under state.root")
				}
			case profileReview:
				if startSpec.SSH {
					t.Errorf("review must disable SSH")
				}
				if startSpec.Network != networkNone {
					t.Errorf("review must set network=none, got %q", startSpec.Network)
				}
				if hasEnv("MY_ALLOWED_TOKEN=secret-val") {
					t.Errorf("review must default env_passthrough to empty")
				}
				for _, m := range startSpec.Mounts {
					if (m.Target == "/dev/demo" || m.Target == "/cache") && !m.ReadOnly {
						t.Errorf("review mount %s must be read-only", m.Target)
					}
				}
			}
		})
	}

	// Verify validateWritableMountRule fails closed on an out-of-root RW mount.
	err = validateWritableMountRule([]mountSpec{
		{Source: filepath.Join(hostHome, ".codex"), Target: "/home/work/.codex", ReadOnly: false},
	}, stateRoot)
	if err == nil || ExitCodeForError(err) != ExitPolicyRefused {
		t.Fatalf("expected ExitPolicyRefused for out-of-root RW mount, got %v", err)
	}
}

func TestBuildContainerStartSpecTrustMiseOptIn(t *testing.T) {
	tmp := t.TempDir()
	stateRoot := filepath.Join(tmp, "state")
	store, err := openSessionStore(stateRoot)
	if err != nil {
		t.Fatalf("openSessionStore: %v", err)
	}
	stageDir, err := store.CreateStage("trusted-mise")
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	spec := SessionSpec{
		Name:                 "trusted-mise",
		SessionID:            "abcdef0123456789abcdef0123456789",
		ContainerName:        containerNameForSession(store.Root(), "trusted-mise", "abcdef0123456789abcdef0123456789"),
		Runtime:              runtimeDocker,
		Image:                defaultBuiltImage,
		Shell:                "/bin/bash",
		ContainerProjectPath: "/dev/demo",
		ContainerHome:        "/home/work",
		Profile:              profileTrusted,
		TrustMise:            true,
	}
	sessionDir, err := store.PublishStage(stageDir, spec)
	if err != nil {
		t.Fatalf("PublishStage: %v", err)
	}
	cfg := &Config{
		Container: ContainerConfig{
			Runtime:       runtimeDocker,
			BaseImage:     defaultBuiltImage,
			Shell:         "/bin/bash",
			CanonicalRoot: "/dev",
			Home:          "/home/work",
		},
		State: StateConfig{Root: stateRoot},
	}
	startSpec, err := buildContainerStartSpec(cfg, spec, sessionDir, "")
	if err != nil {
		t.Fatalf("buildContainerStartSpec: %v", err)
	}
	if !slices.Contains(startSpec.Env, "MISE_TRUSTED_CONFIG_PATHS=/dev/demo:/home/work:/mise") {
		t.Errorf("expected /dev/demo in MISE_TRUSTED_CONFIG_PATHS when TrustMise=true, got %v", startSpec.Env)
	}
	for _, e := range startSpec.Env {
		if strings.HasPrefix(e, "MISE_IGNORED_CONFIG_PATHS=") {
			t.Errorf("did not expect MISE_IGNORED_CONFIG_PATHS when TrustMise=true: %s", e)
		}
	}
}

func TestBuildContainerCacheMountsRejectsSymlinkEscapeAndUsesSharedSubdir(t *testing.T) {
	tmp := t.TempDir()
	stateRoot := filepath.Join(tmp, "state")
	outsideDir := filepath.Join(tmp, "outside-escape")
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := openSessionStore(stateRoot)
	if err != nil {
		t.Fatalf("openSessionStore: %v", err)
	}

	trustedProfile, err := resolveProfile(nil, profileTrusted)
	if err != nil {
		t.Fatalf("resolveProfile: %v", err)
	}

	// Default shared cache must mount <state.root>/cache/shared (not <state.root>/cache).
	mounts, _, err := buildContainerCacheMounts(store.Root(), "", trustedProfile, "", "/home/work")
	if err != nil {
		t.Fatalf("buildContainerCacheMounts: %v", err)
	}
	wantShared := filepath.Join(store.Root(), "cache", "shared")
	if len(mounts) != 1 || mounts[0].Source != wantShared || mounts[0].Target != "/cache" || mounts[0].ReadOnly {
		t.Fatalf("unexpected shared cache mount: %+v (want %s -> /cache rw)", mounts, wantShared)
	}

	// Plant a symlink at cache/shared/go -> outsideDir (simulating hostile container).
	goDir := filepath.Join(wantShared, "go")
	if err := os.RemoveAll(goDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, goDir); err != nil {
		t.Fatal(err)
	}

	if _, _, err := buildContainerCacheMounts(store.Root(), "", trustedProfile, "", "/home/work"); err == nil {
		t.Fatalf("expected buildContainerCacheMounts to fail closed on symlinked cache/shared/go")
	}
	if _, err := os.Lstat(filepath.Join(outsideDir, "build")); !os.IsNotExist(err) {
		t.Fatalf("symlink escape created build directory inside outsideDir!")
	}
	if _, err := os.Lstat(filepath.Join(outsideDir, "pkg")); !os.IsNotExist(err) {
		t.Fatalf("symlink escape created pkg directory inside outsideDir!")
	}
}

func TestSessionHomeLeafSymlinkReplacedWhileParentDirSymlinkFailsClosed(t *testing.T) {
	tmp := t.TempDir()
	hostHome := filepath.Join(tmp, "host-home")
	sessionHome := filepath.Join(tmp, "session-home")
	outsideDir := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(filepath.Join(hostHome, ".pi", "agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostHome, ".pi", "agent", "auth.json"), []byte(`{"token":"fresh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostHome, ".gitconfig"), []byte("[user]\n\tname = Test\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	canaryAuth := filepath.Join(outsideDir, "canary-auth.json")
	canaryGit := filepath.Join(outsideDir, "canary-gitconfig")
	if err := os.WriteFile(canaryAuth, []byte("DO-NOT-TOUCH-AUTH"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(canaryGit, []byte("DO-NOT-TOUCH-GIT"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Container plants leaf symlinks for auth.json and .gitconfig.
	if err := os.MkdirAll(filepath.Join(sessionHome, ".pi", "agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(canaryAuth, filepath.Join(sessionHome, ".pi", "agent", "auth.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(canaryGit, filepath.Join(sessionHome, ".gitconfig")); err != nil {
		t.Fatal(err)
	}

	if _, _, err := prepareSessionHomeAndMounts(ToolsConfig{}, sessionHome, "/home/work", hostHome, []string{"/dev/demo"}); err != nil {
		t.Fatalf("expected leaf symlinks in session home to be atomically replaced, got error: %v", err)
	}

	// Leaf symlinks must now be real regular files with fresh contents.
	for _, check := range []struct {
		p    string
		want string
	}{
		{filepath.Join(sessionHome, ".pi", "agent", "auth.json"), `{"token":"fresh"}`},
		{filepath.Join(sessionHome, ".gitconfig"), "name = Test"},
	} {
		info, err := os.Lstat(check.p)
		if err != nil {
			t.Fatalf("lstat %s: %v", check.p, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			t.Fatalf("expected %s to be replaced with regular file, mode=%v", check.p, info.Mode())
		}
		got, err := os.ReadFile(check.p)
		if err != nil || !strings.Contains(string(got), check.want) {
			t.Fatalf("unexpected content in %s: %q (err=%v)", check.p, string(got), err)
		}
	}

	// Outside canary files must be completely untouched.
	outsideRoot, err := os.OpenRoot(outsideDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outsideRoot.Close() }()
	if b, err := outsideRoot.ReadFile("canary-auth.json"); err != nil || string(b) != "DO-NOT-TOUCH-AUTH" {
		t.Fatalf("canaryAuth was modified: %q (err=%v)", string(b), err)
	}
	if b, err := outsideRoot.ReadFile("canary-gitconfig"); err != nil || string(b) != "DO-NOT-TOUCH-GIT" {
		t.Fatalf("canaryGit was modified: %q (err=%v)", string(b), err)
	}

	// Now plant a PARENT directory symlink at sessionHome/.pi/agent -> outsideDir.
	// Intermediate directory symlinks MUST still fail closed!
	if err := os.RemoveAll(filepath.Join(sessionHome, ".pi", "agent")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(sessionHome, ".pi", "agent")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := prepareSessionHomeAndMounts(ToolsConfig{}, sessionHome, "/home/work", hostHome, []string{"/dev/demo"}); err == nil {
		t.Fatalf("expected parent directory symlink in session home to fail closed")
	}
	if _, err := os.Lstat(filepath.Join(outsideDir, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("parent dir symlink allowed write into outsideDir!")
	}
}

func TestCopyWorkspaceScratchFilesEnvGateAtEveryDepth(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(filepath.Join(src, "config", "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, ".env"), []byte("ROOT_SECRET=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "config", ".env.production"), []byte("PROD_SECRET=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "config", "nested", ".env.local"), []byte("LOCAL_SECRET=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "config", "settings.toml"), []byte("a = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Without copyEnv: skip .env and .env.* at EVERY depth, keep regular scratch files.
	dstNoEnv := filepath.Join(tmp, "dst-no-env")
	if err := copyWorkspaceScratchFiles(src, dstNoEnv, false); err != nil {
		t.Fatalf("copyWorkspaceScratchFiles(false): %v", err)
	}
	for _, mustExist := range []string{"README.md", filepath.Join("config", "settings.toml")} {
		if _, err := os.Stat(filepath.Join(dstNoEnv, mustExist)); err != nil {
			t.Errorf("expected scratch file %s to be copied: %v", mustExist, err)
		}
	}
	for _, mustSkip := range []string{".env", filepath.Join("config", ".env.production"), filepath.Join("config", "nested", ".env.local")} {
		if _, err := os.Lstat(filepath.Join(dstNoEnv, mustSkip)); !os.IsNotExist(err) {
			t.Errorf("expected %s to be skipped without --copy-env", mustSkip)
		}
	}

	// With copyEnv: include .env and .env.* at every depth.
	dstWithEnv := filepath.Join(tmp, "dst-with-env")
	if err := copyWorkspaceScratchFiles(src, dstWithEnv, true); err != nil {
		t.Fatalf("copyWorkspaceScratchFiles(true): %v", err)
	}
	for _, mustExist := range []string{".env", filepath.Join("config", ".env.production"), filepath.Join("config", "nested", ".env.local")} {
		if _, err := os.Stat(filepath.Join(dstWithEnv, mustExist)); err != nil {
			t.Errorf("expected %s to be copied with --copy-env: %v", mustExist, err)
		}
	}
}

func TestCredentialReconcileOverlappingMultiRepoAndCancelledPurge(t *testing.T) {
	tmp := t.TempDir()
	hostHome := filepath.Join(tmp, "host-home")
	sessionHome := filepath.Join(tmp, "session-home")
	if err := os.MkdirAll(filepath.Join(hostHome, ".pi", "agent"), 0o700); err != nil {
		t.Fatal(err)
	}
	authSrc := filepath.Join(hostHome, ".pi", "agent", "auth.json")
	if err := os.WriteFile(authSrc, []byte(`{"token":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := prepareSessionHomeAndMounts(ToolsConfig{}, sessionHome, "/home/work", hostHome, nil); err != nil {
		t.Fatal(err)
	}
	// User file outside allowlist must survive refresh.
	userNote := filepath.Join(sessionHome, ".pi", "agent", "user-notes.txt")
	if err := os.WriteFile(userNote, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Delete host credential and refresh: session copy must disappear while user-notes.txt remains.
	if err := os.Remove(authSrc); err != nil {
		t.Fatal(err)
	}
	if _, _, err := prepareSessionHomeAndMounts(ToolsConfig{}, sessionHome, "/home/work", hostHome, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(sessionHome, ".pi", "agent", "auth.json")); !os.IsNotExist(err) {
		t.Errorf("expected deleted host credential to be pruned on refresh")
	}
	if _, err := os.Stat(userNote); err != nil {
		t.Errorf("expected non-allowlisted user file to survive refresh: %v", err)
	}

	// Overlapping multi-repo paths, empty --repo=, and empty --branch= must fail with ExitUsage.
	fakeHome := filepath.Join(tmp, "fake-home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)
	ws := filepath.Join(tmp, "ws")
	initTestRepo(t, filepath.Join(ws, "outer"))
	initTestRepo(t, filepath.Join(ws, "outer", "inner"))
	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, "[container]\nruntime=\"docker\"\nbase_image=\"work-base:debian13-mise\"\nshell=\"/bin/bash\"\nread_only_root=true\n[state]\nroot=\""+stateRoot+"\"\n")
	rt := newFakeLifecycleRuntime(t)

	if code, _, _ := runTestApp(t, cfgPath, rt, "on", "overlap", ws, "--workspace-root", "--repo", "outer,outer/inner", "-d"); code != ExitUsage {
		t.Fatalf("overlapping multi-repo work on exit = %d, want %d", code, ExitUsage)
	}
	if code, _, _ := runTestApp(t, cfgPath, rt, "on", "empty-sel", ws, "--workspace-root", "--repo=", "-d"); code != ExitUsage {
		t.Fatalf("empty --repo= work on exit = %d, want %d", code, ExitUsage)
	}
	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "ok-sess", filepath.Join(ws, "outer"), "-d"); code != ExitSuccess {
		t.Fatalf("work on ok-sess failed (%d): %s", code, stderr)
	}
	if code, _, _ := runTestApp(t, cfgPath, rt, "fetch", "ok-sess", "--branch="); code != ExitUsage {
		t.Fatalf("empty --branch= work fetch exit = %d, want %d", code, ExitUsage)
	}
	// Session container tmpfs must allow execution (/tmp:rw,exec,nosuid,nodev) for go test ./...
	spec := mustSessionSpec(t, stateRoot, "ok-sess")
	if !slices.Contains(rt.startSpecs[spec.ContainerName].Tmpfs, "/tmp:rw,exec,nosuid,nodev") {
		t.Errorf("expected executable /tmp tmpfs in session container, got %v", rt.startSpecs[spec.ContainerName].Tmpfs)
	}

	// Cancelled PurgeArchivedContext must NOT delete the archive.
	store, err := openSessionStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	archivedSpec, archivedDir, err := store.Archive("ok-sess")
	if err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.PurgeArchivedContext(canceledCtx, archivedSpec.ArchivedID); err == nil {
		t.Fatalf("expected canceled PurgeArchivedContext to return error")
	}
	if _, err := os.Stat(archivedDir); err != nil {
		t.Errorf("canceled purge deleted archive %s: %v", archivedDir, err)
	}
}
