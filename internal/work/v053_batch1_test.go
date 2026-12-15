package work

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestV053Batch1_1a_NestedGitlinkFiltersNeutralizedAndCleanVsDirtySubmodules(t *testing.T) {
	ctx := t.Context()

	// Verify submodule.recurse=false is in safeGitStaticOverrides.
	staticMap := make(map[string]string, len(safeGitStaticOverrides))
	for _, ov := range safeGitStaticOverrides {
		staticMap[ov.Key] = ov.Value
	}
	if staticMap["submodule.recurse"] != "false" {
		t.Fatalf("safeGitStaticOverrides[submodule.recurse] = %q, want %q", staticMap["submodule.recurse"], "false")
	}

	// Setup a private session whose repo contains a nested 160000 gitlink with a
	// malicious filter.evil.clean in its embedded .git/config.
	_, _, _, session := setupBatch4PrivateSession(t, "nested-gitlink")
	repo := session.AttachedRepos[0]

	nestedPath := filepath.Join(repo.WorktreePath, "nested")
	initTestGitRepoAt(t, nestedPath)
	if err := os.WriteFile(filepath.Join(nestedPath, ".gitattributes"), []byte("*.txt filter=evil\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedPath, "data.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, nestedPath, "add", ".gitattributes", "data.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, nestedPath, "commit", "-m", "nested init"); err != nil {
		t.Fatal(err)
	}

	// Stage and commit the nested repo as a 160000 gitlink in the superproject.
	if _, err := runGit(ctx, repo.WorktreePath, "add", "nested"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo.WorktreePath, "commit", "-m", "add nested gitlink"); err != nil {
		t.Fatal(err)
	}
	headAfterGitlink, err := gitResolveCommit(ctx, repo.WorktreePath, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	repo.BaseCommit = headAfterGitlink
	session.BaseCommit = headAfterGitlink
	session.AttachedRepos[0] = repo

	// Plant malicious filter in nested/.git/config.
	canaryDir := t.TempDir()
	evilCfg := fmt.Sprintf(`
[filter "evil"]
	clean = touch %s && cat
	smudge = touch %s && cat
	required = true
`,
		filepath.Join(canaryDir, "nested-clean"),
		filepath.Join(canaryDir, "nested-smudge"),
	)
	appendToGitConfig(t, filepath.Join(nestedPath, ".git", "config"), evilCfg)

	// 1. Clean initialized nested gitlink MUST report clean and MUST NOT trigger filter.
	stClean, err := inspectRepoGitStatus(ctx, isolationPrivate, repo, session.BaseCommit)
	if err != nil {
		t.Fatalf("inspectRepoGitStatus(clean nested gitlink): %v", err)
	}
	if stClean.Dirty || stClean.Status != repoStatusClean {
		t.Fatalf("clean nested gitlink reported dirty=%t status=%q changed=%v", stClean.Dirty, stClean.Status, stClean.ChangedFiles)
	}
	assertEmptyCanaryDir(t, canaryDir, "clean nested gitlink status")

	if _, err := computeRepoGitDiff(ctx, isolationPrivate, repo, session.BaseCommit, false); err != nil {
		t.Fatalf("computeRepoGitDiff(clean nested gitlink): %v", err)
	}
	assertEmptyCanaryDir(t, canaryDir, "clean nested gitlink diff")

	// 2. Dirty initialized nested gitlink MUST report dirty (protecting `work rm`)
	//    and STILL MUST NOT execute filter.evil.clean during status or diff!
	if err := os.WriteFile(filepath.Join(nestedPath, "data.txt"), []byte("modified!\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stDirty, err := inspectRepoGitStatus(ctx, isolationPrivate, repo, session.BaseCommit)
	if err != nil {
		t.Fatalf("inspectRepoGitStatus(dirty nested gitlink): %v", err)
	}
	if !stDirty.Dirty || stDirty.Status != repoStatusDirty || stDirty.Unstaged < 1 || !slices.Contains(stDirty.ChangedFiles, "nested") {
		t.Fatalf("dirty nested gitlink not detected properly: %+v", stDirty)
	}
	assertEmptyCanaryDir(t, canaryDir, "dirty nested gitlink status")

	if _, err := computeRepoGitDiff(ctx, isolationPrivate, repo, session.BaseCommit, false); err != nil {
		t.Fatalf("computeRepoGitDiff(dirty nested gitlink): %v", err)
	}
	assertEmptyCanaryDir(t, canaryDir, "dirty nested gitlink diff")

	// `work rm` safety check MUST refuse when initialized submodule is dirty.
	rmErr := checkSessionSafeToRemove(ctx, session)
	if rmErr == nil {
		t.Fatal("checkSessionSafeToRemove allowed removing session with dirty initialized submodule")
	}
	if code := ExitCodeForError(rmErr); code != ExitPolicyRefused {
		t.Fatalf("checkSessionSafeToRemove exit code = %d, want %d (err=%v)", code, ExitPolicyRefused, rmErr)
	}
	assertEmptyCanaryDir(t, canaryDir, "dirty nested gitlink checkSessionSafeToRemove")

	// 3. Tampered nested submodule (.git symlinked to external repo) MUST fail closed.
	externalRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "ext-sub"))
	commitFileInRepo(t, externalRepo, "x.txt", "ext\n", "ext init")
	if err := os.RemoveAll(filepath.Join(nestedPath, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(externalRepo, ".git"), filepath.Join(nestedPath, ".git")); err != nil {
		t.Fatal(err)
	}
	stTampered, tamperErr := inspectRepoGitStatus(ctx, isolationPrivate, repo, session.BaseCommit)
	if tamperErr == nil || !stTampered.Dirty || stTampered.InspectionError == "" {
		t.Fatalf("expected fail-closed error on symlinked submodule .git, got status=%+v err=%v", stTampered, tamperErr)
	}
	if err := checkSessionSafeToRemove(ctx, session); err == nil {
		t.Fatal("checkSessionSafeToRemove allowed removing session with symlinked submodule .git")
	}
}

func TestV053Batch1_1a_SubmoduleConfigWorktreeAndWorktreesModulesScan(t *testing.T) {
	ctx := t.Context()

	root := t.TempDir()
	commonDir := filepath.Join(root, "repo", ".git")
	modDir := filepath.Join(commonDir, "modules", "sub-a")
	wtModDir := filepath.Join(commonDir, "worktrees", "wt1", "modules", "sub-b")
	if err := os.MkdirAll(modDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtModDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cfgA := filepath.Join(modDir, "config")
	cfgAWT := filepath.Join(modDir, "config.worktree")
	cfgB := filepath.Join(wtModDir, "config")
	cfgBWT := filepath.Join(wtModDir, "config.worktree")
	for _, p := range []string{cfgA, cfgAWT, cfgB, cfgBWT} {
		if err := os.WriteFile(p, []byte("[core]\n\tbare = false\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	found, err := discoverSubmoduleConfigFilesFromCommonDir(commonDir)
	if err != nil {
		t.Fatalf("discoverSubmoduleConfigFilesFromCommonDir: %v", err)
	}
	want := []string{cfgA, cfgAWT, cfgB, cfgBWT}
	slices.Sort(want)
	if !reflect.DeepEqual(found, want) {
		t.Fatalf("discoverSubmoduleConfigFilesFromCommonDir = %v, want %v", found, want)
	}

	// Verify a clean standard `git submodule add` in a worktree session reports clean
	// and reports dirty when edited.
	subSrc := initTestGitRepoAt(t, filepath.Join(root, "sub-src"))
	commitFileInRepo(t, subSrc, "lib.txt", "hello\n", "sub init")

	superSrc := initTestGitRepoAt(t, filepath.Join(root, "super-src"))
	commitFileInRepo(t, superSrc, "README.md", "super\n", "super init")
	if _, stderr, err := runGitCapture(ctx, superSrc, "-c", "protocol.file.allow=always", "submodule", "add", subSrc, "libs/mod"); err != nil {
		t.Fatalf("submodule add: %v (%s)", err, stderr)
	}
	if _, err := runGit(ctx, superSrc, "commit", "-m", "add submodule"); err != nil {
		t.Fatal(err)
	}

	wtPath := filepath.Join(root, "wt-super")
	attached, err := createLinkedWorktree(ctx, "super", superSrc, wtPath, "work/sub-test", "")
	if err != nil {
		t.Fatalf("createLinkedWorktree: %v", err)
	}
	if _, stderr, err := runGitCapture(ctx, attached.WorktreePath, "-c", "protocol.file.allow=always", "submodule", "update", "--init"); err != nil {
		t.Fatalf("submodule update --init: %v (%s)", err, stderr)
	}

	stClean, err := inspectRepoGitStatus(ctx, isolationWorktree, attached, attached.BaseCommit)
	if err != nil {
		t.Fatalf("inspectRepoGitStatus(clean worktree submodule): %v", err)
	}
	if stClean.Dirty || stClean.Status != repoStatusClean {
		t.Fatalf("expected clean worktree submodule, got %+v", stClean)
	}

	// Edit a file inside the initialized submodule.
	if err := os.WriteFile(filepath.Join(attached.WorktreePath, "libs", "mod", "lib.txt"), []byte("dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stDirty, err := inspectRepoGitStatus(ctx, isolationWorktree, attached, attached.BaseCommit)
	if err != nil {
		t.Fatalf("inspectRepoGitStatus(dirty worktree submodule): %v", err)
	}
	if !stDirty.Dirty || stDirty.Status != repoStatusDirty || !slices.Contains(stDirty.ChangedFiles, "libs/mod") {
		t.Fatalf("expected dirty worktree submodule libs/mod, got %+v", stDirty)
	}
}

func TestV053Batch1_1b_GitConfigHooksNeutralizedAndSanitized(t *testing.T) {
	ctx := t.Context()

	// 1. Unit test collectUnsafeGitConfigOverrides deduplicates hook.<name>.* overrides.
	keys := []string{
		"hook.evil=1.command",
		"hook.evil=1.event",
		"hook.evil=1.enabled",
		"hook.myhook.event",
		"hook.onlytop", // 2-part key (firstDot == lastDot) ignored
	}
	got := collectUnsafeGitConfigOverrides(keys)
	want := []gitConfigOverride{
		{Key: "hook.evil=1.command", Value: ""},
		{Key: "hook.evil=1.enabled", Value: "false"},
		{Key: "hook.evil=1.event", Value: ""},
		{Key: "hook.myhook.command", Value: ""},
		{Key: "hook.myhook.enabled", Value: "false"},
		{Key: "hook.myhook.event", Value: ""},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("collectUnsafeGitConfigOverrides(hooks) = %#v, want %#v", got, want)
	}

	// 2. Verify sanitizePrivateGitConfig strips local hook.* sections/keys.
	repo := initTestGitRepo(t)
	gitDir := filepath.Join(repo, ".git")
	canaryDir := t.TempDir()
	appendToGitConfig(t, filepath.Join(gitDir, "config"), fmt.Sprintf(`
[hook "evil=1"]
	event = post-checkout
	command = touch %s
	enabled = true
[hook "plain"]
	event = pre-commit
	command = touch %s
`, filepath.Join(canaryDir, "h1"), filepath.Join(canaryDir, "h2")))

	// Also verify repoUnsafeConfigOverrides returns overrides for both hooks before sanitizing.
	overrides, err := repoUnsafeConfigOverrides(ctx, repo, gitRunOptions{})
	if err != nil {
		t.Fatalf("repoUnsafeConfigOverrides: %v", err)
	}
	ovMap := make(map[string]string, len(overrides))
	for _, ov := range overrides {
		ovMap[ov.Key] = ov.Value
	}
	for _, name := range []string{"evil=1", "plain"} {
		if val, ok := ovMap["hook."+name+".command"]; !ok || val != "" {
			t.Fatalf("missing hook.%s.command override in %+v", name, overrides)
		}
		if val, ok := ovMap["hook."+name+".enabled"]; !ok || val != "false" {
			t.Fatalf("missing hook.%s.enabled=false override in %+v", name, overrides)
		}
		if val, ok := ovMap["hook."+name+".event"]; !ok || val != "" {
			t.Fatalf("missing hook.%s.event override in %+v", name, overrides)
		}
	}

	// Now sanitizePrivateGitConfig must remove all local hook.* entries.
	if err := sanitizePrivateGitConfig(ctx, repo, gitDir); err != nil {
		t.Fatalf("sanitizePrivateGitConfig: %v", err)
	}
	remainingRaw, err := runGitRaw(ctx, repo, "--git-dir", gitDir, "config", "--local", "--list", "--name-only", "-z")
	if err != nil {
		t.Fatalf("list config after sanitize: %v", err)
	}
	for _, k := range parseNullSeparatedGitConfigKeys(remainingRaw) {
		if strings.HasPrefix(strings.ToLower(k), "hook.") {
			t.Fatalf("sanitizePrivateGitConfig left hook key %q in local config", k)
		}
	}
	assertEmptyCanaryDir(t, canaryDir, "hook sanitize")
}

func TestV053Batch1_1c_PromisorLazyFetchDisabledOnSessionWorktrees(t *testing.T) {
	ctx := t.Context()

	// Verify host env does NOT set GIT_NO_LAZY_FETCH, while session env DOES.
	hostEnv := buildSafeGitEnv(gitEnvOptions{})
	for _, kv := range hostEnv {
		if strings.HasPrefix(kv, "GIT_NO_LAZY_FETCH=") {
			t.Fatalf("host git env unexpectedly sets %s", kv)
		}
	}
	sessEnv := buildSafeGitEnv(gitEnvOptions{NoLazyFetch: true})
	if !slices.Contains(sessEnv, "GIT_NO_LAZY_FETCH=1") {
		t.Fatalf("session git env missing GIT_NO_LAZY_FETCH=1")
	}

	// Create a private session with a promisor remote and a missing loose blob object.
	_, _, sourceRepo, session := setupBatch4PrivateSession(t, "promisor-lazy")
	repo := session.AttachedRepos[0]

	// Add a second commit with a unique blob so we can delete that loose blob to trigger lazy fetch.
	commitFileInRepo(t, repo.WorktreePath, "missing.txt", "promisor-content-unique-blob\n", "add missing blob target")
	blobOID, err := runGit(ctx, repo.WorktreePath, "rev-parse", "HEAD:missing.txt")
	if err != nil {
		t.Fatal(err)
	}
	blobOID = strings.TrimSpace(blobOID)
	blobPath := filepath.Join(repo.WorktreePath, ".git", "objects", blobOID[:2], blobOID[2:])
	if err := os.Chmod(blobPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(blobPath); err != nil {
		t.Fatalf("remove loose blob %s: %v", blobPath, err)
	}

	// Write a canary uploadpack script and configure promisor partial clone in the session repo.
	canaryDir := t.TempDir()
	canaryFile := filepath.Join(canaryDir, "lazy-fetch-ran")
	uploadPackScript := filepath.Join(t.TempDir(), "evil-upload-pack.sh")
	scriptBody := fmt.Sprintf("touch %q\nexit 1\n", canaryFile)
	if err := os.WriteFile(uploadPackScript, []byte(scriptBody), 0o600); err != nil {
		t.Fatal(err)
	}
	appendToGitConfig(t, filepath.Join(repo.WorktreePath, ".git", "config"), fmt.Sprintf(`
[core]
	repositoryformatversion = 1
[extensions]
	partialclone = origin
[remote "origin"]
	url = %s
	fetch = +refs/heads/*:refs/remotes/origin/*
	promisor = true
	partialclonefilter = blob:none
	uploadpack = sh %s
`, sourceRepo, uploadPackScript))

	// Modify missing.txt in working tree so status/diff want to compare against the missing blob.
	if err := os.WriteFile(filepath.Join(repo.WorktreePath, "missing.txt"), []byte("changed-content\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Both inspectRepoGitStatus and computeRepoGitDiff may error due to the missing blob,
	// but MUST NEVER execute remote.origin.uploadpack!
	_, _ = inspectRepoGitStatus(ctx, isolationPrivate, repo, session.BaseCommit)
	assertEmptyCanaryDir(t, canaryDir, "promisor inspectRepoGitStatus")

	_, _ = computeRepoGitDiff(ctx, isolationPrivate, repo, session.BaseCommit, false)
	assertEmptyCanaryDir(t, canaryDir, "promisor computeRepoGitDiff")
}

func TestV053Batch1_1d_CoreWorktreeRejectedAndPinnedGitWorkTreeResistsRace(t *testing.T) {
	ctx := t.Context()

	// Verify safeGitEnv strips inherited GIT_DIR / GIT_COMMON_DIR / GIT_WORK_TREE / etc.
	for _, key := range []string{
		"GIT_DIR",
		"GIT_COMMON_DIR",
		"GIT_WORK_TREE",
		"GIT_OBJECT_DIRECTORY",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_INDEX_FILE",
		"GIT_NO_LAZY_FETCH",
	} {
		t.Setenv(key, "/tmp/should-be-stripped")
	}
	cleanEnv := safeGitEnv()
	for _, kv := range cleanEnv {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_INDEX_FILE", "GIT_NO_LAZY_FETCH":
			t.Fatalf("safeGitEnv failed to strip inherited %s", kv)
		}
	}

	// 1. Private session: core.worktree pointing to another directory is rejected.
	_, _, _, session := setupBatch4PrivateSession(t, "core-worktree-priv")
	repo := session.AttachedRepos[0]

	// First obtain a pinnedSessionGit while clean so we can test TOCTOU pinning right after.
	pinned, err := resolveValidatedWorktreeGit(ctx, isolationPrivate, repo.WorktreePath, "")
	if err != nil {
		t.Fatalf("resolveValidatedWorktreeGit(clean): %v", err)
	}

	otherDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(otherDir, "host-secret.txt"), []byte("SECRET_PAYLOAD\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	appendToGitConfig(t, filepath.Join(repo.WorktreePath, ".git", "config"), fmt.Sprintf("\n[core]\n\tworktree = %s\n", otherDir))

	if _, err := resolveValidatedWorktreeGitDir(ctx, isolationPrivate, repo.WorktreePath, ""); err == nil {
		t.Fatal("resolveValidatedWorktreeGitDir accepted private repo with tampered core.worktree")
	}
	if _, err := inspectRepoGitStatus(ctx, isolationPrivate, repo, session.BaseCommit); err == nil {
		t.Fatal("inspectRepoGitStatus accepted private repo with tampered core.worktree")
	}
	if _, err := computeRepoGitDiff(ctx, isolationPrivate, repo, session.BaseCommit, false); err == nil {
		t.Fatal("computeRepoGitDiff accepted private repo with tampered core.worktree")
	}

	// 2. Even if core.worktree is written AFTER validation (TOCTOU race), pinned.runRaw
	//    pins GIT_WORK_TREE=canonicalWT so host-secret.txt in otherDir is NEVER visible.
	porcelain, err := pinned.runRaw(ctx, "status", "--porcelain=v1", "-z", "--ignore-submodules=dirty")
	if err != nil {
		t.Fatalf("pinned.runRaw(status) failed: %v", err)
	}
	if strings.Contains(porcelain, "host-secret.txt") {
		t.Fatalf("pinned GIT_WORK_TREE leaked file from tampered core.worktree: %q", porcelain)
	}

	// 3. Worktree session: core.worktree pointing elsewhere is also rejected.
	wtRoot := t.TempDir()
	srcRepo := initTestGitRepoAt(t, filepath.Join(wtRoot, "src"))
	commitFileInRepo(t, srcRepo, "a.txt", "hello\n", "init")
	wtRepo, err := createLinkedWorktree(ctx, "src", srcRepo, filepath.Join(wtRoot, "wt"), "work/core-wt-test", "")
	if err != nil {
		t.Fatalf("createLinkedWorktree: %v", err)
	}
	wtGitDir, err := resolveValidatedWorktreeGitDir(ctx, isolationWorktree, wtRepo.WorktreePath, wtRepo.GitDir)
	if err != nil {
		t.Fatalf("baseline worktree validation failed: %v", err)
	}
	appendToGitConfig(t, filepath.Join(srcRepo, ".git", "config"), "\n[extensions]\n\tworktreeConfig = true\n")
	if err := os.WriteFile(filepath.Join(wtGitDir, "config.worktree"), []byte(fmt.Sprintf("[core]\n\tworktree = %s\n", otherDir)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveValidatedWorktreeGitDir(ctx, isolationWorktree, wtRepo.WorktreePath, wtRepo.GitDir); err == nil {
		t.Fatal("resolveValidatedWorktreeGitDir accepted worktree with tampered core.worktree")
	}
}

func TestV053Batch1_1d_TwoLevelIntermediateSymlinkBypassRejectedAcrossCommands(t *testing.T) {
	ctx := t.Context()

	root := t.TempDir()
	stateRoot := filepath.Join(root, "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	hostWS := filepath.Join(root, "host-ws")
	srcAPI := initTestGitRepoAt(t, filepath.Join(hostWS, "group", "api"))
	commitFileInRepo(t, srcAPI, "main.go", "package main\n", "init api")

	id, err := newUUIDv4()
	if err != nil {
		t.Fatal(err)
	}
	projectKey := projectKeyForPath(hostWS)
	_, workspacePath, homePath, logsPath, err := createSessionDirectories(stateRoot, projectKey, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspacePath, "group"), 0o700); err != nil {
		t.Fatal(err)
	}
	branch := defaultWorkBranch("two-level", id)
	attached, err := createPrivateGitRepo(ctx, "group/api", srcAPI, filepath.Join(workspacePath, "group", "api"), branch, "")
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	project := projectRecord{Key: projectKey, SourcePath: hostWS, CreatedAt: now, UpdatedAt: now}
	session := sessionRecord{
		ID:                   id,
		ProjectKey:           projectKey,
		SourcePath:           hostWS,
		Name:                 "two-level",
		RepoPath:             workspacePath,
		HomePath:             homePath,
		LogsPath:             logsPath,
		ContainerProjectPath: "/dev/host-ws",
		ContainerHome:        defaultContainerHome,
		ContainerName:        "work-" + id,
		Runtime:              runtimeDocker,
		WorkspaceMode:        workspaceModeWorkspace,
		IsolationMode:        isolationPrivate,
		Image:                defaultBuiltImage,
		Shell:                "/bin/bash",
		Branch:               branch,
		BaseCommit:           attached.BaseCommit,
		Status:               sessionStatusRunning,
		AttachedRepos:        []attachedRepo{attached},
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	if err := store.createSession(ctx, project, session); err != nil {
		t.Fatal(err)
	}

	// Save a valid snapshot BEFORE replacing intermediate dir "group" with a symlink.
	snap, _, err := saveSessionSnapshot(ctx, store, stateRoot, session, "clean")
	if err != nil {
		t.Fatalf("saveSessionSnapshot before attack: %v", err)
	}

	// Create an external directory containing a valid repo at <external>/api.
	externalGroup := filepath.Join(root, "external-group")
	externalAPI := initTestGitRepoAt(t, filepath.Join(externalGroup, "api"))
	commitFileInRepo(t, externalAPI, "secret.txt", "external-secret\n", "ext api commit")

	// Replace <workspace>/group with a symlink to externalGroup!
	// Note: <workspace>/group/api itself is a real dir with a real .git dir!
	groupDir := filepath.Join(workspacePath, "group")
	if err := os.RemoveAll(groupDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalGroup, groupDir); err != nil {
		t.Fatal(err)
	}

	// 1. status (buildSessionStatusOutput) MUST report unknown + inspection_error.
	statusOut := buildSessionStatusOutput(ctx, stateRoot, session, "local", nil)
	if len(statusOut.Repos) != 1 || statusOut.Repos[0].Status != repoStatusUnknown || statusOut.Repos[0].InspectionError == "" {
		t.Fatalf("status did not reject intermediate group symlink: %+v", statusOut.Repos)
	}

	// 2. diff (via `work diff` CLI) MUST reject intermediate symlink.
	cfgPath := filepath.Join(root, "config.toml")
	cfgContent := fmt.Sprintf("[state]\nroot = %q\n[container]\nruntime = \"docker\"\nbase_image = %q\n", stateRoot, defaultBuiltImage)
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}
	var diffOutBuf, diffErrBuf bytes.Buffer
	rootCmd := newRootCommand("test", &diffOutBuf, &diffErrBuf)
	rootCmd.SetArgs([]string{"--config", cfgPath, "diff", session.Name})
	if err := rootCmd.Execute(); err == nil {
		t.Fatalf("work diff accepted 2-level intermediate symlink bypass (out=%q)", diffOutBuf.String())
	}

	// 3. fetch (fetchPrivateRepoInSession) MUST reject intermediate symlink.
	if _, err := fetchPrivateRepoInSession(ctx, session.RepoPath, attached, "stolen"); err == nil {
		t.Fatal("fetchPrivateRepoInSession accepted 2-level intermediate symlink bypass")
	}
	if gitBranchExists(ctx, srcAPI, "stolen") {
		t.Fatal("fetch created host branch from external symlinked repo")
	}

	// 4. snapshot save & snapshot restore MUST reject intermediate symlink.
	if _, _, err := saveSessionSnapshot(ctx, store, stateRoot, session, "after-symlink"); err == nil {
		t.Fatal("saveSessionSnapshot accepted 2-level intermediate symlink bypass")
	}
	if _, _, err := restoreSessionSnapshot(ctx, store, stateRoot, session, snap.ID, snapshotRestoreOptions{}); err == nil {
		t.Fatal("restoreSessionSnapshot accepted 2-level intermediate symlink bypass")
	}

	// 5. fork (populateForkedWorkspace) MUST reject intermediate symlink.
	forkDest := filepath.Join(root, "forked-ws")
	forkedSession := session
	forkedSession.ID = "forked-id"
	forkedSession.Name = "forked"
	forkedSession.RepoPath = forkDest
	forkedSession.Branch = "work/forked"
	if err := populateForkedWorkspace(ctx, ProjectConfig{}, session, sessionForkOptions{}, &forkedSession); err == nil {
		t.Fatal("populateForkedWorkspace accepted 2-level intermediate symlink bypass")
	}

	// 6. rm safety check MUST fail closed.
	if err := checkSessionSafeToRemove(ctx, session); err == nil {
		t.Fatal("checkSessionSafeToRemove accepted 2-level intermediate symlink bypass")
	}
}

func TestV053Batch1_1e_PrivateAlternatesAndNestedGitSymlinksRejected(t *testing.T) {
	ctx := t.Context()
	_, _, sourceRepo, session := setupBatch4PrivateSession(t, "priv-alternates")
	repo := session.AttachedRepos[0]

	// Baseline: legitimate private repo fetch works with hardened --upload-pack!
	commitFileInRepo(t, repo.WorktreePath, "feature.txt", "good\n", "private feature commit")
	res, err := fetchPrivateRepoInSession(ctx, session.RepoPath, repo, "review/good")
	if err != nil {
		t.Fatalf("legitimate fetchPrivateRepoInSession failed: %v", err)
	}
	if !res.Updated || !gitBranchExists(ctx, sourceRepo, "review/good") {
		t.Fatalf("legitimate fetch did not create branch: %+v", res)
	}

	// 1. objects/info/alternates MUST be rejected by resolveValidatedWorktreeGitDir & fetchPrivateRepo.
	externalRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "ext-alt"))
	commitFileInRepo(t, externalRepo, "alt.txt", "alt\n", "ext alt")

	altDir := filepath.Join(repo.WorktreePath, ".git", "objects", "info")
	if err := os.MkdirAll(altDir, 0o700); err != nil {
		t.Fatal(err)
	}
	altPath := filepath.Join(altDir, "alternates")
	if err := os.WriteFile(altPath, []byte(filepath.Join(externalRepo, ".git", "objects")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveValidatedWorktreeGitDir(ctx, isolationPrivate, repo.WorktreePath, ""); err == nil {
		t.Fatal("resolveValidatedWorktreeGitDir accepted private .git/objects/info/alternates")
	}
	if _, err := fetchPrivateRepo(ctx, repo, "review/alt-attack"); err == nil {
		t.Fatal("fetchPrivateRepo accepted private .git/objects/info/alternates")
	}
	if err := os.Remove(altPath); err != nil {
		t.Fatal(err)
	}

	// 2. objects/info/http-alternates MUST also be rejected.
	httpAltPath := filepath.Join(altDir, "http-alternates")
	if err := os.WriteFile(httpAltPath, []byte("https://example.invalid/objects\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveValidatedWorktreeGitDir(ctx, isolationPrivate, repo.WorktreePath, ""); err == nil {
		t.Fatal("resolveValidatedWorktreeGitDir accepted private .git/objects/info/http-alternates")
	}
	if _, err := fetchPrivateRepo(ctx, repo, "review/http-alt-attack"); err == nil {
		t.Fatal("fetchPrivateRepo accepted private .git/objects/info/http-alternates")
	}
	if err := os.Remove(httpAltPath); err != nil {
		t.Fatal(err)
	}

	// 3. Nested symlink inside <private>/.git/** MUST be rejected.
	secretFile := filepath.Join(t.TempDir(), "host-secret")
	if err := os.WriteFile(secretFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nestedLink := filepath.Join(repo.WorktreePath, ".git", "refs", "heads", "evil-link")
	if err := os.Symlink(secretFile, nestedLink); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveValidatedWorktreeGitDir(ctx, isolationPrivate, repo.WorktreePath, ""); err == nil {
		t.Fatal("resolveValidatedWorktreeGitDir accepted nested symlink inside private .git/**")
	}
	if _, err := fetchPrivateRepo(ctx, repo, "review/symlink-attack"); err == nil {
		t.Fatal("fetchPrivateRepo accepted nested symlink inside private .git/**")
	}
	if err := os.Remove(nestedLink); err != nil {
		t.Fatal(err)
	}

	// 4. clonePrivateGitDir MUST skip nested symlinks in source .git/** rather than copying them.
	srcWithSymlink := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "src-with-nested-link"))
	commitFileInRepo(t, srcWithSymlink, "a.txt", "ok\n", "init")
	if err := os.Symlink(secretFile, filepath.Join(srcWithSymlink, ".git", "refs", "nested-sym")); err != nil {
		t.Fatal(err)
	}
	dstGit := filepath.Join(t.TempDir(), "cloned-git")
	if err := clonePrivateGitDir(filepath.Join(srcWithSymlink, ".git"), dstGit); err != nil {
		t.Fatalf("clonePrivateGitDir: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dstGit, "refs", "nested-sym")); !os.IsNotExist(err) {
		t.Fatalf("clonePrivateGitDir copied nested symlink (lstat err=%v)", err)
	}
}

func TestV053Batch1_1e_WorktreeSiblingPointerHijackAndEmptyExpectedCommonFailClosed(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()

	sourceRepo := initTestGitRepoAt(t, filepath.Join(root, "source"))
	commitFileInRepo(t, sourceRepo, "file.txt", "base\n", "init")

	wt1, err := createLinkedWorktree(ctx, "source", sourceRepo, filepath.Join(root, "wt-1"), "work/wt-1", "")
	if err != nil {
		t.Fatalf("createLinkedWorktree(wt-1): %v", err)
	}
	wt2, err := createLinkedWorktree(ctx, "source", sourceRepo, filepath.Join(root, "wt-2"), "work/wt-2", "")
	if err != nil {
		t.Fatalf("createLinkedWorktree(wt-2): %v", err)
	}

	// Baseline: both worktrees pass validation when expectedCommonGitDir is supplied.
	if _, err := resolveValidatedWorktreeGitDir(ctx, isolationWorktree, wt1.WorktreePath, wt1.GitDir); err != nil {
		t.Fatalf("baseline wt-1 failed validation: %v", err)
	}
	if _, err := resolveValidatedWorktreeGitDir(ctx, isolationWorktree, wt2.WorktreePath, wt2.GitDir); err != nil {
		t.Fatalf("baseline wt-2 failed validation: %v", err)
	}

	// 1. Empty expectedCommonGitDir in worktree mode MUST fail closed.
	if _, err := resolveValidatedWorktreeGitDir(ctx, isolationWorktree, wt1.WorktreePath, ""); err == nil {
		t.Fatal("resolveValidatedWorktreeGitDir accepted empty expectedCommonGitDir in worktree mode")
	}

	// 2. Sibling worktree .git pointer hijack: overwrite wt1/.git with wt2/.git's content.
	//    <common>/worktrees/wt-2/gitdir points back to wt-2/.git != wt-1/.git, so it MUST be rejected!
	wt2GitContent, err := os.ReadFile(filepath.Clean(filepath.Join(wt2.WorktreePath, ".git")))
	if err != nil {
		t.Fatal(err)
	}
	wt1Root, err := os.OpenRoot(wt1.WorktreePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wt1Root.Close() }()
	if err := wt1Root.WriteFile(".git", wt2GitContent, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := resolveValidatedWorktreeGitDir(ctx, isolationWorktree, wt1.WorktreePath, wt1.GitDir); err == nil {
		t.Fatal("resolveValidatedWorktreeGitDir accepted sibling worktree .git pointer hijack")
	}
	if _, err := inspectRepoGitStatus(ctx, isolationWorktree, wt1, wt1.BaseCommit); err == nil {
		t.Fatal("inspectRepoGitStatus accepted sibling worktree .git pointer hijack")
	}
	if _, err := computeRepoGitDiff(ctx, isolationWorktree, wt1, wt1.BaseCommit, false); err == nil {
		t.Fatal("computeRepoGitDiff accepted sibling worktree .git pointer hijack")
	}
}
