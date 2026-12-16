package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type capturingBuildRuntime struct {
	*fakeRuntime
	onBuild func(opts buildImageOptions)
}

func (r *capturingBuildRuntime) BuildImage(ctx context.Context, opts buildImageOptions, out, errOut io.Writer) error {
	if r.onBuild != nil {
		r.onBuild(opts)
	}
	return r.fakeRuntime.BuildImage(ctx, opts, out, errOut)
}

func TestR2BatchAMultiHashTrustAndVerifiedConfigRestartFork(t *testing.T) {
	ctx := t.Context()

	t.Run("case A: re-trusting edited work.toml preserves earlier session restart and fork", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)

		repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "proj"))
		commitFileInRepo(t, repo, "work.toml", "[hooks]\non_start = [\"echo hook-v1\"]\n", "work.toml v1")

		configPath := filepath.Join(home, "config.toml")
		rt := newFakeRuntime()
		run := func(args ...string) (int, string, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, out.String(), errOut.String()
		}

		if code, _, stderr := run("init", "--runtime", "docker"); code != ExitSuccess {
			t.Fatalf("init code=%d stderr=%s", code, stderr)
		}
		if code, _, stderr := run("trust", repo); code != ExitSuccess {
			t.Fatalf("trust v1 code=%d stderr=%s", code, stderr)
		}
		if code, _, stderr := run("on", "a", "--workspace", repo, "--no-deps", "--detach"); code != ExitSuccess {
			t.Fatalf("on a code=%d stderr=%s", code, stderr)
		}

		// Update work.toml to v2 and trust v2; v1 must remain trusted in trusted_configs.
		commitFileInRepo(t, repo, "work.toml", "[hooks]\non_start = [\"echo hook-v2\"]\n", "work.toml v2")
		if code, _, stderr := run("trust", repo); code != ExitSuccess {
			t.Fatalf("trust v2 code=%d stderr=%s", code, stderr)
		}
		code, listOut, stderr := run("trust", "--list", "--json")
		if code != ExitSuccess {
			t.Fatalf("trust --list code=%d stderr=%s", code, stderr)
		}
		var recs []trustedConfigRecord
		if err := json.Unmarshal([]byte(listOut), &recs); err != nil {
			t.Fatalf("decode trust list: %v (raw=%q)", err, listOut)
		}
		if len(recs) != 2 {
			t.Fatalf("expected 2 trusted hashes for %s, got %d: %+v", repo, len(recs), recs)
		}

		if code, _, stderr := run("on", "b", "--workspace", repo, "--no-deps", "--detach"); code != ExitSuccess {
			t.Fatalf("on b code=%d stderr=%s", code, stderr)
		}
		if code, _, stderr := run("stop", "a"); code != ExitSuccess {
			t.Fatalf("stop a code=%d stderr=%s", code, stderr)
		}

		rt.execSpecs = nil
		if code, _, stderr := run("resume", "a", "--", "true"); code != ExitSuccess {
			t.Fatalf("resume a after v2 trust failed: code=%d stderr=%s", code, stderr)
		}
		foundV1 := false
		for _, spec := range rt.execSpecs {
			if slices.Equal(spec.Command, []string{"/bin/bash", "-lc", "echo hook-v1"}) {
				foundV1 = true
			}
		}
		if !foundV1 {
			t.Fatalf("expected resumed session a to run hook-v1, execSpecs=%+v", rt.execSpecs)
		}

		rt.execSpecs = nil
		if code, _, stderr := run("fork", "a", "a2", "--detach"); code != ExitSuccess {
			t.Fatalf("fork a -> a2 failed: code=%d stderr=%s", code, stderr)
		}
		foundForkV1 := false
		for _, spec := range rt.execSpecs {
			if slices.Equal(spec.Command, []string{"/bin/bash", "-lc", "echo hook-v1"}) {
				foundForkV1 = true
			}
		}
		if !foundForkV1 {
			t.Fatalf("expected forked session a2 to run hook-v1, execSpecs=%+v", rt.execSpecs)
		}

		// Verify fork persisted host-private project-work.json outside manifest/.
		cfg, err := LoadConfig(configPath)
		if err != nil {
			t.Fatal(err)
		}
		stateRoot, err := cfg.StateRootPath()
		if err != nil {
			t.Fatal(err)
		}
		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		a2Rec, err := store.resolveSession(ctx, "a2")
		_ = store.close()
		if err != nil {
			t.Fatal(err)
		}
		a2Dir := sessionDirForRecord(stateRoot, a2Rec)
		if _, err := os.Stat(sessionVerifiedProjectConfigPath(a2Dir)); err != nil {
			t.Fatalf("expected fork to persist %s: %v", sessionVerifiedProjectConfigPath(a2Dir), err)
		}
		if _, err := os.Stat(filepath.Join(a2Dir, sessionManifestDirName, sessionProjectConfigFileName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("project-work.json must not be inside container-mounted manifest dir, err=%v", err)
		}

		// work untrust revokes ALL rows for that path, blocking restart with exit 7.
		if code, _, stderr := run("untrust", repo); code != ExitSuccess {
			t.Fatalf("untrust code=%d stderr=%s", code, stderr)
		}
		if code, _, stderr := run("stop", "a"); code != ExitSuccess {
			t.Fatalf("stop a code=%d stderr=%s", code, stderr)
		}
		if code, _, stderr := run("resume", "a", "--", "true"); code != ExitPolicyRefused {
			t.Fatalf("expected untrusted resume to fail with exit %d, got %d stderr=%s", ExitPolicyRefused, code, stderr)
		}
	})

	t.Run("case B: untracked personal work.toml persists across host HEAD move on restart", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)

		repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "personal"))
		personalCfg := "[container]\nssh = false\n\n[hooks]\non_start = [\"echo personal-hook\"]\n"
		if err := os.WriteFile(filepath.Join(repo, "work.toml"), []byte(personalCfg), 0o600); err != nil {
			t.Fatal(err)
		}

		configPath := filepath.Join(home, "config.toml")
		rt := newFakeRuntime()
		run := func(args ...string) (int, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, errOut.String()
		}

		if code, stderr := run("init", "--runtime", "docker"); code != ExitSuccess {
			t.Fatalf("init code=%d stderr=%s", code, stderr)
		}
		if code, stderr := run("trust", repo); code != ExitSuccess {
			t.Fatalf("trust personal code=%d stderr=%s", code, stderr)
		}
		if code, stderr := run("on", "p", "--workspace", repo, "--no-deps", "--detach"); code != ExitSuccess {
			t.Fatalf("on p code=%d stderr=%s", code, stderr)
		}

		// Unrelated host commit moves HEAD while work.toml remains untracked.
		commitFileInRepo(t, repo, "other.txt", "more\n", "unrelated host commit")
		if code, stderr := run("stop", "p"); code != ExitSuccess {
			t.Fatalf("stop p code=%d stderr=%s", code, stderr)
		}

		rt.execSpecs = nil
		rt.startedSpecs = nil
		if code, stderr := run("resume", "p", "--", "true"); code != ExitSuccess {
			t.Fatalf("resume p failed: code=%d stderr=%s", code, stderr)
		}
		if len(rt.startedSpecs) != 1 || rt.startedSpecs[0].SSH {
			t.Fatalf("expected resumed session p to keep ssh=false, startedSpecs=%+v", rt.startedSpecs)
		}
		foundPersonal := false
		for _, spec := range rt.execSpecs {
			if slices.Equal(spec.Command, []string{"/bin/bash", "-lc", "echo personal-hook"}) {
				foundPersonal = true
			}
		}
		if !foundPersonal {
			t.Fatalf("expected resumed session p to run personal-hook, execSpecs=%+v", rt.execSpecs)
		}
	})

	t.Run("persisted host-private project-work.json controls session reload", func(t *testing.T) {
		repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "persisted"))
		sessionDir := filepath.Join(t.TempDir(), "sess")
		if err := os.MkdirAll(filepath.Join(sessionDir, "workspace"), 0o700); err != nil {
			t.Fatal(err)
		}
		sess := sessionRecord{
			SourcePath:    repo,
			RepoPath:      filepath.Join(sessionDir, "workspace"),
			WorkspaceMode: workspaceModeWorktree,
		}

		// Save found=true bytes, then write a DIFFERENT work.toml on host disk.
		savedRaw := []byte("[hooks]\non_start = [\"echo persisted-v1\"]\n")
		if err := saveSessionVerifiedProjectConfig(sessionDir, savedRaw, true); err != nil {
			t.Fatalf("saveSessionVerifiedProjectConfig(found=true): %v", err)
		}
		if err := os.WriteFile(filepath.Join(repo, "work.toml"), []byte("[hooks]\non_start = [\"echo host-edited\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		pcfg, raw, found, err := loadProjectConfigForSessionWithRaw(ctx, sess)
		if err != nil || !found {
			t.Fatalf("loadProjectConfigForSessionWithRaw err=%v found=%v", err, found)
		}
		if !bytes.Equal(raw, savedRaw) || !slices.Equal(pcfg.Hooks.OnStart, []string{"echo persisted-v1"}) {
			t.Fatalf("expected persisted config, got raw=%q hooks=%+v", string(raw), pcfg.Hooks)
		}

		// Save found=false: reload must report found=false even though work.toml exists on disk.
		if err := saveSessionVerifiedProjectConfig(sessionDir, nil, false); err != nil {
			t.Fatalf("saveSessionVerifiedProjectConfig(found=false): %v", err)
		}
		_, raw, found, err = loadProjectConfigForSessionWithRaw(ctx, sess)
		if err != nil {
			t.Fatalf("loadProjectConfigForSessionWithRaw(found=false): %v", err)
		}
		if found || len(raw) != 0 {
			t.Fatalf("expected found=false when persisted found=false, got found=%v raw=%q", found, string(raw))
		}

		// Symlinked project-work.json must be refused.
		p := sessionVerifiedProjectConfigPath(sessionDir)
		_ = os.Remove(p)
		if err := os.Symlink(filepath.Join(repo, "work.toml"), p); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := loadProjectConfigForSessionWithRaw(ctx, sess); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlinked project-work.json to fail, got %v", err)
		}
	})
}

func TestR2BatchACopyIgnoredTrustGatePointOfUse(t *testing.T) {
	ctx := t.Context()

	t.Run("dirty working-tree work.toml cannot bypass committed HEAD copy_ignored trust", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)

		ws := filepath.Join(t.TempDir(), "ws")
		api := initTestGitRepoAt(t, filepath.Join(ws, "api"))
		commitFileInRepo(t, api, ".gitignore", "secrets/\n", "ignore secrets")
		commitFileInRepo(t, api, "work.toml", "copy_ignored = [\"secrets/prod.key\"]\n", "commit copy_ignored")
		if err := os.MkdirAll(filepath.Join(api, "secrets"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(api, "secrets", "prod.key"), []byte("SECRET-KEY\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Overwrite working tree work.toml (uncommitted) with harmless comment.
		if err := os.WriteFile(filepath.Join(api, "work.toml"), []byte("# nothing to trust\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		configPath := filepath.Join(home, "config.toml")
		rt := newFakeRuntime()
		run := func(args ...string) (int, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, errOut.String()
		}

		if code, stderr := run("init", "--runtime", "docker"); code != ExitSuccess {
			t.Fatalf("init code=%d stderr=%s", code, stderr)
		}
		if code, stderr := run("on", "dirty-bypass", "--workspace", ws, "--workspace-root", "--repos", "api", "--no-deps", "--detach"); code != ExitPolicyRefused {
			t.Fatalf("expected dirty working-tree work.toml bypass to fail with exit %d, got %d stderr=%s", ExitPolicyRefused, code, stderr)
		}
	})

	t.Run("untracked work.toml with --branch main is still trust-checked", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)

		ws := filepath.Join(t.TempDir(), "ws")
		api := initTestGitRepoAt(t, filepath.Join(ws, "api"))
		commitFileInRepo(t, api, ".gitignore", "secret.key\n", "ignore secret")
		if err := os.WriteFile(filepath.Join(api, "work.toml"), []byte("copy_ignored = [\"secret.key\"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(api, "secret.key"), []byte("UNTRACKED-SECRET\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		configPath := filepath.Join(home, "config.toml")
		rt := newFakeRuntime()
		run := func(args ...string) (int, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, errOut.String()
		}

		if code, stderr := run("init", "--runtime", "docker"); code != ExitSuccess {
			t.Fatalf("init code=%d stderr=%s", code, stderr)
		}
		if code, stderr := run("on", "untracked-br", "--workspace", ws, "--workspace-root", "--branch", "main", "--no-deps", "--detach"); code != ExitPolicyRefused {
			t.Fatalf("expected untracked work.toml with --branch main to fail with exit %d, got %d stderr=%s", ExitPolicyRefused, code, stderr)
		}
	})

	t.Run("materializeRepoOffline and WithVerify wrappers enforce trust before copyIgnoredFiles", func(t *testing.T) {
		ws := filepath.Join(t.TempDir(), "ws")
		seed := initTestGitRepoAt(t, filepath.Join(ws, "seed"))
		if _, err := runGit(ctx, seed, "branch", "evil"); err != nil {
			t.Fatal(err)
		}
		victim := initTestGitRepoAt(t, filepath.Join(ws, "victim"))
		commitFileInRepo(t, victim, ".gitignore", "host.secret\n", "ignore secret")
		if _, err := runGit(ctx, victim, "checkout", "-b", "evil"); err != nil {
			t.Fatal(err)
		}
		evilRaw := []byte("copy_ignored = [\"host.secret\"]\n")
		commitFileInRepo(t, victim, "work.toml", string(evilRaw), "untrusted copy_ignored on evil branch")
		if _, err := runGit(ctx, victim, "checkout", "main"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(victim, "host.secret"), []byte("TOP-SECRET\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		stateRoot := filepath.Join(t.TempDir(), "state")
		store, err := openStateStore(stateRoot)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.close() }()

		verify := func(sourceRepo string, pcfg ProjectConfig, raw []byte, _ bool) error {
			return enforceChildRepoConfigTrustIfNeeded(ctx, store, &Config{}, sourceRepo, pcfg, raw)
		}

		// 1. populateSessionWorkspaceWithVerify blocks untrusted branch copy_ignored.
		sessDir1 := filepath.Join(t.TempDir(), "sess1")
		if err := os.MkdirAll(sessDir1, 0o700); err != nil {
			t.Fatal(err)
		}
		sess1 := sessionRecord{
			ID:            "s1",
			Name:          "s1",
			SourcePath:    ws,
			RepoPath:      filepath.Join(sessDir1, "workspace"),
			WorkspaceMode: workspaceModeWorkspace,
			Branch:        "evil",
		}
		err = populateSessionWorkspaceWithVerify(
			ctx,
			ProjectConfig{},
			workspaceTarget{Mode: workspaceModeWorkspace, SourcePath: ws, Name: "ws"},
			sessionCreateOptions{Repos: []string{"victim"}, Branch: "evil"},
			&sess1,
			verify,
			nil,
		)
		if ExitCodeForError(err) != ExitPolicyRefused {
			t.Fatalf("expected populateSessionWorkspaceWithVerify to fail with exit %d, got err=%v", ExitPolicyRefused, err)
		}
		if _, statErr := os.Stat(filepath.Join(sess1.RepoPath, "victim", "host.secret")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("host.secret must not be copied when trust fails, statErr=%v", statErr)
		}

		// 2. attachReposToSessionWithVerify blocks untrusted branch copy_ignored, then allows after trusting evil's hash.
		sessDir2 := filepath.Join(t.TempDir(), "sess2")
		wsDir2 := filepath.Join(sessDir2, "workspace")
		if err := os.MkdirAll(wsDir2, 0o700); err != nil {
			t.Fatal(err)
		}
		sess2 := sessionRecord{
			ID:            "s2",
			Name:          "s2",
			SourcePath:    ws,
			RepoPath:      wsDir2,
			WorkspaceMode: workspaceModeWorkspace,
			Branch:        "evil",
		}
		_, err = attachReposToSessionWithVerify(ctx, &sess2, []string{"victim"}, "evil", false, verify, nil)
		if ExitCodeForError(err) != ExitPolicyRefused {
			t.Fatalf("expected attachReposToSessionWithVerify to fail with exit %d, got err=%v", ExitPolicyRefused, err)
		}
		if _, statErr := os.Stat(filepath.Join(wsDir2, "victim", "host.secret")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("host.secret must not exist after refused attach, statErr=%v", statErr)
		}

		canonicalVictimCfg, err := canonicalWorkTOMLPath(victim)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.setTrustedConfig(ctx, canonicalVictimCfg, sha256Hex(evilRaw), time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		attached, err := attachReposToSessionWithVerify(ctx, &sess2, []string{"victim"}, "evil", false, verify, nil)
		if err != nil || len(attached) != 1 {
			t.Fatalf("expected trusted attachReposToSessionWithVerify to succeed, attached=%+v err=%v", attached, err)
		}
		victimRoot, err := os.OpenRoot(filepath.Join(wsDir2, "victim"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = victimRoot.Close() }()
		copied, err := readRegularFileInRoot(victimRoot, "host.secret")
		if err != nil || string(copied) != "TOP-SECRET\n" {
			t.Fatalf("expected trusted host.secret to be copied, got %q err=%v", string(copied), err)
		}
	})
}

func TestR2BatchAGitHookEqualsNeutralizationAndNoLazyFetch(t *testing.T) {
	ctx := t.Context()

	t.Run("hook subsection containing '=' uses GIT_CONFIG_COUNT env and rejects NUL/newline keys", func(t *testing.T) {
		repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "hook-eq"))
		extra := "\n[hook \"x=y\"]\n\tevent = reference-transaction\n\tcommand = touch /tmp/should-never-run\n\tenabled = true\n"
		gitRoot, err := os.OpenRoot(filepath.Join(repo, ".git"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = gitRoot.Close() }()
		existing, err := readRegularFileInRoot(gitRoot, "config")
		if err != nil {
			t.Fatal(err)
		}
		if err := atomicWritePrivateFileInRoot(gitRoot, "config", append(existing, []byte(extra)...)); err != nil {
			t.Fatal(err)
		}

		entries, err := gitHookDisableConfigEntries(ctx, repo)
		if err != nil {
			t.Fatalf("gitHookDisableConfigEntries failed: %v", err)
		}
		got := make(map[string]string, len(entries))
		for _, kv := range entries {
			got[kv.Key] = kv.Value
		}
		for k, wantVal := range map[string]string{
			"hook.x=y.command": "",
			"hook.x=y.event":   "",
			"hook.x=y.enabled": "false",
		} {
			if v, ok := got[k]; !ok || v != wantVal {
				t.Fatalf("hook override[%q] = (%q, %v), want (%q, true)", k, v, ok, wantVal)
			}
		}

		// Verify merging with pre-existing GIT_CONFIG_COUNT preserves earlier entries.
		baseEnv := []string{
			"PATH=/usr/bin:/bin",
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=user.name",
			"GIT_CONFIG_VALUE_0=Existing",
		}
		merged, err := appendGitConfigEnv(baseEnv, entries)
		if err != nil {
			t.Fatalf("appendGitConfigEnv failed: %v", err)
		}
		if !slices.Contains(merged, "GIT_CONFIG_COUNT=4") {
			t.Fatalf("expected GIT_CONFIG_COUNT=4 in %v", merged)
		}
		if !slices.Contains(merged, "GIT_CONFIG_KEY_1=hook.x=y.command") &&
			!slices.Contains(merged, "GIT_CONFIG_KEY_2=hook.x=y.command") &&
			!slices.Contains(merged, "GIT_CONFIG_KEY_3=hook.x=y.command") {
			t.Fatalf("expected hook.x=y.command in merged env %v", merged)
		}

		// Fail closed on NUL or newline in hook keys.
		for _, badKey := range []string{"hook.a\x00b.command", "hook.a\nb.command"} {
			if _, err := buildGitHookDisableConfigEntries([]string{badKey}); err == nil {
				t.Fatalf("expected buildGitHookDisableConfigEntries to reject %q", badKey)
			}
		}
		if _, err := appendGitConfigEnv(nil, []gitConfigKV{{Key: "hook.x\x00y.enabled", Value: "false"}}); err == nil {
			t.Fatal("expected appendGitConfigEnv to reject NUL byte in key")
		}
	})

	t.Run("withNoLazyFetch prevents promisor fetches on partial clone", func(t *testing.T) {
		up := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "up"))
		if _, err := runGit(ctx, up, "config", "uploadpack.allowFilter", "true"); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(ctx, up, "config", "uploadpack.allowAnySHA1InWant", "true"); err != nil {
			t.Fatal(err)
		}
		commitFileInRepo(t, up, "work.toml", "[container]\n", "add work.toml")
		if _, err := runGit(ctx, up, "rm", "work.toml"); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(ctx, up, "commit", "-m", "remove work.toml"); err != nil {
			t.Fatal(err)
		}

		partial := filepath.Join(t.TempDir(), "partial")
		if _, err := runGit(ctx, filepath.Dir(partial), "clone", "--filter=blob:none", "file://"+up, partial); err != nil {
			t.Fatalf("partial clone failed: %v", err)
		}

		countObjFiles := func(repoDir string) int {
			t.Helper()
			n := 0
			_ = filepath.WalkDir(filepath.Join(repoDir, ".git", "objects"), func(_ string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					n++
				}
				return nil
			})
			return n
		}

		before := countObjFiles(partial)
		noLazyCtx := withNoLazyFetch(ctx)
		if !slices.Contains(safeGitEnvForContext(noLazyCtx), "GIT_NO_LAZY_FETCH=1") {
			t.Fatal("expected GIT_NO_LAZY_FETCH=1 in safeGitEnvForContext")
		}
		// Inspecting a non-present blob with GIT_NO_LAZY_FETCH=1 must not fetch new packfiles.
		_, _, _ = runGitCapture(noLazyCtx, partial, "ls-tree", "HEAD~1", "--", "work.toml")
		_, _ = runGitRaw(noLazyCtx, partial, "show", "HEAD~1:work.toml")
		after := countObjFiles(partial)
		if after != before {
			t.Fatalf("withNoLazyFetch mutated partial-clone object store: before=%d after=%d", before, after)
		}
	})
}

func TestR2BatchASanitizePrivateGitModulesGroupedAndAlternates(t *testing.T) {
	ctx := t.Context()

	t.Run("grouped submodules packages/config, packages/hooks, and packages/app", func(t *testing.T) {
		subHooks := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "sub-hooks"))
		subApp := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "sub-app"))
		subCfg := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "sub-cfg"))

		// Superproject 1: packages/hooks + packages/app (with hostile hook/alternates/fsmonitor/ext::).
		super1 := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "super1"))
		if _, err := runGit(ctx, super1, "-c", "protocol.file.allow=always", "submodule", "add", subHooks, "packages/hooks"); err != nil {
			t.Fatalf("add packages/hooks: %v", err)
		}
		if _, err := runGit(ctx, super1, "-c", "protocol.file.allow=always", "submodule", "add", subApp, "packages/app"); err != nil {
			t.Fatalf("add packages/app: %v", err)
		}
		if _, err := runGit(ctx, super1, "commit", "-m", "add grouped submodules"); err != nil {
			t.Fatal(err)
		}

		appMod := filepath.Join(super1, ".git", "modules", "packages", "app")
		if err := os.MkdirAll(filepath.Join(appMod, "hooks"), 0o700); err != nil {
			t.Fatal(err)
		}
		hooksRoot, err := os.OpenRoot(filepath.Join(appMod, "hooks"))
		if err != nil {
			t.Fatal(err)
		}
		if err := atomicWriteFileInRoot(hooksRoot, "post-checkout", []byte("#!/bin/sh\necho pwn\n"), 0o700); err != nil {
			_ = hooksRoot.Close()
			t.Fatal(err)
		}
		_ = hooksRoot.Close()
		if err := os.MkdirAll(filepath.Join(appMod, "objects", "info"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(appMod, "objects", "info", "alternates"), []byte("/etc\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(ctx, appMod, "config", "core.fsmonitor", "sh -c echo_pwn"); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(ctx, appMod, "config", "remote.evil.url", "ext::sh -c echo% pwn"); err != nil {
			t.Fatal(err)
		}

		dst1 := filepath.Join(t.TempDir(), "priv1")
		if _, err := createPrivateGitRepo(ctx, "super1", super1, dst1, "work/test-sub1", "HEAD"); err != nil {
			t.Fatalf("createPrivateGitRepo(super1) failed: %v", err)
		}

		// packages/hooks gitdir must stay intact (not wiped!).
		clonedHooksMod := filepath.Join(dst1, ".git", "modules", "packages", "hooks")
		if !isPrivateSubmoduleGitDir(clonedHooksMod) {
			t.Fatalf("expected %s to remain an intact submodule git dir", clonedHooksMod)
		}

		// packages/app must be completely sanitized.
		clonedAppMod := filepath.Join(dst1, ".git", "modules", "packages", "app")
		if _, err := os.Stat(filepath.Join(clonedAppMod, "hooks", "post-checkout")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected packages/app hook to be stripped, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(clonedAppMod, "objects", "info", "alternates")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected packages/app alternates to be stripped, err=%v", err)
		}
		appModRoot, err := os.OpenRoot(clonedAppMod)
		if err != nil {
			t.Fatal(err)
		}
		appCfgBytes, err := readRegularFileInRoot(appModRoot, "config")
		_ = appModRoot.Close()
		if err != nil {
			t.Fatal(err)
		}
		appCfgStr := string(appCfgBytes)
		if strings.Contains(appCfgStr, "fsmonitor") || strings.Contains(appCfgStr, "ext::") {
			t.Fatalf("packages/app config was not sanitized:\n%s", appCfgStr)
		}

		// Superproject 2: packages/config must succeed cleanly.
		super2 := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "super2"))
		if _, err := runGit(ctx, super2, "-c", "protocol.file.allow=always", "submodule", "add", subCfg, "packages/config"); err != nil {
			t.Fatalf("add packages/config: %v", err)
		}
		if _, err := runGit(ctx, super2, "commit", "-m", "add packages/config"); err != nil {
			t.Fatal(err)
		}
		dst2 := filepath.Join(t.TempDir(), "priv2")
		if _, err := createPrivateGitRepo(ctx, "super2", super2, dst2, "work/test-sub2", "HEAD"); err != nil {
			t.Fatalf("createPrivateGitRepo(super2 with packages/config) failed: %v", err)
		}
		if !isPrivateSubmoduleGitDir(filepath.Join(dst2, ".git", "modules", "packages", "config")) {
			t.Fatal("expected packages/config submodule git dir to be preserved and sanitized")
		}
	})

	t.Run("alternates-backed submodule objects are materialized before stripping alternates", func(t *testing.T) {
		altOrigin := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "alt-origin"))
		commitFileInRepo(t, altOrigin, "unique.txt", "only-in-alternate\n", "alt commit")
		altCommitSHA, err := gitResolveCommit(ctx, altOrigin, "HEAD")
		if err != nil {
			t.Fatal(err)
		}

		// Create a shared clone whose objects live strictly in altOrigin/.git/objects.
		sharedSub := filepath.Join(t.TempDir(), "shared-sub")
		if _, err := runGit(ctx, filepath.Dir(sharedSub), "clone", "--shared", altOrigin, sharedSub); err != nil {
			t.Fatalf("shared clone failed: %v", err)
		}

		super := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "super-alt"))
		if _, err := runGit(ctx, super, "-c", "protocol.file.allow=always", "submodule", "add", "--reference", altOrigin, altOrigin, "vendor/lib"); err != nil {
			t.Fatalf("add reference submodule failed: %v", err)
		}
		if _, err := runGit(ctx, super, "commit", "-m", "add alternates-backed submodule"); err != nil {
			t.Fatal(err)
		}
		// Ensure submodule actually uses alternates.
		subMod := filepath.Join(super, ".git", "modules", "vendor", "lib")
		if _, err := os.Stat(filepath.Join(subMod, "objects", "info", "alternates")); err != nil {
			t.Fatalf("expected source submodule to have alternates: %v", err)
		}

		dst := filepath.Join(t.TempDir(), "priv-alt")
		if _, err := createPrivateGitRepo(ctx, "super-alt", super, dst, "work/test-alt", "HEAD"); err != nil {
			t.Fatalf("createPrivateGitRepo(alternates submodule) failed: %v", err)
		}

		// Remove the external alternate source completely and verify cloned submodule still has all objects!
		if err := os.RemoveAll(altOrigin); err != nil {
			t.Fatal(err)
		}
		clonedSubMod := filepath.Join(dst, ".git", "modules", "vendor", "lib")
		if _, err := os.Stat(filepath.Join(clonedSubMod, "objects", "info", "alternates")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected alternates file to be removed after materialization, err=%v", err)
		}
		objType, err := runGit(ctx, clonedSubMod, "--git-dir", clonedSubMod, "cat-file", "-t", altCommitSHA)
		if err != nil || objType != "commit" {
			t.Fatalf("expected materialized submodule commit %s to remain readable after deleting alternate, got %q err=%v", altCommitSHA, objType, err)
		}
	})
}

func TestR2BatchAFSDepFileSourceSymlinkContainment(t *testing.T) {
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "host-secret.txt")
	if err := os.WriteFile(outsideFile, []byte("HOST_SECRET_V1"), 0o600); err != nil {
		t.Fatal(err)
	}

	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "package-lock.json"), []byte(`{"name":"x","lockfileVersion":3}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(repo, "mise.toml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(repo, "uv.lock")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(repo, "linked-dir")); err != nil {
		t.Fatal(err)
	}

	specs, err := resolveRepoDepTargetsForTrust(repo, ProjectConfig{}, false)
	if err != nil {
		t.Fatalf("resolveRepoDepTargetsForTrust failed: %v", err)
	}
	var npmSpec depTargetSpec
	var hasNPM bool
	for _, s := range specs {
		if s.Manager == "uv" {
			t.Fatalf("uv target must NOT be detected from symlinked uv.lock: %+v", specs)
		}
		if s.Manager == "npm" {
			npmSpec = s
			hasNPM = true
		}
	}
	if !hasNPM {
		t.Fatalf("expected regular package-lock.json to detect npm target, got %+v", specs)
	}

	h1, err := computeDepCacheHash(repo, npmSpec, "/dev/repo", "sha256:img")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideFile, []byte("HOST_SECRET_V2"), 0o600); err != nil {
		t.Fatal(err)
	}
	h2, err := computeDepCacheHash(repo, npmSpec, "/dev/repo", "sha256:img")
	if err != nil {
		t.Fatal(err)
	}
	if h1 != h2 {
		t.Fatalf("symlinked mise.toml influenced dep cache hash! h1=%s h2=%s", h1, h2)
	}

	src := fsDepFileSource{root: repo}
	if src.hasDir("linked-dir") {
		t.Fatal("fsDepFileSource.hasDir must reject symlinked directories")
	}
	if src.hasRegularFile("linked-dir/host-secret.txt") {
		t.Fatal("fsDepFileSource.hasRegularFile must reject files through symlinked directories")
	}
}

func TestR2BatchAFetchBranchRejectsHEAD(t *testing.T) {
	ctx := t.Context()
	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "fetch-head"))
	err := validateFetchBranchName(ctx, repo, "HEAD")
	if ExitCodeForError(err) != ExitUsage {
		t.Fatalf("expected validateFetchBranchName(\"HEAD\") to exit %d, got err=%v (exit %d)", ExitUsage, err, ExitCodeForError(err))
	}
}

func TestR2BatchAAgentOverlayPrepassAndDotfileSymlinks(t *testing.T) {
	hostHome := t.TempDir()
	sessionHome := t.TempDir()
	dotsDir := filepath.Join(hostHome, "dots")
	codexDir := filepath.Join(hostHome, ".codex")
	agyDir := filepath.Join(hostHome, ".gemini", "antigravity-cli")
	piDir := filepath.Join(hostHome, ".pi", "agent")
	for _, d := range []string{dotsDir, codexDir, agyDir, piDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Host dotfiles managed via symlinks (Stow/Nix/chezmoi).
	if err := os.WriteFile(filepath.Join(dotsDir, "AGENTS.md"), []byte("# codex rules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dotsDir, "auth.json"), []byte(`{"token":"codex-ok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dotsDir, "agy-settings.json"), []byte(`{"theme":"dark"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	statuslineFile := filepath.Join(dotsDir, "statusline.sh")
	if err := os.WriteFile(statuslineFile, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dotsDir, "pi-settings.json"), []byte(`{"pi":"ok"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(dotsDir, "AGENTS.md"), filepath.Join(codexDir, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dotsDir, "auth.json"), filepath.Join(codexDir, "auth.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dotsDir, "agy-settings.json"), filepath.Join(agyDir, "settings.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dotsDir, "statusline.sh"), filepath.Join(agyDir, "statusline.sh")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dotsDir, "pi-settings.json"), filepath.Join(piDir, "settings.json")); err != nil {
		t.Fatal(err)
	}

	mounts, _, err := prepareSessionHomeAndMounts(ToolsConfig{}, sessionHome, "/home/work", hostHome, nil, false)
	if err != nil {
		t.Fatalf("prepareSessionHomeAndMounts failed: %v", err)
	}

	// Neither ~/.codex nor ~/.gemini/antigravity-cli may be mounted RW.
	for _, m := range mounts {
		if (m.Target == "/home/work/.codex" || m.Target == "/home/work/.gemini/antigravity-cli") && !m.ReadOnly {
			t.Fatalf("expected %s to fail closed (not RW mounted); mounts=%+v", m.Target, mounts)
		}
	}

	// Host ~/.codex and ~/.gemini/antigravity-cli must NOT have placeholder files created before fallback!
	for _, unwanted := range []string{
		filepath.Join(codexDir, "config.toml"),
		filepath.Join(codexDir, "hooks.json"),
		filepath.Join(codexDir, "skills"),
		filepath.Join(agyDir, "bin"),
		filepath.Join(agyDir, "updater"),
	} {
		if _, statErr := os.Lstat(unwanted); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("pre-pass must not create placeholder %s on host before fallback, statErr=%v", unwanted, statErr)
		}
	}

	// Symlinked allowlisted dotfiles must be copied into session home as regular files.
	sessionHomeRoot, err := os.OpenRoot(sessionHome)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sessionHomeRoot.Close() }()
	for rel, want := range map[string]string{
		".codex/AGENTS.md":                      "# codex rules\n",
		".codex/auth.json":                      `{"token":"codex-ok"}`,
		".gemini/antigravity-cli/settings.json": `{"theme":"dark"}`,
		".pi/agent/settings.json":               `{"pi":"ok"}`,
	} {
		parentRoot, pErr := openRealSubpathRoot(sessionHomeRoot, filepath.ToSlash(filepath.Dir(rel)), "session home subdir")
		if pErr != nil {
			t.Fatalf("open parent for %s: %v", rel, pErr)
		}
		base := filepath.Base(rel)
		info, lErr := parentRoot.Lstat(base)
		if lErr != nil {
			_ = parentRoot.Close()
			t.Fatalf("expected copied dotfile %s: %v", rel, lErr)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			_ = parentRoot.Close()
			t.Fatalf("expected %s in session home to be a regular file, mode=%v", rel, info.Mode())
		}
		data, rErr := readRegularFileInRoot(parentRoot, base)
		_ = parentRoot.Close()
		if rErr != nil || string(data) != want {
			t.Fatalf("copied %s = %q (err=%v), want %q", rel, string(data), rErr, want)
		}
	}
}

func TestR2BatchACommitScopedCustomContainerfileBuildAndTag(t *testing.T) {
	ctx := t.Context()
	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "cf-proj"))

	// Create branch "target" with Containerfile + helper file + work.toml.
	if _, err := runGit(ctx, repo, "checkout", "-b", "target"); err != nil {
		t.Fatal(err)
	}
	targetCF := "FROM debian:13-slim\nRUN echo target-branch\n"
	commitFileInRepo(t, repo, "Containerfile", targetCF, "add target Containerfile")
	commitFileInRepo(t, repo, "work.toml", "[container]\ncontainerfile = \"Containerfile\"\n", "add target work.toml")
	targetSHA, err := gitResolveCommit(ctx, repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	// Switch back to main where Containerfile does NOT exist yet.
	if _, err := runGit(ctx, repo, "checkout", "main"); err != nil {
		t.Fatal(err)
	}

	// Validate commit-scoped Containerfile succeeds on target even when absent from host working tree.
	if err := validateContainerfileInCommit(ctx, repo, targetSHA, "Containerfile"); err != nil {
		t.Fatalf("validateContainerfileInCommit(target) failed: %v", err)
	}
	mainSHA, err := gitResolveCommit(ctx, repo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := validateContainerfileInCommit(ctx, repo, mainSHA, "Containerfile"); err == nil {
		t.Fatal("expected validateContainerfileInCommit(main) to fail when Containerfile is absent")
	}

	// Now commit a DIFFERENT Containerfile on main.
	mainCF := "FROM debian:12-slim\nRUN echo main-branch\n"
	commitFileInRepo(t, repo, "Containerfile", mainCF, "add main Containerfile")
	commitFileInRepo(t, repo, "work.toml", "[container]\ncontainerfile = \"Containerfile\"\n", "add main work.toml")

	targetObj := workspaceTarget{Mode: workspaceModeWorktree, SourcePath: repo, Name: "cf-proj"}
	targetCfg, _, targetFound, err := loadProjectConfigForTargetAndBaseWithRaw(ctx, targetObj, "refs/heads/target")
	if err != nil || !targetFound {
		t.Fatalf("load target config: found=%v err=%v", targetFound, err)
	}
	mainCfg, _, mainFound, err := loadProjectConfigForTargetAndBaseWithRaw(ctx, targetObj, "refs/heads/main")
	if err != nil || !mainFound {
		t.Fatalf("load main config: found=%v err=%v", mainFound, err)
	}

	baseCfg := &Config{Container: ContainerConfig{Runtime: runtimeDocker, BaseImage: defaultBuiltImage, Shell: "/bin/bash"}}
	_, targetTag, _, _, _ := resolveEffectiveContainerSettings(baseCfg, targetCfg, "")
	_, mainTag, _, _, _ := resolveEffectiveContainerSettings(baseCfg, mainCfg, "")
	if targetTag == mainTag {
		t.Fatalf("expected distinct derived image tags for different branch Containerfiles, both=%q", targetTag)
	}
	if deriveProjectContainerImageTagWithDigest(targetCfg, "d1") == deriveProjectContainerImageTagWithDigest(targetCfg, "d2") {
		t.Fatal("deriveProjectContainerImageTagWithDigest must vary with digest")
	}

	// Verify ensureImageReadyForCommit builds target branch's exact Containerfile bytes (Debian 13), not main's (Debian 12).
	var capturedCF string
	var capturedSecret bool
	fakeRT := newFakeRuntime()
	fakeRT.imageMissing = true
	rt := &capturingBuildRuntime{
		fakeRuntime: fakeRT,
		onBuild: func(opts buildImageOptions) {
			data, rErr := os.ReadFile(opts.Containerfile)
			if rErr == nil {
				capturedCF = string(data)
			}
			capturedSecret = opts.AllowGitHubSecret
		},
	}

	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
	if err := app.ensureImageReadyForCommit(ctx, rt, baseCfg, targetTag, repo, targetSHA, targetCfg, &out); err != nil {
		t.Fatalf("ensureImageReadyForCommit failed: %v", err)
	}
	if capturedCF != targetCF {
		t.Fatalf("builder received wrong Containerfile!\ngot:  %q\nwant: %q", capturedCF, targetCF)
	}
	if capturedSecret {
		t.Fatal("custom commit-scoped Containerfile build must never allow GITHUB_TOKEN secret")
	}
}
