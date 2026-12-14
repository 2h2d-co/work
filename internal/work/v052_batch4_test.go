package work

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setupBatch4PrivateSession(t *testing.T, name string) (stateRoot string, store *stateStore, sourceRepo string, session sessionRecord) {
	t.Helper()
	ctx := context.Background()

	root := t.TempDir()
	stateRoot = filepath.Join(root, "state")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatalf("openStateStore: %v", err)
	}
	t.Cleanup(func() { _ = store.close() })

	sourceRepo = initTestGitRepoAt(t, filepath.Join(root, "src-repo"))
	commitFileInRepo(t, sourceRepo, "app.txt", "v1\n", "initial app")

	id, err := newUUIDv4()
	if err != nil {
		t.Fatal(err)
	}
	projectKey := projectKeyForPath(sourceRepo)
	_, workspacePath, homePath, logsPath, err := createSessionDirectories(stateRoot, projectKey, id)
	if err != nil {
		t.Fatalf("createSessionDirectories: %v", err)
	}
	branch := defaultWorkBranch(name, id)
	attached, err := createPrivateGitRepo(ctx, filepath.Base(sourceRepo), sourceRepo, workspacePath, branch, "")
	if err != nil {
		t.Fatalf("createPrivateGitRepo: %v", err)
	}

	now := time.Now()
	project := projectRecord{
		Key:        projectKey,
		SourcePath: sourceRepo,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	session = sessionRecord{
		ID:                   id,
		ProjectKey:           projectKey,
		SourcePath:           sourceRepo,
		Name:                 name,
		RepoPath:             attached.WorktreePath,
		HomePath:             homePath,
		LogsPath:             logsPath,
		ContainerProjectPath: "/dev/" + filepath.Base(sourceRepo),
		ContainerHome:        defaultContainerHome,
		ContainerName:        "work-" + id,
		Runtime:              runtimeDocker,
		WorkspaceMode:        workspaceModeWorktree,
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
		t.Fatalf("createSession: %v", err)
	}
	return stateRoot, store, sourceRepo, session
}

func TestV052Batch4_5a_GitIndexSymlinkRejectedBySnapshotSaveAndRestore(t *testing.T) {
	ctx := context.Background()
	stateRoot, store, _, session := setupBatch4PrivateSession(t, "snap-idx-symlink")

	secretDir := t.TempDir()
	secretPath := filepath.Join(secretDir, "host-secret.txt")
	const secretBody = "SUPER_SECRET_HOST_TOKEN\n"
	if err := os.WriteFile(secretPath, []byte(secretBody), 0o600); err != nil {
		t.Fatal(err)
	}

	// First save a legitimate snapshot so we can test restore against a tampered .git/index later.
	snap, _, err := saveSessionSnapshot(ctx, store, stateRoot, session, "clean-base")
	if err != nil {
		t.Fatalf("legitimate saveSessionSnapshot failed: %v", err)
	}

	// Plant a symlink at .git/index pointing to the host secret file.
	gitIndex := filepath.Join(session.RepoPath, ".git", "index")
	if err := os.Remove(gitIndex); err != nil {
		t.Fatalf("remove real git index: %v", err)
	}
	if err := os.Symlink(secretPath, gitIndex); err != nil {
		t.Fatalf("symlink git index: %v", err)
	}

	// 1. saveSessionSnapshot MUST reject symlinked .git/index and copy zero host secret bytes.
	if _, _, saveErr := saveSessionSnapshot(ctx, store, stateRoot, session, "tampered"); saveErr == nil {
		t.Fatal("saveSessionSnapshot succeeded with symlinked .git/index; expected error")
	} else if !strings.Contains(strings.ToLower(saveErr.Error()), "symlink") {
		t.Fatalf("expected symlink error from saveSessionSnapshot, got: %v", saveErr)
	}

	// Verify no snapshot index file anywhere contains the host secret.
	snapsDir := sessionSnapshotsDir(stateRoot, session)
	snapsRoot, err := os.OpenRoot(snapsDir)
	if err != nil {
		t.Fatalf("open snapshots root: %v", err)
	}
	defer func() { _ = snapsRoot.Close() }()
	if walkErr := fs.WalkDir(snapsRoot.FS(), ".", func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() {
			return wErr
		}
		data, rErr := snapsRoot.ReadFile(p)
		if rErr != nil {
			return rErr
		}
		if strings.Contains(string(data), secretBody) {
			t.Errorf("host secret leaked into snapshot artifact %s", p)
		}
		return nil
	}); walkErr != nil {
		t.Fatalf("walk snapshots dir: %v", walkErr)
	}

	// 2. restoreSessionSnapshot MUST reject symlinked .git/index and leave host secret untouched.
	if _, _, restoreErr := restoreSessionSnapshot(ctx, store, stateRoot, session, snap.ID, snapshotRestoreOptions{}); restoreErr == nil {
		t.Fatal("restoreSessionSnapshot succeeded with symlinked .git/index; expected error")
	} else if !strings.Contains(strings.ToLower(restoreErr.Error()), "symlink") {
		t.Fatalf("expected symlink error from restoreSessionSnapshot, got: %v", restoreErr)
	}

	gotSecret, err := os.ReadFile(filepath.Clean(secretPath))
	if err != nil {
		t.Fatalf("read host secret after restore attempt: %v", err)
	}
	if string(gotSecret) != secretBody {
		t.Fatalf("host secret modified during restore attempt: got %q, want %q", string(gotSecret), secretBody)
	}

	// 3. copyRepoGitIndex (used by `work fork --dirty`) MUST also reject symlinked .git/index.
	if err := copyRepoGitIndex(ctx, isolationPrivate, session.AttachedRepos[0], session.AttachedRepos[0]); err == nil {
		t.Fatal("copyRepoGitIndex succeeded with symlinked .git/index; expected error")
	}
}

func TestV052Batch4_5b_PrivateGitDirFileReplacementRejectedAcrossCommands(t *testing.T) {
	ctx := context.Background()
	stateRoot, store, sourceRepo, session := setupBatch4PrivateSession(t, "priv-gitdir-attack")

	// Save a valid snapshot before tampering so we can test restoreSessionSnapshot too.
	snap, _, err := saveSessionSnapshot(ctx, store, stateRoot, session, "before-attack")
	if err != nil {
		t.Fatalf("saveSessionSnapshot before attack: %v", err)
	}

	// Create an unrelated external host Git repository.
	externalRepo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "external-host-repo"))
	commitFileInRepo(t, externalRepo, "secret.txt", "external-host-data\n", "external commit")
	externalHeadBefore, err := gitResolveCommit(ctx, externalRepo, "HEAD")
	if err != nil {
		t.Fatalf("resolve external HEAD: %v", err)
	}

	// Replace the private session's .git directory with a gitdir: regular file pointing at externalRepo/.git.
	sessionGit := filepath.Join(session.RepoPath, ".git")
	if err := os.RemoveAll(sessionGit); err != nil {
		t.Fatalf("remove private .git dir: %v", err)
	}
	if err := os.WriteFile(sessionGit, []byte("gitdir: "+filepath.Join(externalRepo, ".git")+"\n"), 0o600); err != nil {
		t.Fatalf("write malicious gitdir file: %v", err)
	}

	// 1. snapshot save
	if _, _, err := saveSessionSnapshot(ctx, store, stateRoot, session, "after-attack"); err == nil {
		t.Fatal("saveSessionSnapshot accepted gitdir: file in private session")
	}

	// 2. snapshot restore
	if _, _, err := restoreSessionSnapshot(ctx, store, stateRoot, session, snap.ID, snapshotRestoreOptions{}); err == nil {
		t.Fatal("restoreSessionSnapshot accepted gitdir: file in private session")
	}

	// 3. fork (materializeForkedRepo)
	forkDst := filepath.Join(t.TempDir(), "forked-dst")
	if _, err := materializeForkedRepo(ctx, isolationPrivate, session.AttachedRepos[0], forkDst, "work/forked"); err == nil {
		t.Fatal("materializeForkedRepo accepted gitdir: file in private session")
	}

	// 4. fetch (fetchPrivateRepo)
	if _, err := fetchPrivateRepo(ctx, session.AttachedRepos[0], "stolen-branch"); err == nil {
		t.Fatal("fetchPrivateRepo accepted gitdir: file in private session")
	}
	if gitBranchExists(ctx, sourceRepo, "stolen-branch") {
		t.Fatal("fetchPrivateRepo created branch from external host repo")
	}

	// 5. status (inspectRepoGitStatus & buildSessionStatusOutput)
	st, statusErr := inspectRepoGitStatus(ctx, isolationPrivate, session.AttachedRepos[0], session.BaseCommit)
	if statusErr == nil || st.Status != repoStatusUnknown || st.InspectionError == "" {
		t.Fatalf("inspectRepoGitStatus should fail closed as unknown; got status=%+v err=%v", st, statusErr)
	}
	statusOut := buildSessionStatusOutput(ctx, stateRoot, session, "local", nil)
	if len(statusOut.Repos) != 1 || statusOut.Repos[0].Status != repoStatusUnknown || statusOut.Repos[0].InspectionError == "" {
		t.Fatalf("buildSessionStatusOutput did not report unknown on boundary violation: %+v", statusOut.Repos)
	}

	// 6. diff (computeRepoGitDiff)
	if _, diffErr := computeRepoGitDiff(ctx, isolationPrivate, session.AttachedRepos[0], session.BaseCommit, false); diffErr == nil {
		t.Fatal("computeRepoGitDiff accepted gitdir: file in private session")
	}

	// 7. rm safety check (checkSessionSafeToRemove) must fail closed with ExitPolicyRefused.
	rmErr := checkSessionSafeToRemove(ctx, session)
	if rmErr == nil {
		t.Fatal("checkSessionSafeToRemove allowed removing session with tampered .git")
	}
	if code := ExitCodeForError(rmErr); code != ExitPolicyRefused {
		t.Fatalf("checkSessionSafeToRemove exit code = %d, want %d (err=%v)", code, ExitPolicyRefused, rmErr)
	}

	// Verify externalRepo was NOT modified in any way.
	externalHeadAfter, err := gitResolveCommit(ctx, externalRepo, "HEAD")
	if err != nil {
		t.Fatalf("resolve external HEAD after attacks: %v", err)
	}
	if externalHeadAfter != externalHeadBefore {
		t.Fatalf("external repo HEAD changed: %s -> %s", externalHeadBefore, externalHeadAfter)
	}
	gotExternal, err := os.ReadFile(filepath.Clean(filepath.Join(externalRepo, "secret.txt")))
	if err != nil || string(gotExternal) != "external-host-data\n" {
		t.Fatalf("external repo file altered: %q (err=%v)", string(gotExternal), err)
	}

	// Also verify .git/commondir smuggling inside a real .git directory is rejected in private isolation.
	if err := os.Remove(sessionGit); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sessionGit, "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionGit, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionGit, "commondir"), []byte(filepath.Join(externalRepo, ".git")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateSessionRepoGitBoundary(ctx, session, session.AttachedRepos[0]); err == nil {
		t.Fatal("validateSessionRepoGitBoundary accepted private repo with external .git/commondir")
	}
}

func TestV052Batch4_5c_WorktreeGitFileOutsideExpectedWorktreesRejected(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()

	sourceRepo := initTestGitRepoAt(t, filepath.Join(root, "source"))
	commitFileInRepo(t, sourceRepo, "a.txt", "hello\n", "init")
	externalRepo := initTestGitRepoAt(t, filepath.Join(root, "external"))
	commitFileInRepo(t, externalRepo, "b.txt", "secret\n", "init external")

	wtPath := filepath.Join(root, "wt")
	repo, err := createLinkedWorktree(ctx, "source", sourceRepo, wtPath, "work/test-5c", "")
	if err != nil {
		t.Fatalf("createLinkedWorktree: %v", err)
	}
	session := sessionRecord{
		IsolationMode: isolationWorktree,
		SourcePath:    sourceRepo,
		RepoPath:      repo.WorktreePath,
		AttachedRepos: []attachedRepo{repo},
	}

	// Baseline: legitimate worktree passes validation.
	if err := validateSessionRepoGitBoundary(ctx, session, repo); err != nil {
		t.Fatalf("legitimate worktree failed validation: %v", err)
	}

	gitFile := filepath.Join(repo.WorktreePath, ".git")
	origGitContent, err := os.ReadFile(filepath.Clean(gitFile))
	if err != nil {
		t.Fatal(err)
	}

	// Case 1: .git points to another repository's .git directory.
	if err := os.WriteFile(gitFile, []byte("gitdir: "+filepath.Join(externalRepo, ".git")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateSessionRepoGitBoundary(ctx, session, repo); err == nil {
		t.Fatal("accepted worktree .git pointing to external repository")
	}

	// Case 2: .git points to expectedCommonGitDir itself (not inside worktrees/).
	if err := os.WriteFile(gitFile, []byte("gitdir: "+repo.GitDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateSessionRepoGitBoundary(ctx, session, repo); err == nil {
		t.Fatal("accepted worktree .git pointing to common .git dir instead of worktrees/<name>")
	}

	// Case 3: .git replaced with a symlink to a file containing the original gitdir.
	rootDir, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rootDir.Close() }()
	if err := rootDir.WriteFile("redirect-git", origGitContent, 0o600); err != nil {
		t.Fatal(err)
	}
	redirectFile := filepath.Join(root, "redirect-git")
	if err := os.Remove(gitFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(redirectFile, gitFile); err != nil {
		t.Fatal(err)
	}
	if err := validateSessionRepoGitBoundary(ctx, session, repo); err == nil {
		t.Fatal("accepted symlinked .git in worktree isolation")
	}

	// Case 4: .git replaced with a directory in worktree isolation.
	if err := os.Remove(gitFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(gitFile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := validateSessionRepoGitBoundary(ctx, session, repo); err == nil {
		t.Fatal("accepted .git directory in worktree isolation")
	}

	// Restore original .git file and verify validation passes again.
	if err := os.Remove(gitFile); err != nil {
		t.Fatal(err)
	}
	wtRoot, err := os.OpenRoot(repo.WorktreePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wtRoot.Close() }()
	if err := wtRoot.WriteFile(".git", origGitContent, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateSessionRepoGitBoundary(ctx, session, repo); err != nil {
		t.Fatalf("restored legitimate worktree failed validation: %v", err)
	}
}

func TestV052Batch4_6a_SessionHomeSymlinksDoNotModifyHostFiles(t *testing.T) {
	hostHome := t.TempDir()
	geminiAuthRel := ".gemini/" + "oauth" + "_creds.json"
	hostFiles := map[string]string{
		".claude.json":                          `{"host":"claude-json-original"}`,
		".claude/settings.json":                 `{"host":"claude-settings-original"}`,
		".pi/agent/settings.json":               `{"host":"pi-settings-original"}`,
		".gitconfig":                            "[user]\n\tname = HostOriginal\n",
		".config/git/config":                    "[user]\n\temail = host@example.com\n",
		".ssh/known_hosts":                      "github.com ssh-ed25519 AAAAHOST\n",
		geminiAuthRel:                           `{"host":"gemini-original"}`,
		".gemini/antigravity-cli/settings.json": `{"host":"agy-original"}`,
	}
	for rel, body := range hostFiles {
		full := filepath.Join(hostHome, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	verifyHostUntouched := func(t *testing.T) {
		t.Helper()
		for rel, want := range hostFiles {
			full := filepath.Join(hostHome, filepath.FromSlash(rel))
			got, err := os.ReadFile(filepath.Clean(full))
			if err != nil {
				t.Fatalf("read host file %s: %v", rel, err)
			}
			if string(got) != want {
				t.Fatalf("host file %s was modified: got %q, want %q", rel, string(got), want)
			}
		}
	}

	cases := []struct {
		name  string
		plant func(t *testing.T, sessionHome string)
	}{
		{
			name: "claude_json_file_symlink",
			plant: func(t *testing.T, sessionHome string) {
				if err := os.Symlink(filepath.Join(hostHome, ".claude.json"), filepath.Join(sessionHome, ".claude.json")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "claude_dir_symlink",
			plant: func(t *testing.T, sessionHome string) {
				if err := os.Symlink(filepath.Join(hostHome, ".claude"), filepath.Join(sessionHome, ".claude")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "claude_settings_leaf_symlink",
			plant: func(t *testing.T, sessionHome string) {
				if err := os.MkdirAll(filepath.Join(sessionHome, ".claude"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(hostHome, ".claude", "settings.json"), filepath.Join(sessionHome, ".claude", "settings.json")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "pi_dir_symlink",
			plant: func(t *testing.T, sessionHome string) {
				if err := os.Symlink(filepath.Join(hostHome, ".pi"), filepath.Join(sessionHome, ".pi")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "gitconfig_symlink",
			plant: func(t *testing.T, sessionHome string) {
				if err := os.Symlink(filepath.Join(hostHome, ".gitconfig"), filepath.Join(sessionHome, ".gitconfig")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "config_git_dir_symlink",
			plant: func(t *testing.T, sessionHome string) {
				if err := os.MkdirAll(filepath.Join(sessionHome, ".config"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(hostHome, ".config", "git"), filepath.Join(sessionHome, ".config", "git")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "ssh_dir_symlink",
			plant: func(t *testing.T, sessionHome string) {
				if err := os.Symlink(filepath.Join(hostHome, ".ssh"), filepath.Join(sessionHome, ".ssh")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "gemini_oauth_symlink",
			plant: func(t *testing.T, sessionHome string) {
				if err := os.MkdirAll(filepath.Join(sessionHome, ".gemini"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(hostHome, ".gemini", "oauth_creds.json"), filepath.Join(sessionHome, ".gemini", "oauth_creds.json")); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sessionHome := t.TempDir()
			tc.plant(t, sessionHome)

			_, _, err := prepareSessionHomeAndMounts(
				ToolsConfig{},
				sessionHome,
				"/home/work",
				"/dev/my-project",
				hostHome,
				[]string{"/dev/my-project"},
				nil,
				false,
			)
			if err == nil {
				t.Fatalf("prepareSessionHomeAndMounts succeeded despite planted symlink %s", tc.name)
			}
			verifyHostUntouched(t)
		})
	}

	// Direct copyFile must also refuse a symlink destination without modifying its target.
	srcFile := filepath.Join(t.TempDir(), "src.txt")
	if err := os.WriteFile(srcFile, []byte("new-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	dstDir := t.TempDir()
	dstLink := filepath.Join(dstDir, "link.txt")
	targetFile := filepath.Join(hostHome, ".claude.json")
	if err := os.Symlink(targetFile, dstLink); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(srcFile, dstLink, 0o600); err == nil {
		t.Fatal("copyFile succeeded on symlink destination")
	}
	verifyHostUntouched(t)
}

func TestV052Batch4_6b_ControlSpoolRootPinnedAgainstSymlinkSwap(t *testing.T) {
	ctx := context.Background()
	rt := newSyncTestRuntime()
	configPath, stateRoot, _, session, startSpec := createWorkspaceSessionForControlTest(t, rt, []string{"repo-a", "repo-b"})

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatalf("openStateStore: %v", err)
	}
	defer func() { _ = store.close() }()

	var ctrlDir string
	for _, m := range startSpec.Mounts {
		if m.Target == containerControlMountDir {
			ctrlDir = m.Source
			break
		}
	}
	if ctrlDir == "" {
		t.Fatal("expected control spool mount in startSpec")
	}

	watcher, err := startControlSpoolWatcher(ctx, nil, cfg, store, rt, session)
	if err != nil {
		t.Fatalf("startControlSpoolWatcher: %v", err)
	}
	defer watcher.Stop()

	// 1. Legitimate request still works through FD-pinned os.Root descriptors.
	reqID := "legit-attach-1"
	reqBytes, err := json.Marshal(controlRequest{
		ID:     reqID,
		Action: controlActionAttach,
		Repos:  []string{"repo-b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	reqPath := filepath.Join(ctrlDir, controlRequestsDirName, reqID+".json")
	if err := os.WriteFile(reqPath, append(reqBytes, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	resp := waitForControlResponse(t, filepath.Join(ctrlDir, controlResponsesDirName, reqID+".json"))
	if !resp.OK || len(resp.Attached) != 1 || resp.Attached[0] != "repo-b" {
		t.Fatalf("unexpected legitimate control attach response: %+v", resp)
	}
	waitForPathRemoved(t, reqPath)

	// 2. Swap requests/ to a symlink pointing at an external host directory containing *.json.
	externalDir := t.TempDir()
	victimPath := filepath.Join(externalDir, "victim-host.json")
	const victimBody = `{"secret":"do-not-delete"}` + "\n"
	if err := os.WriteFile(victimPath, []byte(victimBody), 0o600); err != nil {
		t.Fatal(err)
	}

	reqDir := filepath.Join(ctrlDir, controlRequestsDirName)
	backupReqDir := filepath.Join(t.TempDir(), "orig-requests")
	if err := os.Rename(reqDir, backupReqDir); err != nil {
		t.Fatalf("move requests dir: %v", err)
	}
	if err := os.Symlink(externalDir, reqDir); err != nil {
		t.Fatalf("symlink requests dir to external dir: %v", err)
	}
	time.Sleep(300 * time.Millisecond)

	gotVictim, err := os.ReadFile(filepath.Clean(victimPath))
	if err != nil || string(gotVictim) != victimBody {
		t.Fatalf("external host file in symlinked requests/ was deleted or modified: body=%q err=%v", string(gotVictim), err)
	}
	if _, err := os.Lstat(filepath.Join(ctrlDir, controlResponsesDirName, "victim-host.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("watcher must not emit response for symlinked requests dir; err=%v", err)
	}

	// Restore real requests dir and verify pinned-root removal cannot hit externalDir even if swapped mid-flight.
	if err := os.Remove(reqDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backupReqDir, reqDir); err != nil {
		t.Fatal(err)
	}

	// Open a pinned requestsRoot, put a request in it, then swap requests/ -> externalDir BEFORE processRequestFile.
	pinnedReqRoot, err := openRealSubdirRoot(watcher.controlRoot, controlRequestsDirName, "requests")
	if err != nil {
		t.Fatalf("open pinned requestsRoot: %v", err)
	}
	defer func() { _ = pinnedReqRoot.Close() }()
	raceVictim := filepath.Join(externalDir, "race-req.json")
	if err := os.WriteFile(raceVictim, []byte(victimBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := atomicWriteFileInRoot(pinnedReqRoot, "race-req.json", []byte(`{"id":"race-req","action":"attach","repos":["repo-a"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	backupReqDir2 := filepath.Join(t.TempDir(), "orig-requests-2")
	if err := os.Rename(reqDir, backupReqDir2); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalDir, reqDir); err != nil {
		t.Fatal(err)
	}
	watcher.processRequestFile(ctx, pinnedReqRoot, "race-req.json")
	if _, err := os.Stat(raceVictim); err != nil {
		t.Fatalf("external host file race-req.json was deleted after mid-flight swap: %v", err)
	}

	// 3. Swap responses/ to a symlink pointing at externalDir and ensure NO response is written outside controlDir.
	respDir := filepath.Join(ctrlDir, controlResponsesDirName)
	backupRespDir := filepath.Join(t.TempDir(), "orig-responses")
	if err := os.Rename(respDir, backupRespDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalDir, respDir); err != nil {
		t.Fatal(err)
	}
	watcher.writeControlResponseBytes("escaped-resp", []byte(`{"id":"escaped-resp","ok":false,"error":"nope"}`+"\n"))
	if _, err := os.Lstat(filepath.Join(externalDir, "escaped-resp.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("response was written outside controlDir into externalDir: err=%v", err)
	}
}

func TestV052Batch4_6c_SyncTreeAndForkDirtyPreserveWorkspaceSymlinksWithoutFollowing(t *testing.T) {
	externalDir := t.TempDir()
	hostSecret := filepath.Join(externalDir, "host-secret.txt")
	hostKeep := filepath.Join(externalDir, "host-keep.txt")
	if err := os.WriteFile(hostSecret, []byte("HOST_SECRET_CONTENT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostKeep, []byte("HOST_KEEP_CONTENT\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Subtest 1: syncTreeInPlacePreserving (snapshot restore path) against a compromised destination workspace.
	snapTree := t.TempDir()
	if err := os.MkdirAll(filepath.Join(snapTree, "node_modules", ".bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(snapTree, "node_modules", "pkg"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapTree, "node_modules", "pkg", "cli.js"), []byte("console.log('ok')\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../pkg/cli.js", filepath.Join(snapTree, "node_modules", ".bin", "tool")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapTree, "app.txt"), []byte("restored-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(snapTree, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapTree, "sub", "data.txt"), []byte("sub-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	liveWorkspace := t.TempDir()
	// Container plants symlinks in liveWorkspace pointing to external host file and dir.
	if err := os.Symlink(hostSecret, filepath.Join(liveWorkspace, "app.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalDir, filepath.Join(liveWorkspace, "sub")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalDir, filepath.Join(liveWorkspace, "escape-extra")); err != nil {
		t.Fatal(err)
	}

	if err := syncTreeInPlacePreserving(snapTree, liveWorkspace, nil); err != nil {
		t.Fatalf("syncTreeInPlacePreserving failed: %v", err)
	}

	// Host files MUST be completely untouched.
	if got, err := os.ReadFile(filepath.Clean(hostSecret)); err != nil || string(got) != "HOST_SECRET_CONTENT\n" {
		t.Fatalf("host secret modified during syncTreeInPlacePreserving: %q (err=%v)", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Clean(hostKeep)); err != nil || string(got) != "HOST_KEEP_CONTENT\n" {
		t.Fatalf("host keep file deleted/modified during syncTreeInPlacePreserving: %q (err=%v)", string(got), err)
	}

	// Restored entries in liveWorkspace must be real files/dirs and legitimate symlinks preserved.
	appInfo, err := os.Lstat(filepath.Join(liveWorkspace, "app.txt"))
	if err != nil || appInfo.Mode()&os.ModeSymlink != 0 || !appInfo.Mode().IsRegular() {
		t.Fatalf("live app.txt should be regular file, got info=%v err=%v", appInfo, err)
	}
	if got, err := os.ReadFile(filepath.Clean(filepath.Join(liveWorkspace, "app.txt"))); err != nil || string(got) != "restored-v1\n" {
		t.Fatalf("live app.txt content = %q (err=%v)", string(got), err)
	}
	subInfo, err := os.Lstat(filepath.Join(liveWorkspace, "sub"))
	if err != nil || subInfo.Mode()&os.ModeSymlink != 0 || !subInfo.IsDir() {
		t.Fatalf("live sub should be real dir, got info=%v err=%v", subInfo, err)
	}
	if got, err := os.ReadFile(filepath.Clean(filepath.Join(liveWorkspace, "sub", "data.txt"))); err != nil || string(got) != "sub-v1\n" {
		t.Fatalf("live sub/data.txt content = %q (err=%v)", string(got), err)
	}
	toolLink := filepath.Join(liveWorkspace, "node_modules", ".bin", "tool")
	toolInfo, err := os.Lstat(toolLink)
	if err != nil || toolInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected legitimate workspace symlink preserved, info=%v err=%v", toolInfo, err)
	}
	if target, err := os.Readlink(toolLink); err != nil || target != "../pkg/cli.js" {
		t.Fatalf("tool symlink target = %q (err=%v), want ../pkg/cli.js", target, err)
	}
	if _, err := os.Lstat(filepath.Join(liveWorkspace, "escape-extra")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected extra symlink escape-extra to be removed, err=%v", err)
	}

	// Subtest 2: fork --dirty (syncTreeInPlace with container-writable source) and cloneSnapshotTreeWalk
	// preserve both internal and external symlinks strictly as symlinks without following them.
	dirtySrc := t.TempDir()
	if err := os.WriteFile(filepath.Join(dirtySrc, "app.txt"), []byte("dirty-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("app.txt", filepath.Join(dirtySrc, "rel-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostSecret, filepath.Join(dirtySrc, "ext-file-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalDir, filepath.Join(dirtySrc, "ext-dir-link")); err != nil {
		t.Fatal(err)
	}

	forkDst := t.TempDir()
	if err := syncTreeInPlacePreserving(dirtySrc, forkDst, nil); err != nil {
		t.Fatalf("syncTreeInPlacePreserving (fork --dirty) failed: %v", err)
	}
	walkDst := filepath.Join(t.TempDir(), "walk-snap")
	if err := cloneSnapshotTreeWalk(dirtySrc, walkDst, []string{"."}); err != nil {
		t.Fatalf("cloneSnapshotTreeWalk failed: %v", err)
	}

	for _, dir := range []string{forkDst, walkDst} {
		for linkName, wantTarget := range map[string]string{
			"rel-link":      "app.txt",
			"ext-file-link": hostSecret,
			"ext-dir-link":  externalDir,
		} {
			p := filepath.Join(dir, linkName)
			info, lstatErr := os.Lstat(p)
			if lstatErr != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("%s must remain a symlink (never followed/materialized); info=%v err=%v", p, info, lstatErr)
			}
			gotTarget, rErr := os.Readlink(p)
			if rErr != nil || gotTarget != wantTarget {
				t.Fatalf("%s readlink = %q (err=%v), want %q", p, gotTarget, rErr, wantTarget)
			}
		}
	}
}

func TestV052Batch4_SSHRelayRejectsSymlinkRunDir(t *testing.T) {
	externalDir := filepath.Join(t.TempDir(), "ext")
	if err := os.Mkdir(externalDir, 0o750); err != nil {
		t.Fatal(err)
	}
	infoBefore, err := os.Stat(externalDir)
	if err != nil {
		t.Fatal(err)
	}
	linkRunDir := filepath.Join(t.TempDir(), "run")
	if err := os.Symlink(externalDir, linkRunDir); err != nil {
		t.Fatal(err)
	}

	if _, err := startSSHAgentRelay(linkRunDir, filepath.Join(t.TempDir(), "upstream.sock")); err == nil {
		t.Fatal("startSSHAgentRelay accepted symlinked run directory")
	}
	infoAfter, err := os.Stat(externalDir)
	if err != nil {
		t.Fatal(err)
	}
	if infoAfter.Mode().Perm() != infoBefore.Mode().Perm() {
		t.Fatalf("external dir permissions altered via symlinked runDir: got %04o, want %04o", infoAfter.Mode().Perm(), infoBefore.Mode().Perm())
	}
}
