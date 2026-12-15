package work

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestV052CodexAndAgyIsolationByProfile(t *testing.T) {
	ctx := context.Background()
	hostHome := t.TempDir()
	externalSecret := filepath.Join(t.TempDir(), "external-secret.txt")
	if err := os.WriteFile(externalSecret, []byte("DO NOT COPY\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	writeHostFile := func(rel string, body string) {
		t.Helper()
		full := filepath.Join(hostHome, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Codex host files: safe allowlist + disallowed/host-executed entries + symlinked AGENTS.md.
	writeHostFile(filepath.Join(".codex", "auth.json"), `{"token":"codex-ok"}`)
	writeHostFile(filepath.Join(".codex", "config.toml"), "model = \"gpt-6.2-sol\"\n")
	writeHostFile(filepath.Join(".codex", "models_cache.json"), `{"models":[]}`)
	if err := os.Symlink(externalSecret, filepath.Join(hostHome, ".codex", "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	writeHostFile(filepath.Join(".codex", "hooks.json"), `{"hooks":[]}`)
	writeHostFile(filepath.Join(".codex", "auth.json.lock"), "lock")
	writeHostFile(filepath.Join(".codex", "state.sqlite"), "sqlite-db")
	writeHostFile(filepath.Join(".codex", "skills", "s1", "SKILL.md"), "skill")
	writeHostFile(filepath.Join(".codex", "plugins", "p1.json"), "{}")
	writeHostFile(filepath.Join(".codex", "rules", "r1.md"), "rule")
	writeHostFile(filepath.Join(".codex", "automations", "a1.json"), "{}")

	// Agy / Gemini host files: safe allowlist + disallowed/host-executed entries.
	writeHostFile(filepath.Join(".gemini", "oauth_creds.json"), `{"token":"agy-ok"}`)
	writeHostFile(filepath.Join(".gemini", "google_accounts.json"), `{"accounts":[]}`)
	writeHostFile(filepath.Join(".gemini", "settings.json"), `{"theme":"dark"}`)
	writeHostFile(filepath.Join(".gemini", "extra_secret.json"), `{"secret":true}`)
	writeHostFile(filepath.Join(".gemini", "skills", "s1", "SKILL.md"), "gemini-skill")
	writeHostFile(filepath.Join(".gemini", "antigravity-cli", "settings.json"), `{"mode":"safe"}`)
	writeHostFile(filepath.Join(".gemini", "antigravity-cli", "statusline.sh"), "#!/bin/sh\n")
	writeHostFile(filepath.Join(".gemini", "antigravity-cli", "bin", "agy"), "bin")
	writeHostFile(filepath.Join(".gemini", "antigravity-cli", "builtin", "b.md"), "builtin")
	writeHostFile(filepath.Join(".gemini", "antigravity-cli", "updater", "u.json"), "{}")
	writeHostFile(filepath.Join(".gemini", "antigravity-cli", "state.db"), "sqlite")

	repo := initTestGitRepo(t)
	stateRoot := filepath.Join(t.TempDir(), "state")
	roTrue := true
	cfg := testRepositoryConfig(stateRoot)
	cfg.Profiles = map[string]ProfileConfig{
		"team-restricted": {Extends: profileRestricted},
		"custom-ro":       {Extends: profileTrusted, ReadOnlyWorkspace: &roTrue},
	}

	// Verify isolated profiles emit ZERO host mounts for ~/.codex and ~/.gemini*
	// while copying only safe regular auth/config files into sessionHome.
	for _, profName := range []string{profileRestricted, profileReview, "team-restricted", "custom-ro"} {
		t.Run("isolated_"+profName, func(t *testing.T) {
			sessionHome := filepath.Join(t.TempDir(), "session-home")
			if err := os.MkdirAll(sessionHome, 0o700); err != nil {
				t.Fatal(err)
			}
			session := sessionRecord{
				ID:                   "sess-" + profName,
				ProjectKey:           projectKeyForPath(repo),
				SourcePath:           repo,
				Name:                 "iso-" + profName,
				RepoPath:             repo,
				HomePath:             sessionHome,
				ContainerProjectPath: "/dev/repo",
				ContainerHome:        defaultContainerHome,
				ContainerName:        "work-iso-" + profName,
				Runtime:              runtimeDocker,
				WorkspaceMode:        workspaceModeWorktree,
				IsolationMode:        isolationPrivate,
				Profile:              profName,
				Image:                defaultBuiltImage,
				Shell:                "/bin/bash",
			}

			spec, err := buildContainerStartSpec(ctx, cfg, ProjectConfig{}, session, hostHome)
			if err != nil {
				t.Fatalf("buildContainerStartSpec(%s) failed: %v", profName, err)
			}

			for _, m := range spec.Mounts {
				if strings.HasPrefix(m.Target, "/home/work/.codex") || strings.HasPrefix(m.Target, "/home/work/.gemini") {
					t.Fatalf("isolated profile %q must not mount host codex/gemini paths, got %+v", profName, m)
				}
			}

			for _, wantCopied := range []string{
				filepath.Join(".codex", "auth.json"),
				filepath.Join(".codex", "config.toml"),
				filepath.Join(".codex", "models_cache.json"),
				filepath.Join(".gemini", "oauth_creds.json"),
				filepath.Join(".gemini", "google_accounts.json"),
				filepath.Join(".gemini", "settings.json"),
				filepath.Join(".gemini", "antigravity-cli", "settings.json"),
			} {
				if _, err := os.Stat(filepath.Join(sessionHome, wantCopied)); err != nil {
					t.Fatalf("profile %q missing copied file %s: %v", profName, wantCopied, err)
				}
			}

			for _, mustNotCopy := range []string{
				filepath.Join(".codex", "AGENTS.md"), // symlink must be skipped
				filepath.Join(".codex", "hooks.json"),
				filepath.Join(".codex", "auth.json.lock"),
				filepath.Join(".codex", "state.sqlite"),
				filepath.Join(".codex", "skills"),
				filepath.Join(".codex", "plugins"),
				filepath.Join(".codex", "rules"),
				filepath.Join(".codex", "automations"),
				filepath.Join(".gemini", "extra_secret.json"),
				filepath.Join(".gemini", "skills"),
				filepath.Join(".gemini", "antigravity-cli", "statusline.sh"),
				filepath.Join(".gemini", "antigravity-cli", "bin"),
				filepath.Join(".gemini", "antigravity-cli", "builtin"),
				filepath.Join(".gemini", "antigravity-cli", "updater"),
				filepath.Join(".gemini", "antigravity-cli", "state.db"),
			} {
				if _, err := os.Lstat(filepath.Join(sessionHome, mustNotCopy)); !os.IsNotExist(err) {
					t.Fatalf("profile %q must not copy %s into session home (err=%v)", profName, mustNotCopy, err)
				}
			}
		})
	}

	// Verify regular AGENTS.md IS copied in isolated profiles when it is a regular file.
	t.Run("isolated_regular_codex_agents_md", func(t *testing.T) {
		regularHome := t.TempDir()
		if err := os.MkdirAll(filepath.Join(regularHome, ".codex"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(regularHome, ".codex", "AGENTS.md"), []byte("# agents\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sessionHome := t.TempDir()
		mounts, _, err := prepareSessionHomeAndMounts(ToolsConfig{}, sessionHome, defaultContainerHome, "/dev/repo", regularHome, []string{"/dev/repo"}, nil, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range mounts {
			if strings.HasPrefix(m.Target, "/home/work/.codex") {
				t.Fatalf("isolated codex must emit zero host mounts: %+v", m)
			}
		}
		if _, err := os.Stat(filepath.Join(sessionHome, ".codex", "AGENTS.md")); err != nil {
			t.Fatalf("regular AGENTS.md should be copied in isolated profile: %v", err)
		}
	})

	// Verify trusted profile preserves RW mounts + :ro overlays without creating missing host stubs.
	t.Run("trusted_keeps_rw_and_ro_overlays", func(t *testing.T) {
		sessionHome := filepath.Join(t.TempDir(), "session-trusted")
		if err := os.MkdirAll(sessionHome, 0o700); err != nil {
			t.Fatal(err)
		}
		session := sessionRecord{
			ID:                   "sess-trusted",
			ProjectKey:           projectKeyForPath(repo),
			SourcePath:           repo,
			Name:                 "trusted-sess",
			RepoPath:             repo,
			HomePath:             sessionHome,
			ContainerProjectPath: "/dev/repo",
			ContainerHome:        defaultContainerHome,
			ContainerName:        "work-trusted-sess",
			Runtime:              runtimeDocker,
			WorkspaceMode:        workspaceModeWorktree,
			IsolationMode:        isolationPrivate,
			Profile:              profileTrusted,
			Image:                defaultBuiltImage,
			Shell:                "/bin/bash",
		}
		spec, err := buildContainerStartSpec(ctx, cfg, ProjectConfig{}, session, hostHome)
		if err != nil {
			t.Fatalf("buildContainerStartSpec(trusted) failed: %v", err)
		}
		targets := make(map[string]mountSpec, len(spec.Mounts))
		for _, m := range spec.Mounts {
			targets[m.Target] = m
		}
		if m, ok := targets["/home/work/.codex"]; !ok || m.ReadOnly {
			t.Fatalf("trusted profile must keep RW ~/.codex mount, got %+v", spec.Mounts)
		}
		if m, ok := targets["/home/work/.gemini/antigravity-cli"]; !ok || m.ReadOnly {
			t.Fatalf("trusted profile must keep RW ~/.gemini/antigravity-cli mount, got %+v", spec.Mounts)
		}
		for _, roTarget := range []string{
			"/home/work/.codex/config.toml",
			"/home/work/.codex/hooks.json",
			"/home/work/.codex/skills",
			"/home/work/.codex/plugins",
			"/home/work/.codex/rules",
			"/home/work/.codex/automations",
			"/home/work/.gemini/antigravity-cli/settings.json",
			"/home/work/.gemini/antigravity-cli/statusline.sh",
			"/home/work/.gemini/antigravity-cli/bin",
			"/home/work/.gemini/antigravity-cli/builtin",
			"/home/work/.gemini/antigravity-cli/updater",
		} {
			if m, ok := targets[roTarget]; !ok || !m.ReadOnly {
				t.Fatalf("trusted profile missing :ro overlay %q in %+v", roTarget, spec.Mounts)
			}
		}
	})
}

func TestV052GitOverlaysDockerAndAppleParity(t *testing.T) {
	ctx := context.Background()
	repo := initTestGitRepo(t)
	gitDir := filepath.Join(repo, ".git")

	// Populate .git with hooks, config.worktree, worktrees/*/config.worktree,
	// nested modules/**/{config,hooks}, and a symlinked module pointing outside .git.
	writeFile := func(fullPath string, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	hooksDir := filepath.Join(gitDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rootWorktreeCfg := filepath.Join(gitDir, "config.worktree")
	wtAlphaCfg := filepath.Join(gitDir, "worktrees", "wt-alpha", "config.worktree")
	wtBetaCfg := filepath.Join(gitDir, "worktrees", "wt-beta", "config.worktree")
	subAConfig := filepath.Join(gitDir, "modules", "sub-a", "config")
	subAHooks := filepath.Join(gitDir, "modules", "sub-a", "hooks")
	subBConfig := filepath.Join(gitDir, "modules", "nested", "deep", "sub-b", "config")
	subBHooks := filepath.Join(gitDir, "modules", "nested", "deep", "sub-b", "hooks")

	writeFile(rootWorktreeCfg, "[core]\n\tbare = false\n")
	writeFile(wtAlphaCfg, "[core]\n\tbare = false\n")
	writeFile(wtBetaCfg, "[core]\n\tbare = false\n")
	writeFile(filepath.Join(gitDir, "modules", "sub-a", "HEAD"), "ref: refs/heads/main\n")
	writeFile(subAConfig, "[core]\n\tbare = false\n")
	if err := os.MkdirAll(subAHooks, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(filepath.Join(gitDir, "modules", "sub-a", "objects", "aa", "bb"), "obj")
	writeFile(filepath.Join(gitDir, "modules", "nested", "deep", "sub-b", "HEAD"), "ref: refs/heads/main\n")
	writeFile(subBConfig, "[core]\n\tbare = false\n")
	if err := os.MkdirAll(subBHooks, 0o700); err != nil {
		t.Fatal(err)
	}

	outsideDir := t.TempDir()
	writeFile(filepath.Join(outsideDir, "config"), "[core]\n")
	if err := os.MkdirAll(filepath.Join(outsideDir, "hooks"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(gitDir, "modules", "evil-symlink")); err != nil {
		t.Fatal(err)
	}

	wantROOverlays := []string{
		hooksDir,
		filepath.Join(gitDir, "config"),
		rootWorktreeCfg,
		wtAlphaCfg,
		wtBetaCfg,
		subAConfig,
		subAHooks,
		subBConfig,
		subBHooks,
	}

	for _, rtName := range []string{runtimeDocker, runtimeApple} {
		t.Run(rtName, func(t *testing.T) {
			stateRoot := filepath.Join(t.TempDir(), "state")
			cfg := testRepositoryConfig(stateRoot)
			cfg.Container.Runtime = rtName

			sessionHome := filepath.Join(t.TempDir(), "session-home")
			if err := os.MkdirAll(sessionHome, 0o700); err != nil {
				t.Fatal(err)
			}
			session := sessionRecord{
				ID:                   "sess-git-ro-" + rtName,
				ProjectKey:           projectKeyForPath(repo),
				SourcePath:           repo,
				Name:                 "git-ro-" + rtName,
				RepoPath:             repo,
				HomePath:             sessionHome,
				ContainerProjectPath: "/dev/repo",
				ContainerHome:        defaultContainerHome,
				ContainerName:        "work-git-ro-" + rtName,
				Runtime:              rtName,
				WorkspaceMode:        workspaceModeWorktree,
				IsolationMode:        isolationWorktree,
				Profile:              profileTrusted,
				AttachedRepos: []attachedRepo{
					{Name: "repo", SourcePath: repo, WorktreePath: repo, GitDir: gitDir},
				},
				Image: defaultBuiltImage,
				Shell: "/bin/bash",
			}

			spec, err := buildContainerStartSpec(ctx, cfg, ProjectConfig{}, session, t.TempDir())
			if err != nil {
				t.Fatalf("buildContainerStartSpec(%s) failed: %v", rtName, err)
			}

			targets := make(map[string]mountSpec, len(spec.Mounts))
			for _, m := range spec.Mounts {
				targets[m.Target] = m
				if strings.Contains(m.Source, outsideDir) || strings.Contains(m.Target, "evil-symlink") {
					t.Fatalf("%s followed symlink outside .git/modules: %+v", rtName, m)
				}
			}

			for _, wantPath := range wantROOverlays {
				m, ok := targets[wantPath]
				if !ok || !m.ReadOnly || m.Source != wantPath {
					t.Fatalf("%s missing :ro overlay for %s in %+v", rtName, wantPath, spec.Mounts)
				}
			}

			if rtName == runtimeApple {
				args := appleRunArgs(spec)
				for _, wantPath := range wantROOverlays {
					wantArg := wantPath + ":" + wantPath + ":ro"
					if !slices.Contains(args, wantArg) {
						t.Fatalf("appleRunArgs missing :ro bind %q in %v", wantArg, args)
					}
				}
			}
		})
	}
}

func TestV052RestrictedDefaultsToPrivateIsolation(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	repo := initTestGitRepo(t)
	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}

	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), err
	}

	if _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}

	// 1. Default --profile restricted uses isolation = "private" with zero host .git mounts.
	outPriv, err := runCLI("on", "restr-default", "--workspace", repo, "--profile", "restricted", "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on --profile restricted failed: %v", err)
	}
	var privJSON sessionJSONOutput
	if err := json.Unmarshal([]byte(outPriv), &privJSON); err != nil {
		t.Fatal(err)
	}
	if privJSON.IsolationMode != isolationPrivate {
		t.Fatalf("restricted default isolation_mode = %q, want %q", privJSON.IsolationMode, isolationPrivate)
	}
	hostGitDir := filepath.Join(repo, ".git")
	if len(fakeDocker.startedSpecs) != 1 {
		t.Fatalf("expected 1 started spec, got %d", len(fakeDocker.startedSpecs))
	}
	for _, m := range fakeDocker.startedSpecs[0].Mounts {
		if m.Source == hostGitDir || strings.HasPrefix(m.Source, hostGitDir+string(filepath.Separator)) {
			t.Fatalf("restricted private session must mount zero host .git dirs, got %+v", m)
		}
	}

	// 2. Explicit --isolation worktree still overrides restricted's default.
	outWT, err := runCLI("on", "restr-wt", "--workspace", repo, "--profile", "restricted", "--isolation", "worktree", "--no-deps", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on --profile restricted --isolation worktree failed: %v", err)
	}
	var wtJSON sessionJSONOutput
	if err := json.Unmarshal([]byte(outWT), &wtJSON); err != nil {
		t.Fatal(err)
	}
	if wtJSON.IsolationMode != isolationWorktree {
		t.Fatalf("explicit --isolation worktree override = %q, want %q", wtJSON.IsolationMode, isolationWorktree)
	}
}

func TestV052HostCacheMountsByProfile(t *testing.T) {
	hostHome := t.TempDir()
	for _, sub := range []string{
		filepath.Join(".cache", "mise"),
		filepath.Join(".local", "share", "pnpm", "store"),
		filepath.Join(".cache", "uv"),
		".npm",
		filepath.Join("go", "pkg", "mod"),
	} {
		if err := os.MkdirAll(filepath.Join(hostHome, sub), 0o750); err != nil {
			t.Fatal(err)
		}
	}

	reviewProf, _ := builtinProfileBase(profileReview)
	restrictedProf, _ := builtinProfileBase(profileRestricted)
	trustedProf, _ := builtinProfileBase(profileTrusted)

	t.Run("review_without_cache_root_mounts_host_caches_ro_with_session_gocache", func(t *testing.T) {
		stateRoot := filepath.Join(t.TempDir(), "state")
		sessionHome := filepath.Join(t.TempDir(), "session-home")
		if err := os.MkdirAll(sessionHome, 0o700); err != nil {
			t.Fatal(err)
		}
		mounts, env := discoverHostCacheMounts(cacheMountOptions{
			HostHome:      hostHome,
			StateRoot:     stateRoot,
			GOOS:          "linux",
			Profile:       reviewProf,
			SessionHome:   sessionHome,
			ContainerHome: "/home/custom",
		})

		if len(mounts) != 5 {
			t.Fatalf("expected 5 read-only host download cache mounts, got %+v", mounts)
		}
		for _, m := range mounts {
			if !m.ReadOnly {
				t.Fatalf("review cache mount must be read-only: %+v", m)
			}
			if strings.HasPrefix(m.Source, stateRoot) {
				t.Fatalf("review profile must not mount stateRoot cache: %+v", m)
			}
		}
		if info, err := os.Stat(filepath.Join(sessionHome, ".cache", "go-build")); err != nil || !info.IsDir() {
			t.Fatalf("expected pre-created session go-build dir: err=%v", err)
		}
		for _, wantEnv := range []string{
			"XDG_CACHE_HOME=/home/custom/.cache",
			"GOCACHE=/home/custom/.cache/go-build",
			"UV_LINK_MODE=copy",
			"MISE_CACHE_DIR=/cache/mise",
			"PNPM_STORE_DIR=/cache/pnpm/store",
			"UV_CACHE_DIR=/cache/uv",
			"NPM_CONFIG_CACHE=/cache/npm",
			"GOMODCACHE=/cache/go/pkg/mod",
		} {
			if !slices.Contains(env, wantEnv) {
				t.Fatalf("review cache env missing %q: %v", wantEnv, env)
			}
		}
	})

	t.Run("review_with_explicit_cache_root_mounts_ro_with_session_gocache", func(t *testing.T) {
		cacheRoot := filepath.Join(t.TempDir(), "shared-cache")
		sessionHome := filepath.Join(t.TempDir(), "session-home")
		if err := os.MkdirAll(sessionHome, 0o700); err != nil {
			t.Fatal(err)
		}
		mounts, env := discoverHostCacheMounts(cacheMountOptions{
			HostHome:          hostHome,
			CacheRootOverride: cacheRoot,
			GOOS:              "linux",
			Profile:           reviewProf,
			SessionHome:       sessionHome,
			ContainerHome:     defaultContainerHome,
		})

		if len(mounts) != 1 || mounts[0].Source != cacheRoot || mounts[0].Target != containerCacheMountPoint || !mounts[0].ReadOnly {
			t.Fatalf("review explicit cache_root must be mounted :ro, got %+v", mounts)
		}
		if !slices.Contains(env, "XDG_CACHE_HOME=/home/work/.cache") || !slices.Contains(env, "GOCACHE=/home/work/.cache/go-build") {
			t.Fatalf("review explicit cache_root must keep writable session XDG_CACHE_HOME/GOCACHE: %v", env)
		}
		if slices.Contains(env, "GOCACHE=/cache/go/build") {
			t.Fatalf("review must not point GOCACHE at read-only /cache/go/build: %v", env)
		}
	})

	t.Run("restricted_skips_host_home_caches_and_uses_state_cache", func(t *testing.T) {
		stateRoot := filepath.Join(t.TempDir(), "state")
		mounts, env := discoverHostCacheMounts(cacheMountOptions{
			HostHome:  hostHome,
			StateRoot: stateRoot,
			GOOS:      "linux",
			Profile:   restrictedProf,
		})

		wantStateCache := filepath.Join(stateRoot, "cache-isolated")
		if len(mounts) != 1 || mounts[0] != (mountSpec{Source: wantStateCache, Target: containerCacheMountPoint, ReadOnly: false}) {
			t.Fatalf("restricted must mount only isolated state cache, got %+v", mounts)
		}
		for _, m := range mounts {
			if strings.HasPrefix(m.Source, hostHome) {
				t.Fatalf("restricted must never mount host-home cache dir: %+v", m)
			}
		}
		for _, wantEnv := range []string{
			"XDG_CACHE_HOME=/cache",
			"MISE_CACHE_DIR=/cache/mise",
			"PNPM_STORE_DIR=/cache/pnpm/store",
			"UV_CACHE_DIR=/cache/uv",
			"NPM_CONFIG_CACHE=/cache/npm",
			"GOMODCACHE=/cache/go/pkg/mod",
			"GOCACHE=/cache/go/build",
			"UV_LINK_MODE=copy",
		} {
			if !slices.Contains(env, wantEnv) {
				t.Fatalf("restricted cache env missing %q: %v", wantEnv, env)
			}
		}
	})

	t.Run("trusted_keeps_rw_host_home_caches", func(t *testing.T) {
		stateRoot := filepath.Join(t.TempDir(), "state")
		mounts, env := discoverHostCacheMounts(cacheMountOptions{
			HostHome:  hostHome,
			StateRoot: stateRoot,
			GOOS:      "linux",
			Profile:   trustedProf,
		})
		sawGoModRW := false
		for _, m := range mounts {
			if m.ReadOnly {
				t.Fatalf("trusted profile should keep cache mounts RW: %+v", m)
			}
			if m.Source == filepath.Join(hostHome, "go", "pkg", "mod") && m.Target == "/cache/go/pkg/mod" {
				sawGoModRW = true
			}
		}
		if !sawGoModRW {
			t.Fatalf("trusted profile missing RW host GOMODCACHE mount: %+v", mounts)
		}
		if !slices.Contains(env, "XDG_CACHE_HOME=/cache") || !slices.Contains(env, "GOCACHE=/cache/go/build") {
			t.Fatalf("trusted cache env = %v", env)
		}
	})
}

func TestV052GitConfigDirStrictAllowlist(t *testing.T) {
	hostHome := t.TempDir()
	sessionHome := t.TempDir()
	hostGitDir := filepath.Join(hostHome, ".config", "git")
	if err := os.MkdirAll(hostGitDir, 0o700); err != nil {
		t.Fatal(err)
	}

	allowlisted := map[string]string{
		"config":          "[user]\n\tname = Ada\n\tsigningkey = " + hostHome + "/.ssh/id.pub\n",
		"ignore":          ".DS_Store\n",
		"attributes":      "*.bin binary\n",
		"allowed_signers": "ada@example.invalid ssh-ed25519 AAAA\n",
	}
	for name, body := range allowlisted {
		if err := os.WriteFile(filepath.Join(hostGitDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	disallowed := map[string]string{
		"credentials":     "placeholder-credential-entry\n",
		"credentials.bak": "placeholder-backup-entry\n",
		"token":           "placeholder-token-entry\n",
		"custom.sh":       "#!/bin/sh\n",
	}
	for name, body := range disallowed {
		if err := os.WriteFile(filepath.Join(hostGitDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := prepareGitAndSSHConfig(sessionHome, defaultContainerHome, hostHome, []string{"/dev/repo"}); err != nil {
		t.Fatalf("prepareGitAndSSHConfig failed: %v", err)
	}

	destGitDir := filepath.Join(sessionHome, ".config", "git")
	for name := range allowlisted {
		if _, err := os.Stat(filepath.Join(destGitDir, name)); err != nil {
			t.Fatalf("expected allowlisted ~/.config/git/%s to be copied: %v", name, err)
		}
	}
	sanitizedCfg, err := os.ReadFile(filepath.Clean(filepath.Join(destGitDir, "config")))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sanitizedCfg), hostHome) || !strings.Contains(string(sanitizedCfg), "/home/work/.ssh/id.pub") {
		t.Fatalf("copied ~/.config/git/config was not sanitized:\n%s", string(sanitizedCfg))
	}

	for name := range disallowed {
		if _, err := os.Lstat(filepath.Join(destGitDir, name)); !os.IsNotExist(err) {
			t.Fatalf("disallowed ~/.config/git/%s must NEVER be copied into session home (err=%v)", name, err)
		}
	}

	// Verify symlinks even for allowlisted filenames are skipped.
	symHostHome := t.TempDir()
	symSessionHome := t.TempDir()
	symGitDir := filepath.Join(symHostHome, ".config", "git")
	if err := os.MkdirAll(symGitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secretFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretFile, filepath.Join(symGitDir, "ignore")); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareGitAndSSHConfig(symSessionHome, defaultContainerHome, symHostHome, []string{"/dev/repo"}); err != nil {
		t.Fatalf("prepareGitAndSSHConfig(symlink) failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(symSessionHome, ".config", "git", "ignore")); !os.IsNotExist(err) {
		t.Fatalf("symlinked ~/.config/git/ignore must be skipped (err=%v)", err)
	}
}
