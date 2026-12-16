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
)

type taggedBuildRuntime struct {
	*fakeRuntime
	existingImages map[string]bool
	builtCFByTag   map[string]string
	secretByTag    map[string]bool
}

func newTaggedBuildRuntime() *taggedBuildRuntime {
	return &taggedBuildRuntime{
		fakeRuntime:    newFakeRuntime(),
		existingImages: make(map[string]bool),
		builtCFByTag:   make(map[string]string),
		secretByTag:    make(map[string]bool),
	}
}

func (r *taggedBuildRuntime) ImageExists(_ context.Context, image string) (bool, error) {
	return r.existingImages[image], nil
}

func (r *taggedBuildRuntime) BuildImage(ctx context.Context, opts buildImageOptions, out, errOut io.Writer) error {
	data, err := os.ReadFile(opts.Containerfile)
	if err != nil {
		return err
	}
	r.builtCFByTag[opts.Tag] = string(data)
	r.secretByTag[opts.Tag] = opts.AllowGitHubSecret
	r.existingImages[opts.Tag] = true
	return r.fakeRuntime.BuildImage(ctx, opts, out, errOut)
}

func countGitObjectFiles(t *testing.T, repo string) int {
	t.Helper()
	objectsDir := filepath.Join(repo, ".git", "objects")
	count := 0
	err := filepath.WalkDir(objectsDir, func(_ string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !d.IsDir() {
			count++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", objectsDir, err)
	}
	return count
}

func TestR2IntegrationVerifiedProjectConfigPersistence(t *testing.T) {
	t.Run("case A: work on persists v1 config so restart exec, resume, and fork succeed after v2 re-trust", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)

		repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "proj-a"))
		v1TOML := "[hooks]\non_start = [\"echo start-v1\"]\n"
		commitFileInRepo(t, repo, "work.toml", v1TOML, "add v1 work.toml")

		configPath := filepath.Join(home, "config.toml")
		rt := newFakeRuntime()
		run := func(args ...string) (int, string, string) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
			code := app.execute(append([]string{"--config", configPath}, args...))
			return code, out.String(), errOut.String()
		}

		if code, _, stderr := run("init", "--runtime", "docker"); code != ExitSuccess {
			t.Fatalf("init failed: code=%d stderr=%q", code, stderr)
		}
		if code, _, stderr := run("trust", repo); code != ExitSuccess {
			t.Fatalf("trust v1 failed: code=%d stderr=%q", code, stderr)
		}
		if code, _, stderr := run("on", "a", "--workspace", repo, "--no-deps", "--detach"); code != ExitSuccess {
			t.Fatalf("on a failed: code=%d stderr=%q", code, stderr)
		}

		// Verify project-work.json is persisted in host-private sessionDir (not in workspace).
		code, pathOut, stderr := run("path", "a")
		if code != ExitSuccess {
			t.Fatalf("path a failed: code=%d stderr=%q", code, stderr)
		}
		sessionDir := filepath.Dir(strings.TrimSpace(pathOut))
		if _, err := os.Stat(sessionVerifiedProjectConfigPath(sessionDir)); err != nil {
			t.Fatalf("expected persisted %s after work on: %v", sessionProjectConfigFileName, err)
		}

		// Commit v2 work.toml and re-trust the repository.
		v2TOML := "[hooks]\non_start = [\"echo start-v2\"]\n"
		commitFileInRepo(t, repo, "work.toml", v2TOML, "update work.toml to v2")
		if code, _, stderr := run("trust", repo); code != ExitSuccess {
			t.Fatalf("trust v2 failed: code=%d stderr=%q", code, stderr)
		}

		// Stop and exercise exec, resume, and fork — all must succeed using verified v1 config.
		if code, _, stderr := run("stop", "a"); code != ExitSuccess {
			t.Fatalf("stop a failed: code=%d stderr=%q", code, stderr)
		}
		beforeExec := len(rt.execSpecs)
		if code, _, stderr := run("exec", "a", "--", "echo", "after-v2"); code != ExitSuccess {
			t.Fatalf("exec a after v2 re-trust failed: code=%d stderr=%q", code, stderr)
		}
		execRanV1 := false
		for _, spec := range rt.execSpecs[beforeExec:] {
			if slices.Contains(spec.Command, "echo start-v1") {
				execRanV1 = true
			}
			if slices.Contains(spec.Command, "echo start-v2") {
				t.Fatalf("unexpected v2 hook ran on session a restart: %+v", spec.Command)
			}
		}
		if !execRanV1 {
			t.Fatalf("expected persisted v1 on_start hook to run on exec restart, got %+v", rt.execSpecs[beforeExec:])
		}

		if code, _, stderr := run("stop", "a"); code != ExitSuccess {
			t.Fatalf("second stop a failed: code=%d stderr=%q", code, stderr)
		}
		beforeResume := len(rt.execSpecs)
		if code, _, stderr := run("resume", "a", "--", "echo", "resumed-after-v2"); code != ExitSuccess {
			t.Fatalf("resume a after v2 re-trust failed: code=%d stderr=%q", code, stderr)
		}
		resumeRanV1 := false
		for _, spec := range rt.execSpecs[beforeResume:] {
			if slices.Contains(spec.Command, "echo start-v1") {
				resumeRanV1 = true
			}
		}
		if !resumeRanV1 {
			t.Fatalf("expected persisted v1 on_start hook to run on resume restart, got %+v", rt.execSpecs[beforeResume:])
		}

		beforeFork := len(rt.execSpecs)
		if code, _, stderr := run("fork", "a", "a-fork", "--detach"); code != ExitSuccess {
			t.Fatalf("fork a after v2 re-trust failed: code=%d stderr=%q", code, stderr)
		}
		forkRanV1 := false
		for _, spec := range rt.execSpecs[beforeFork:] {
			if slices.Contains(spec.Command, "echo start-v1") {
				forkRanV1 = true
			}
		}
		if !forkRanV1 {
			t.Fatalf("expected persisted v1 on_start hook to run on fork, got %+v", rt.execSpecs[beforeFork:])
		}
	})

	t.Run("case B: personal untracked work.toml keeps ssh=false and on_start after unrelated host commit", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "home")
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)

		repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "proj-b"))
		personalTOML := "[container]\nssh = false\n\n[hooks]\non_start = [\"echo personal-start\"]\n"
		if err := os.WriteFile(filepath.Join(repo, "work.toml"), []byte(personalTOML), 0o600); err != nil {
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
			t.Fatalf("init failed: code=%d stderr=%q", code, stderr)
		}
		// Enable SSH globally so ssh=false can only come from the session's persisted work.toml.
		homeRoot, err := os.OpenRoot(home)
		if err != nil {
			t.Fatal(err)
		}
		rawCfg, err := homeRoot.ReadFile("config.toml")
		if err != nil {
			_ = homeRoot.Close()
			t.Fatal(err)
		}
		updatedCfg := strings.Replace(string(rawCfg), "ssh = false", "ssh = true", 1)
		if !strings.Contains(updatedCfg, "ssh = true") {
			updatedCfg = strings.Replace(string(rawCfg), "[container]\n", "[container]\nssh = true\n", 1)
		}
		if err := homeRoot.WriteFile("config.toml", []byte(updatedCfg), 0o600); err != nil {
			_ = homeRoot.Close()
			t.Fatal(err)
		}
		if err := homeRoot.Close(); err != nil {
			t.Fatal(err)
		}

		if code, stderr := run("trust", repo); code != ExitSuccess {
			t.Fatalf("trust personal work.toml failed: code=%d stderr=%q", code, stderr)
		}
		if code, stderr := run("on", "b", "--workspace", repo, "--no-deps", "--detach"); code != ExitSuccess {
			t.Fatalf("on b failed: code=%d stderr=%q", code, stderr)
		}
		if len(rt.startedSpecs) != 1 || rt.startedSpecs[0].SSH {
			t.Fatalf("expected initial start with ssh=false, got startedSpecs=%+v", rt.startedSpecs)
		}

		// Move host HEAD with an unrelated commit (leaving work.toml untracked).
		commitFileInRepo(t, repo, "unrelated.txt", "moved head\n", "unrelated host commit")

		if code, stderr := run("stop", "b"); code != ExitSuccess {
			t.Fatalf("stop b failed: code=%d stderr=%q", code, stderr)
		}

		beforeExec := len(rt.execSpecs)
		beforeStarts := len(rt.startedSpecs)
		if code, stderr := run("exec", "b", "--", "echo", "after-move"); code != ExitSuccess {
			t.Fatalf("exec b after unrelated host commit failed: code=%d stderr=%q", code, stderr)
		}
		if len(rt.startedSpecs) != beforeStarts+1 {
			t.Fatalf("expected container restart on exec, startedSpecs=%d want %d", len(rt.startedSpecs), beforeStarts+1)
		}
		if rt.startedSpecs[beforeStarts].SSH {
			t.Fatal("expected restarted container to preserve ssh=false from persisted personal work.toml")
		}
		ranPersonalStart := false
		for _, spec := range rt.execSpecs[beforeExec:] {
			if slices.Contains(spec.Command, "echo personal-start") {
				ranPersonalStart = true
			}
		}
		if !ranPersonalStart {
			t.Fatalf("expected persisted personal on_start hook to run on restart, got %+v", rt.execSpecs[beforeExec:])
		}
	})
}

func TestR2IntegrationCopyIgnoredTrustEnforcementAllBypassPaths(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	workspace := filepath.Join(t.TempDir(), "ws")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatal(err)
	}

	seed := initTestGitRepoAt(t, filepath.Join(workspace, "seed"))
	if _, err := runGit(t.Context(), seed, "branch", "untrusted-pr"); err != nil {
		t.Fatal(err)
	}

	// Path 1: child repo with untrusted copy_ignored on branch "untrusted-pr".
	api := initTestGitRepoAt(t, filepath.Join(workspace, "api"))
	commitFileInRepo(t, api, ".gitignore", "secret.txt\n", "ignore secret")
	if _, err := runGit(t.Context(), api, "checkout", "-b", "untrusted-pr"); err != nil {
		t.Fatal(err)
	}
	commitFileInRepo(t, api, "work.toml", "copy_ignored = [\"secret.txt\"]\n", "untrusted copy_ignored on pr branch")
	if _, err := runGit(t.Context(), api, "checkout", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(api, "secret.txt"), []byte("API_SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Path 2: child repo with untracked work.toml on main setting copy_ignored.
	untrackedChild := initTestGitRepoAt(t, filepath.Join(workspace, "untracked-child"))
	commitFileInRepo(t, untrackedChild, ".gitignore", "secret.txt\nwork.toml\n", "ignore secret and work.toml")
	if err := os.WriteFile(filepath.Join(untrackedChild, "work.toml"), []byte("copy_ignored = [\"secret.txt\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(untrackedChild, "secret.txt"), []byte("UNTRACKED_SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Path 3: child repo where HEAD commits copy_ignored, masked by dirty working tree work.toml without it.
	maskedChild := initTestGitRepoAt(t, filepath.Join(workspace, "masked-child"))
	commitFileInRepo(t, maskedChild, ".gitignore", "secret.txt\n", "ignore secret")
	commitFileInRepo(t, maskedChild, "work.toml", "copy_ignored = [\"secret.txt\"]\n", "commit untrusted copy_ignored")
	if err := os.WriteFile(filepath.Join(maskedChild, "work.toml"), []byte("# dirty without copy_ignored\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(maskedChild, "secret.txt"), []byte("MASKED_SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	configPath := filepath.Join(home, "config.toml")
	rt := newFakeRuntime()
	run := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, stderr := run("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed: code=%d stderr=%q", code, stderr)
	}

	// Path 1a: attach --branch untrusted-pr.
	if code, _, stderr := run("on", "s1", "--workspace", workspace, "--workspace-root", "--repos", "seed", "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("on s1 failed: code=%d stderr=%q", code, stderr)
	}
	code, _, stderr := run("attach", "s1", "api", "--branch", "untrusted-pr", "--no-deps", "--json")
	if code != ExitPolicyRefused || !strings.Contains(stderr, ErrCodeUntrustedConfig) {
		t.Fatalf("path 1a: code=%d stderr=%q, want exit %d / %s", code, stderr, ExitPolicyRefused, ErrCodeUntrustedConfig)
	}
	_, s1Path, _ := run("path", "s1")
	if _, err := os.Stat(filepath.Join(strings.TrimSpace(s1Path), "api")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path 1a leaked files into session workspace: stat err=%v", err)
	}

	// Path 1b: attach inheriting session.Branch = untrusted-pr.
	if code, _, stderr := run("on", "s1-inh", "--workspace", workspace, "--workspace-root", "--repos", "seed", "--branch", "untrusted-pr", "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("on s1-inh failed: code=%d stderr=%q", code, stderr)
	}
	code, _, stderr = run("attach", "s1-inh", "api", "--no-deps", "--json")
	if code != ExitPolicyRefused || !strings.Contains(stderr, ErrCodeUntrustedConfig) {
		t.Fatalf("path 1b: code=%d stderr=%q, want exit %d / %s", code, stderr, ExitPolicyRefused, ErrCodeUntrustedConfig)
	}
	_, s1InhPath, _ := run("path", "s1-inh")
	if _, err := os.Stat(filepath.Join(strings.TrimSpace(s1InhPath), "api")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path 1b leaked files into session workspace: stat err=%v", err)
	}

	// Path 2: work on --workspace-root --branch main with untracked child work.toml.
	code, _, stderr = run("on", "s-br", "--workspace", workspace, "--workspace-root", "--branch", "main", "--repos", "untracked-child", "--no-deps", "--detach", "--json")
	if code != ExitPolicyRefused || !strings.Contains(stderr, ErrCodeUntrustedConfig) {
		t.Fatalf("path 2: code=%d stderr=%q, want exit %d / %s", code, stderr, ExitPolicyRefused, ErrCodeUntrustedConfig)
	}
	if pathCode, _, _ := run("path", "s-br"); pathCode == ExitSuccess {
		t.Fatal("path 2 must not leave session s-br created")
	}

	// Path 3: work on --workspace-root --repos masked-child where HEAD commits copy_ignored and WT work.toml omits it.
	code, _, stderr = run("on", "s2", "--workspace", workspace, "--workspace-root", "--repos", "masked-child", "--no-deps", "--detach", "--json")
	if code != ExitPolicyRefused || !strings.Contains(stderr, ErrCodeUntrustedConfig) {
		t.Fatalf("path 3: code=%d stderr=%q, want exit %d / %s", code, stderr, ExitPolicyRefused, ErrCodeUntrustedConfig)
	}
	if pathCode, _, _ := run("path", "s2"); pathCode == ExitSuccess {
		t.Fatal("path 3 must not leave session s2 created")
	}
}

func TestR2IntegrationPartialClonePlanZeroLazyFetch(t *testing.T) {
	ctx := t.Context()
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	// Create a bare origin supporting partial-clone filters with two commits.
	seed := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "seed"))
	commitFileInRepo(t, seed, "old.txt", "old commit content\n", "first commit")
	commitFileInRepo(t, seed, "new.txt", "second commit content\n", "second commit")

	bare := filepath.Join(t.TempDir(), "origin.git")
	if _, err := runGit(ctx, filepath.Dir(bare), "clone", "--bare", seed, bare); err != nil {
		t.Fatalf("clone bare: %v", err)
	}
	if _, err := runGit(ctx, bare, "config", "uploadpack.allowFilter", "true"); err != nil {
		t.Fatalf("enable uploadpack.allowFilter: %v", err)
	}

	partial := filepath.Join(t.TempDir(), "partial")
	if _, err := runGit(ctx, filepath.Dir(partial), "clone", "--filter=blob:none", "file://"+bare, partial); err != nil {
		t.Fatalf("partial clone: %v", err)
	}

	configPath := filepath.Join(home, "config.toml")
	rt := newFakeRuntime()
	run := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, stderr := run("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed: code=%d stderr=%q", code, stderr)
	}

	beforeObjects := countGitObjectFiles(t, partial)
	code, out, stderr := run("on", "s-partial", "--workspace", partial, "--base", "HEAD~1", "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("on --plan --base HEAD~1 on partial clone failed: code=%d stderr=%q", code, stderr)
	}
	var plan onPlanOutput
	if err := json.Unmarshal([]byte(out), &plan); err != nil {
		t.Fatalf("decode on plan: %v (%q)", err, out)
	}
	afterObjects := countGitObjectFiles(t, partial)
	if afterObjects != beforeObjects {
		t.Fatalf("on --plan triggered lazy fetch on partial clone: objects files before=%d after=%d", beforeObjects, afterObjects)
	}

	// Also verify a partial clone whose HEAD~1 has an unfetched work.toml blob triggers ZERO lazy fetch.
	seedWithTOML := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "seed-toml"))
	commitFileInRepo(t, seedWithTOML, "work.toml", "[hooks]\non_start = [\"echo hi\"]\n", "commit work.toml at HEAD~1")
	commitFileInRepo(t, seedWithTOML, "work.toml", "# modified at HEAD\n", "modify work.toml at HEAD")

	bareWithTOML := filepath.Join(t.TempDir(), "origin-toml.git")
	if _, err := runGit(ctx, filepath.Dir(bareWithTOML), "clone", "--bare", seedWithTOML, bareWithTOML); err != nil {
		t.Fatalf("clone bareWithTOML: %v", err)
	}
	if _, err := runGit(ctx, bareWithTOML, "config", "uploadpack.allowFilter", "true"); err != nil {
		t.Fatalf("enable allowFilter on bareWithTOML: %v", err)
	}
	partialWithTOML := filepath.Join(t.TempDir(), "partial-toml")
	if _, err := runGit(ctx, filepath.Dir(partialWithTOML), "clone", "--filter=blob:none", "file://"+bareWithTOML, partialWithTOML); err != nil {
		t.Fatalf("partial clone with toml: %v", err)
	}

	beforeTOMLObjects := countGitObjectFiles(t, partialWithTOML)
	_, _, _ = run("on", "s-partial-toml", "--workspace", partialWithTOML, "--base", "HEAD~1", "--plan", "--json")
	afterTOMLObjects := countGitObjectFiles(t, partialWithTOML)
	if afterTOMLObjects != beforeTOMLObjects {
		t.Fatalf("on --plan with unfetched HEAD~1:work.toml triggered lazy fetch: objects files before=%d after=%d", beforeTOMLObjects, afterTOMLObjects)
	}

	// Verify attach --plan on a workspace with a partial-clone child repo also triggers ZERO lazy fetch.
	ws := filepath.Join(t.TempDir(), "partial-ws")
	if err := os.Mkdir(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = initTestGitRepoAt(t, filepath.Join(ws, "seed"))
	childPartial := filepath.Join(ws, "child")
	if _, err := runGit(ctx, ws, "clone", "--filter=blob:none", "file://"+bareWithTOML, childPartial); err != nil {
		t.Fatalf("partial clone child: %v", err)
	}
	if _, err := runGit(ctx, childPartial, "branch", "old-branch", "HEAD~1"); err != nil {
		t.Fatalf("create old-branch at HEAD~1: %v", err)
	}
	if code, _, stderr := run("on", "s-ws-partial", "--workspace", ws, "--workspace-root", "--repos", "seed", "--no-deps", "--detach"); code != ExitSuccess {
		t.Fatalf("on s-ws-partial failed: code=%d stderr=%q", code, stderr)
	}
	beforeAttachObjects := countGitObjectFiles(t, childPartial)
	_, _, _ = run("attach", "s-ws-partial", "child", "--branch", "old-branch", "--plan", "--json")
	afterAttachObjects := countGitObjectFiles(t, childPartial)
	if afterAttachObjects != beforeAttachObjects {
		t.Fatalf("attach --plan on partial clone triggered lazy fetch: objects files before=%d after=%d", beforeAttachObjects, afterAttachObjects)
	}
}

func TestR2IntegrationCommitScopedContainerfileOnAndPlan(t *testing.T) {
	ctx := t.Context()
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "cf-app"))
	workTOML := "[container]\ncontainerfile = \"Containerfile\"\n"

	// Branch feat-cf has a branch-only Containerfile (absent from main).
	if _, err := runGit(ctx, repo, "checkout", "-b", "feat-cf"); err != nil {
		t.Fatal(err)
	}
	featCF := "FROM debian:13-slim\nRUN echo feat-cf-branch\n"
	commitFileInRepo(t, repo, "Containerfile", featCF, "add feat-cf Containerfile")
	commitFileInRepo(t, repo, "work.toml", workTOML, "add feat-cf work.toml")

	// Switch back to main where Containerfile does not exist yet.
	if _, err := runGit(ctx, repo, "checkout", "main"); err != nil {
		t.Fatal(err)
	}

	configPath := filepath.Join(home, "config.toml")
	rt := newTaggedBuildRuntime()
	run := func(args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: rt}, nil)
		code := app.execute(append([]string{"--config", configPath}, args...))
		return code, out.String(), errOut.String()
	}

	if code, _, stderr := run("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed: code=%d stderr=%q", code, stderr)
	}
	// Trust repo path via global [trust] paths so all committed branches' work.toml are trusted.
	homeRoot, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	rawCfg, err := homeRoot.ReadFile("config.toml")
	if err != nil {
		_ = homeRoot.Close()
		t.Fatal(err)
	}
	cfgWithTrust := string(rawCfg) + "\n[trust]\npaths = [" + `"` + filepath.ToSlash(repo) + `"` + "]\n"
	if err := homeRoot.WriteFile("config.toml", []byte(cfgWithTrust), 0o600); err != nil {
		_ = homeRoot.Close()
		t.Fatal(err)
	}
	if err := homeRoot.Close(); err != nil {
		t.Fatal(err)
	}

	// 1. --base feat-cf with branch-only Containerfile must succeed in --plan and work on.
	code, planOut, stderr := run("on", "s-feat", "--workspace", repo, "--base", "feat-cf", "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("on --base feat-cf --plan failed: code=%d stderr=%q", code, stderr)
	}
	var featPlan onPlanOutput
	if err := json.Unmarshal([]byte(planOut), &featPlan); err != nil {
		t.Fatalf("decode feat plan: %v (%q)", err, planOut)
	}
	if !featPlan.WillBuildImage || !strings.HasPrefix(featPlan.Image, "work-project:") {
		t.Fatalf("expected feat-cf plan to build derived project image, got %+v", featPlan)
	}

	code, onOut, stderr := run("on", "s-feat", "--workspace", repo, "--base", "feat-cf", "--no-deps", "--detach", "--json")
	if code != ExitSuccess {
		t.Fatalf("on --base feat-cf failed: code=%d stderr=%q", code, stderr)
	}
	var featSession sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &featSession); err != nil {
		t.Fatalf("decode feat session: %v (%q)", err, onOut)
	}
	if featSession.Image != featPlan.Image {
		t.Fatalf("feat session image=%q != plan image=%q", featSession.Image, featPlan.Image)
	}
	if got := rt.builtCFByTag[featSession.Image]; got != featCF {
		t.Fatalf("feat-cf build used wrong Containerfile:\ngot:  %q\nwant: %q", got, featCF)
	}
	if rt.secretByTag[featSession.Image] {
		t.Fatal("commit-scoped Containerfile build must never allow GITHUB_TOKEN secret")
	}

	// 2. Now add distinct Containerfiles on branch target vs main (checked out on main).
	if _, err := runGit(ctx, repo, "checkout", "-b", "target"); err != nil {
		t.Fatal(err)
	}
	targetCF := "FROM debian:13-slim\nRUN echo target-branch-cf\n"
	commitFileInRepo(t, repo, "Containerfile", targetCF, "add target Containerfile")
	commitFileInRepo(t, repo, "work.toml", workTOML, "add target work.toml")

	if _, err := runGit(ctx, repo, "checkout", "main"); err != nil {
		t.Fatal(err)
	}
	mainCF := "FROM debian:12-slim\nRUN echo main-branch-cf\n"
	commitFileInRepo(t, repo, "Containerfile", mainCF, "add main Containerfile")
	commitFileInRepo(t, repo, "work.toml", workTOML, "add main work.toml")

	code, mainOut, stderr := run("on", "s-main", "--workspace", repo, "--no-deps", "--detach", "--json")
	if code != ExitSuccess {
		t.Fatalf("on s-main failed: code=%d stderr=%q", code, stderr)
	}
	var mainSession sessionJSONOutput
	if err := json.Unmarshal([]byte(mainOut), &mainSession); err != nil {
		t.Fatalf("decode main session: %v (%q)", err, mainOut)
	}
	if got := rt.builtCFByTag[mainSession.Image]; got != mainCF {
		t.Fatalf("main build used wrong Containerfile:\ngot:  %q\nwant: %q", got, mainCF)
	}

	code, targetPlanOut, stderr := run("on", "s-target", "--workspace", repo, "--branch", "target", "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("on --branch target --plan failed: code=%d stderr=%q", code, stderr)
	}
	var targetPlan onPlanOutput
	if err := json.Unmarshal([]byte(targetPlanOut), &targetPlan); err != nil {
		t.Fatalf("decode target plan: %v (%q)", err, targetPlanOut)
	}
	if targetPlan.Image == mainSession.Image {
		t.Fatalf("expected distinct derived image tags for target vs main Containerfiles, both=%q", targetPlan.Image)
	}
	if !targetPlan.WillBuildImage {
		t.Fatalf("expected target branch image %q to need build (main image was %q)", targetPlan.Image, mainSession.Image)
	}

	code, targetOut, stderr := run("on", "s-target", "--workspace", repo, "--branch", "target", "--no-deps", "--detach", "--json")
	if code != ExitSuccess {
		t.Fatalf("on --branch target failed: code=%d stderr=%q", code, stderr)
	}
	var targetSession sessionJSONOutput
	if err := json.Unmarshal([]byte(targetOut), &targetSession); err != nil {
		t.Fatalf("decode target session: %v (%q)", err, targetOut)
	}
	if targetSession.Image != targetPlan.Image {
		t.Fatalf("target session image=%q != plan image=%q", targetSession.Image, targetPlan.Image)
	}
	if targetSession.Image == mainSession.Image || targetSession.Image == featSession.Image {
		t.Fatalf("expected distinct tags across feat/main/target, got feat=%q main=%q target=%q", featSession.Image, mainSession.Image, targetSession.Image)
	}
	if got := rt.builtCFByTag[targetSession.Image]; got != targetCF {
		t.Fatalf("target build used wrong Containerfile (host main leak?):\ngot:  %q\nwant: %q", got, targetCF)
	}
}
