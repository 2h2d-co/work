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
	"testing"
)

func runV051CLI(t *testing.T, configPath string, runtimes map[string]containerRuntime, args ...string) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
	cmd := app.buildRootCommand()
	fullArgs := append([]string{"--config", configPath}, args...)
	cmd.SetArgs(fullArgs)
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

func TestV051G3WorkspaceControlFilesTracking(t *testing.T) {
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	wsRoot := filepath.Join(t.TempDir(), "control-ws")
	if err := os.MkdirAll(filepath.Join(wsRoot, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "NOTES.md"), []byte("line 1\nline 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "docs", "guide.md"), []byte("original guide\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))

	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "ctrl-sess", "--workspace", wsRoot, "--repos", "repo-a", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatalf("decode work on JSON: %v\n%s", err, onOut)
	}

	// Verify baseline control-files.json exists in sessionDir and excludes repo-a files.
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	session, err := store.getSession(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	baseline, found, err := readWorkspaceControlFilesManifest(sessionDirForRecord(stateRoot, session))
	if err != nil || !found {
		t.Fatalf("readWorkspaceControlFilesManifest = (%v, %t, %v), want found", baseline, found, err)
	}
	if _, ok := baseline["NOTES.md"]; !ok {
		t.Fatalf("expected NOTES.md in baseline manifest: %+v", baseline)
	}
	if _, ok := baseline["docs/guide.md"]; !ok {
		t.Fatalf("expected docs/guide.md in baseline manifest: %+v", baseline)
	}
	for k := range baseline {
		if strings.HasPrefix(k, "repo-a/") {
			t.Fatalf("attached repo file %q must not appear in control-files.json", k)
		}
	}

	// Initially clean status.
	cleanStatusJSON, _, err := runV051CLI(t, configPath, runtimes, "status", "ctrl-sess", "--json")
	if err != nil {
		t.Fatalf("clean status failed: %v", err)
	}
	var cleanStatus sessionStatusOutput
	if err := json.Unmarshal([]byte(cleanStatusJSON), &cleanStatus); err != nil {
		t.Fatal(err)
	}
	if cleanStatus.ControlFilesDirty || len(cleanStatus.ChangedControlFiles) != 0 {
		t.Fatalf("expected clean control files, got dirty=%t files=%v", cleanStatus.ControlFilesDirty, cleanStatus.ChangedControlFiles)
	}

	// Edit NOTES.md, add PLAN.md, and delete docs/guide.md while keeping repo-a clean.
	if err := os.WriteFile(filepath.Join(created.WorkspacePath, "NOTES.md"), []byte("line 1\nline 2 edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(created.WorkspacePath, "PLAN.md"), []byte("new plan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(created.WorkspacePath, "docs", "guide.md")); err != nil {
		t.Fatal(err)
	}

	// work status --json surfaces control_files_dirty and changed_control_files.
	dirtyStatusJSON, _, err := runV051CLI(t, configPath, runtimes, "status", "ctrl-sess", "--json")
	if err != nil {
		t.Fatalf("dirty status --json failed: %v", err)
	}
	var dirtyStatus sessionStatusOutput
	if err := json.Unmarshal([]byte(dirtyStatusJSON), &dirtyStatus); err != nil {
		t.Fatal(err)
	}
	wantChanged := []string{"NOTES.md", "PLAN.md", "docs/guide.md"}
	if !dirtyStatus.ControlFilesDirty || !slices.Equal(dirtyStatus.ChangedControlFiles, wantChanged) {
		t.Fatalf("dirty status = (dirty=%t, files=%v), want (true, %v)", dirtyStatus.ControlFilesDirty, dirtyStatus.ChangedControlFiles, wantChanged)
	}

	// Text work status surfaces control-files dirty.
	dirtyStatusText, _, err := runV051CLI(t, configPath, runtimes, "status", "ctrl-sess")
	if err != nil {
		t.Fatalf("dirty status text failed: %v", err)
	}
	if !strings.Contains(dirtyStatusText, "control-files dirty") || !strings.Contains(dirtyStatusText, "NOTES.md") {
		t.Fatalf("expected control-files dirty in status text, got:\n%s", dirtyStatusText)
	}

	// work diff --json and text diff include NOTES.md edit, PLAN.md addition, and docs/guide.md deletion.
	diffJSON, _, err := runV051CLI(t, configPath, runtimes, "diff", "ctrl-sess", "--json")
	if err != nil {
		t.Fatalf("work diff --json failed: %v", err)
	}
	var diffMap map[string]repoDiffOutput
	if err := json.Unmarshal([]byte(diffJSON), &diffMap); err != nil {
		t.Fatalf("decode diff JSON: %v\n%s", err, diffJSON)
	}
	cfEntry, ok := diffMap[controlFilesDiffKey]
	if !ok {
		t.Fatalf("expected %q key in diff JSON, got %+v", controlFilesDiffKey, diffMap)
	}
	if !slices.Equal(cfEntry.ChangedControlFiles, wantChanged) {
		t.Fatalf("changed_control_files = %v, want %v", cfEntry.ChangedControlFiles, wantChanged)
	}
	if !strings.Contains(cfEntry.Diff, "+line 2 edited") || !strings.Contains(cfEntry.Diff, "+new plan") || !strings.Contains(cfEntry.Diff, "-original guide") {
		t.Fatalf("unexpected control files diff:\n%s", cfEntry.Diff)
	}

	diffText, _, err := runV051CLI(t, configPath, runtimes, "diff", "ctrl-sess")
	if err != nil {
		t.Fatalf("work diff text failed: %v", err)
	}
	if !strings.Contains(diffText, "=== control-files ===") || !strings.Contains(diffText, "+line 2 edited") {
		t.Fatalf("unexpected text diff output:\n%s", diffText)
	}

	// Non-force work rm MUST block with exit 7 (dirty_worktree).
	_, _, rmErr := runV051CLI(t, configPath, runtimes, "rm", "ctrl-sess")
	if rmErr == nil {
		t.Fatal("expected work rm to refuse removing session with modified control files")
	}
	if code := ExitCodeForError(rmErr); code != ExitPolicyRefused {
		t.Fatalf("work rm exit code = %d, want %d (err=%v)", code, ExitPolicyRefused, rmErr)
	}
	if errCode := ErrorCodeForError(rmErr); errCode != ErrCodeDirtyWorktree {
		t.Fatalf("work rm error code = %q, want %q (err=%v)", errCode, ErrCodeDirtyWorktree, rmErr)
	}
	if !strings.Contains(rmErr.Error(), "NOTES.md") {
		t.Fatalf("expected NOTES.md in rm refusal error, got: %v", rmErr)
	}

	// --force removes it cleanly.
	if _, forceErrOut, err := runV051CLI(t, configPath, runtimes, "rm", "ctrl-sess", "--force"); err != nil {
		t.Fatalf("work rm --force failed: %v\nstderr: %s", err, forceErrOut)
	}
}

func TestV051G3SnapshotRestorePostSnapshotAttachedRepos(t *testing.T) {
	configPath, _, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	wsRoot := filepath.Join(t.TempDir(), "snap-ws")
	if err := os.MkdirAll(wsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))
	initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-b"))

	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "snap-sess", "--workspace", wsRoot, "--repos", "repo-a", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatal(err)
	}

	repoAReadme := filepath.Join(created.WorkspacePath, "repo-a", "README.md")
	origReadme, err := os.ReadFile(filepath.Clean(repoAReadme))
	if err != nil {
		t.Fatal(err)
	}

	// Save snapshot when only repo-a is attached.
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "snapshot", "save", "snap-sess", "snap1"); err != nil {
		t.Fatalf("snapshot save failed: %v\nstderr: %s", err, errOut)
	}

	// Modify repo-a and attach repo-b AFTER the snapshot.
	if err := os.WriteFile(repoAReadme, []byte("after snapshot edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "attach", "snap-sess", "repo-b", "--no-deps"); err != nil {
		t.Fatalf("work attach repo-b failed: %v\nstderr: %s", err, errOut)
	}

	repoBDir := filepath.Join(created.WorkspacePath, "repo-b")
	repoBWorkFile := filepath.Join(repoBDir, "post-snap.txt")
	if err := os.WriteFile(repoBWorkFile, []byte("precious repo-b work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repoBReadme := filepath.Join(repoBDir, "README.md")
	repoBOrigReadme, err := os.ReadFile(filepath.Clean(repoBReadme))
	if err != nil {
		t.Fatal(err)
	}

	// Default restore MUST refuse with exit 7 (policy_refused) naming repo-b and --preserve-attached.
	_, _, restoreErr := runV051CLI(t, configPath, runtimes, "snapshot", "restore", "snap-sess", "snap1")
	if restoreErr == nil {
		t.Fatal("expected default snapshot restore to refuse when repo-b was attached after snapshot")
	}
	if code := ExitCodeForError(restoreErr); code != ExitPolicyRefused {
		t.Fatalf("default restore exit code = %d, want %d (err=%v)", code, ExitPolicyRefused, restoreErr)
	}
	if errCode := ErrorCodeForError(restoreErr); errCode != ErrCodePolicyRefused {
		t.Fatalf("default restore error code = %q, want %q (err=%v)", errCode, ErrCodePolicyRefused, restoreErr)
	}
	if !strings.Contains(restoreErr.Error(), "repo-b") || !strings.Contains(restoreErr.Error(), "--preserve-attached") {
		t.Fatalf("expected repo-b and --preserve-attached in refusal error, got: %v", restoreErr)
	}
	// Verify nothing was mutated on refusal.
	if data, err := os.ReadFile(filepath.Clean(repoAReadme)); err != nil || string(data) != "after snapshot edit\n" {
		t.Fatalf("repo-a should remain untouched after refused restore, got %q (err=%v)", string(data), err)
	}
	if data, err := os.ReadFile(filepath.Clean(repoBWorkFile)); err != nil || string(data) != "precious repo-b work\n" {
		t.Fatalf("repo-b file should remain untouched after refused restore, got %q (err=%v)", string(data), err)
	}

	// Restore with --preserve-attached restores repo-a while keeping repo-b files AND .git 100% intact.
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "snapshot", "restore", "snap-sess", "snap1", "--preserve-attached"); err != nil {
		t.Fatalf("snapshot restore --preserve-attached failed: %v\nstderr: %s", err, errOut)
	}
	if data, err := os.ReadFile(filepath.Clean(repoAReadme)); err != nil || string(data) != string(origReadme) {
		t.Fatalf("expected repo-a/README.md restored to %q, got %q (err=%v)", string(origReadme), string(data), err)
	}
	if data, err := os.ReadFile(filepath.Clean(repoBWorkFile)); err != nil || string(data) != "precious repo-b work\n" {
		t.Fatalf("expected repo-b/post-snap.txt preserved intact, got %q (err=%v)", string(data), err)
	}
	if data, err := os.ReadFile(filepath.Clean(repoBReadme)); err != nil || string(data) != string(repoBOrigReadme) {
		t.Fatalf("expected repo-b/README.md preserved intact, got %q (err=%v)", string(data), err)
	}
	if !isGitRepoDir(repoBDir) {
		t.Fatalf("expected repo-b/.git to remain intact")
	}
	if _, gitErr := runGit(context.Background(), repoBDir, "status", "--porcelain"); gitErr != nil {
		t.Fatalf("expected git status in preserved repo-b to succeed: %v", gitErr)
	}

	// Also verify --force restores repo-a while preserving repo-b intact.
	if err := os.WriteFile(repoAReadme, []byte("second edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "snapshot", "restore", "snap-sess", "snap1", "--force"); err != nil {
		t.Fatalf("snapshot restore --force failed: %v\nstderr: %s", err, errOut)
	}
	if data, err := os.ReadFile(filepath.Clean(repoAReadme)); err != nil || string(data) != string(origReadme) {
		t.Fatalf("expected repo-a/README.md restored under --force, got %q (err=%v)", string(data), err)
	}
	if data, err := os.ReadFile(filepath.Clean(repoBWorkFile)); err != nil || string(data) != "precious repo-b work\n" {
		t.Fatalf("expected repo-b/post-snap.txt preserved intact under --force, got %q (err=%v)", string(data), err)
	}
}

func TestV051G3CorruptedGitStatusFailsClosed(t *testing.T) {
	configPath, _, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	repoDir := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "corrupt-repo"))
	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "corrupt-sess", "--workspace", repoDir, "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatal(err)
	}

	// Corrupt .git worktree pointer so git status fails.
	gitFile := filepath.Join(created.WorkspacePath, ".git")
	if err := os.WriteFile(gitFile, []byte("gitdir: /nonexistent/corrupted/worktree\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// work status --json must report status="unknown" and non-empty inspection_error.
	statusJSON, _, err := runV051CLI(t, configPath, runtimes, "status", "corrupt-sess", "--json")
	if err != nil {
		t.Fatalf("work status --json failed: %v", err)
	}
	var st sessionStatusOutput
	if err := json.Unmarshal([]byte(statusJSON), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Repos) != 1 {
		t.Fatalf("expected 1 repo in status, got %+v", st.Repos)
	}
	if st.Repos[0].Status != repoStatusUnknown || strings.TrimSpace(st.Repos[0].InspectionError) == "" {
		t.Fatalf("expected status=%q with inspection_error, got %+v", repoStatusUnknown, st.Repos[0])
	}

	// Text work status must report unknown (never clean).
	statusText, _, err := runV051CLI(t, configPath, runtimes, "status", "corrupt-sess")
	if err != nil {
		t.Fatalf("work status text failed: %v", err)
	}
	if !strings.Contains(statusText, "unknown (") || strings.Contains(statusText, " clean\n") {
		t.Fatalf("expected unknown status in text output, got:\n%s", statusText)
	}

	// work rm without --force MUST fail closed with exit 7 (dirty_worktree).
	_, _, rmErr := runV051CLI(t, configPath, runtimes, "rm", "corrupt-sess")
	if rmErr == nil {
		t.Fatal("expected work rm to fail closed when git status inspection fails")
	}
	if code := ExitCodeForError(rmErr); code != ExitPolicyRefused {
		t.Fatalf("work rm exit code = %d, want %d (err=%v)", code, ExitPolicyRefused, rmErr)
	}
	if errCode := ErrorCodeForError(rmErr); errCode != ErrCodeDirtyWorktree {
		t.Fatalf("work rm error code = %q, want %q (err=%v)", errCode, ErrCodeDirtyWorktree, rmErr)
	}
	if !strings.Contains(rmErr.Error(), "corrupt-repo") {
		t.Fatalf("expected repo name in rm error, got: %v", rmErr)
	}
	if _, statErr := os.Stat(created.WorkspacePath); statErr != nil {
		t.Fatalf("workspace should still exist after refused rm: %v", statErr)
	}

	// work rm --force still succeeds.
	if _, forceErrOut, err := runV051CLI(t, configPath, runtimes, "rm", "corrupt-sess", "--force"); err != nil {
		t.Fatalf("work rm --force failed: %v\nstderr: %s", err, forceErrOut)
	}
}

func TestV051G3ReuseFlagMismatchConflict(t *testing.T) {
	configPath, _, rt := initTestConfigAndFakeRuntime(t)
	appleRT := newFakeRuntime()
	appleRT.name = runtimeApple
	runtimes := map[string]containerRuntime{
		runtimeDocker: rt,
		runtimeApple:  appleRT,
	}

	repoA := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "repo-a"))
	repoB := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "repo-b"))

	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "reuse-sess", "--workspace", repoA, "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatal(err)
	}

	// Compatible reuse without extra flags and with matching flags both succeed.
	reuseOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "reuse-sess", "--if-exists", "reuse", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("compatible reuse without flags failed: %v\nstderr: %s", err, errOut)
	}
	var reused sessionJSONOutput
	if err := json.Unmarshal([]byte(reuseOut), &reused); err != nil {
		t.Fatal(err)
	}
	if reused.ID != created.ID {
		t.Fatalf("reused ID = %s, want %s", reused.ID, created.ID)
	}

	if _, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "reuse-sess",
		"--workspace", repoA,
		"--profile", "trusted",
		"--isolation", "worktree",
		"--runtime", "docker",
		"--if-exists", "reuse",
		"--detach", "--json",
	); err != nil {
		t.Fatalf("compatible reuse with matching flags failed: %v\nstderr: %s", err, errOut)
	}

	// Each mismatched explicit flag must return exit 4 (conflict) naming the mismatched field.
	cases := []struct {
		name      string
		args      []string
		wantField string
	}{
		{
			name:      "mismatched workspace",
			args:      []string{"--workspace", repoB},
			wantField: "workspace",
		},
		{
			name:      "mismatched profile",
			args:      []string{"--profile", "restricted"},
			wantField: "profile",
		},
		{
			name:      "mismatched isolation",
			args:      []string{"--isolation", "private"},
			wantField: "isolation",
		},
		{
			name:      "mismatched offline",
			args:      []string{"--offline"},
			wantField: "offline",
		},
		{
			name:      "mismatched runtime",
			args:      []string{"--runtime", "apple"},
			wantField: "runtime",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"on", "reuse-sess", "--if-exists", "reuse", "--detach", "--json"}, tc.args...)
			_, _, reuseErr := runV051CLI(t, configPath, runtimes, args...)
			if reuseErr == nil {
				t.Fatalf("expected conflict error for %s, got nil", tc.name)
			}
			if code := ExitCodeForError(reuseErr); code != ExitConflict {
				t.Fatalf("exit code = %d, want %d (err=%v)", code, ExitConflict, reuseErr)
			}
			if errCode := ErrorCodeForError(reuseErr); errCode != ErrCodeConflict {
				t.Fatalf("error code = %q, want %q (err=%v)", errCode, ErrCodeConflict, reuseErr)
			}
			if !strings.Contains(reuseErr.Error(), tc.wantField) {
				t.Fatalf("expected error to name %q, got: %v", tc.wantField, reuseErr)
			}
		})
	}

	// Explicit --offline=false against an offline session must also conflict.
	if _, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "offline-sess", "--workspace", repoA, "--offline", "--no-deps", "--detach", "--json",
	); err != nil {
		t.Fatalf("create offline session failed: %v\nstderr: %s", err, errOut)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "offline-sess", "--if-exists", "reuse", "--detach", "--json",
	); err != nil {
		t.Fatalf("reuse offline session without --offline flag should succeed: %v\nstderr: %s", err, errOut)
	}
	_, _, offlineFalseErr := runV051CLI(t, configPath, runtimes,
		"on", "offline-sess", "--offline=false", "--if-exists", "reuse", "--detach", "--json",
	)
	if ExitCodeForError(offlineFalseErr) != ExitConflict || !strings.Contains(offlineFalseErr.Error(), "offline") {
		t.Fatalf("expected exit 4 offline conflict for --offline=false, got: %v", offlineFalseErr)
	}
}

func TestV051G3AttachRollbackOnHookFailure(t *testing.T) {
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	wsRoot := filepath.Join(t.TempDir(), "attach-rollback-ws")
	if err := os.MkdirAll(wsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))
	repoB := initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-b"))
	if err := os.WriteFile(filepath.Join(repoB, "work.toml"), []byte("[hooks]\non_attach = [\"echo attach-repo-b\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := runV051CLI(t, configPath, runtimes, "trust", repoB); err != nil {
		t.Fatalf("work trust repo-b failed: %v\nstderr: %s", err, errOut)
	}

	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "attach-rb-sess", "--workspace", wsRoot, "--repos", "repo-a", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut)
	}
	var created sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &created); err != nil {
		t.Fatal(err)
	}

	// Force the on_attach hook to fail on first attempt.
	failHook := true
	hookExecs := 0
	rt.execHandler = func(spec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		if slices.Contains(spec.Command, "echo attach-repo-b") {
			hookExecs++
			if failHook {
				return errors.New("simulated on_attach hook failure")
			}
		}
		return nil
	}

	_, _, attachErr := runV051CLI(t, configPath, runtimes, "attach", "attach-rb-sess", "repo-b", "--no-deps")
	if attachErr == nil {
		t.Fatal("expected work attach to fail when on_attach hook fails")
	}
	if code := ExitCodeForError(attachErr); code != ExitPrepFailed {
		t.Fatalf("attach hook failure exit code = %d, want %d (err=%v)", code, ExitPrepFailed, attachErr)
	}

	// Verify rollback: repo-b worktree removed from disk, SQLite unchanged, no repo.attached event, manifest unchanged.
	repoBWorktree := filepath.Join(created.WorkspacePath, "repo-b")
	if _, statErr := os.Stat(repoBWorktree); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected repo-b worktree to be rolled back on disk, stat err=%v", statErr)
	}

	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	session, err := store.getSession(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(session.AttachedRepos) != 1 || session.AttachedRepos[0].Name != "repo-a" {
		t.Fatalf("expected SQLite attached_repos to remain [repo-a], got %+v", session.AttachedRepos)
	}
	events, err := store.listEvents(context.Background(), created.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Type == eventRepoAttached && ev.Payload["repo"] == "repo-b" {
			t.Fatalf("expected zero repo.attached events for rolled-back repo-b, found %+v", ev)
		}
	}

	// Allow the hook to succeed and retry `work attach`: must cleanly attach + run hook + persist + emit event!
	failHook = false
	if _, retryErrOut, err := runV051CLI(t, configPath, runtimes, "attach", "attach-rb-sess", "repo-b", "--no-deps"); err != nil {
		t.Fatalf("retry work attach repo-b failed: %v\nstderr: %s", err, retryErrOut)
	}
	if hookExecs != 2 {
		t.Fatalf("expected on_attach hook to run on both attempt and retry (2 times), got %d", hookExecs)
	}
	if _, statErr := os.Stat(repoBWorktree); statErr != nil {
		t.Fatalf("expected repo-b worktree on disk after retry: %v", statErr)
	}
	session, err = store.getSession(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(session.AttachedRepos) != 2 || session.AttachedRepos[1].Name != "repo-b" {
		t.Fatalf("expected SQLite attached_repos [repo-a, repo-b] after retry, got %+v", session.AttachedRepos)
	}
	events, err = store.listEvents(context.Background(), created.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	attachedEvents := 0
	for _, ev := range events {
		if ev.Type == eventRepoAttached && ev.Payload["repo"] == "repo-b" {
			attachedEvents++
		}
	}
	if attachedEvents != 1 {
		t.Fatalf("expected 1 repo.attached event for repo-b after retry, got %d", attachedEvents)
	}
}

func TestV051G3ControlSpoolAttachRollbackOnHookFailure(t *testing.T) {
	rt := newSyncTestRuntime()
	configPath, stateRoot, wsRoot, session, spec := createWorkspaceSessionForControlTest(
		t, rt, []string{"alpha", "beta", "gamma", "delta", "epsilon"},
	)

	betaDir := filepath.Join(wsRoot, "beta")
	if err := os.WriteFile(filepath.Join(betaDir, "work.toml"), []byte("[hooks]\non_attach = [\"echo spool-beta\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := runV051CLI(t, configPath, map[string]containerRuntime{runtimeDocker: rt}, "trust", betaDir); err != nil {
		t.Fatalf("work trust beta failed: %v\nstderr: %s", err, errOut)
	}

	failHook := true
	rt.execHandler = func(execSpec containerExecSpec, _ io.Reader, _, _ io.Writer) error {
		if slices.Contains(execSpec.Command, "echo spool-beta") && failHook {
			return errors.New("simulated control-spool hook failure")
		}
		return nil
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	app := newTestAppWithFakes(&bytes.Buffer{}, &bytes.Buffer{}, map[string]containerRuntime{runtimeDocker: rt}, nil)
	watcher, err := startControlSpoolWatcher(context.Background(), app, cfg, store, rt, session)
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Stop()

	ctrlMount, _ := findMountByTarget(spec.Mounts, containerControlMountDir)
	manifestMount, _ := findMountByTarget(spec.Mounts, containerManifestMountDir)
	helperPath := filepath.Join(manifestMount.Source, controlAttachHelperFileName)

	// First control-spool attach fails in on_attach hook -> must roll back disk, DB, and events.
	_, stderr, err := runWorkAttachHelper(context.Background(), helperPath, ctrlMount.Source, "beta")
	if err == nil {
		t.Fatal("expected control-spool attach to fail when on_attach hook fails")
	}
	var errResp controlResponse
	if unmarshalErr := json.Unmarshal([]byte(stderr), &errResp); unmarshalErr != nil {
		t.Fatalf("decode stderr: %v\n%s", unmarshalErr, stderr)
	}
	if errResp.OK {
		t.Fatalf("expected ok=false response, got %+v", errResp)
	}

	betaWorktree := filepath.Join(session.RepoPath, "beta")
	if _, statErr := os.Stat(betaWorktree); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("expected beta worktree rolled back on disk, stat err=%v", statErr)
	}
	reloaded, err := store.getSession(context.Background(), session.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reloaded.AttachedRepos {
		if r.Name == "beta" {
			t.Fatalf("expected beta rolled back from SQLite, got %+v", reloaded.AttachedRepos)
		}
	}
	events, err := store.listEvents(context.Background(), session.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Type == eventRepoAttached && ev.Payload["repo"] == "beta" {
			t.Fatalf("expected zero repo.attached events for rolled-back beta, got %+v", ev)
		}
	}

	// Retry once hook succeeds -> attaches cleanly, persists to DB, and emits event.
	failHook = false
	stdout, stderr, err := runWorkAttachHelper(context.Background(), helperPath, ctrlMount.Source, "beta")
	if err != nil {
		t.Fatalf("retry control-spool attach beta failed: %v\nstdout=%s\nstderr=%s", err, stdout, stderr)
	}
	var okResp controlResponse
	if unmarshalErr := json.Unmarshal([]byte(stdout), &okResp); unmarshalErr != nil {
		t.Fatalf("decode stdout: %v\n%s", unmarshalErr, stdout)
	}
	if !okResp.OK || !slices.Equal(okResp.Attached, []string{"beta"}) {
		t.Fatalf("unexpected retry response: %+v", okResp)
	}
	if _, statErr := os.Stat(betaWorktree); statErr != nil {
		t.Fatalf("expected beta worktree on disk after retry: %v", statErr)
	}
	events, err = store.listEvents(context.Background(), session.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	betaEvents := 0
	for _, ev := range events {
		if ev.Type == eventRepoAttached && ev.Payload["repo"] == "beta" {
			betaEvents++
		}
	}
	if betaEvents != 1 {
		t.Fatalf("expected 1 repo.attached event for beta after retry, got %d", betaEvents)
	}
}

func TestV051ForkPreservesControlFilesManifest(t *testing.T) {
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	wsRoot := filepath.Join(t.TempDir(), "fork-control-ws")
	if err := os.MkdirAll(wsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "NOTES.md"), []byte("baseline\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	initTestGitRepoAt(t, filepath.Join(wsRoot, "repo-a"))

	onOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"on", "fork-src", "--workspace", wsRoot, "--repos", "repo-a", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("work on failed: %v\nstderr: %s", err, errOut)
	}
	var src sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &src); err != nil {
		t.Fatalf("decode src JSON: %v\n%s", err, onOut)
	}

	// Edit NOTES.md inside source session.
	if err := os.WriteFile(filepath.Join(src.WorkspacePath, "NOTES.md"), []byte("edited in src\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Clean fork gets fresh control-files.json matching clean NOTES.md.
	cleanOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"fork", "fork-src", "fork-clean", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("clean fork failed: %v\nstderr: %s", err, errOut)
	}
	var cleanFork sessionJSONOutput
	if err := json.Unmarshal([]byte(cleanOut), &cleanFork); err != nil {
		t.Fatalf("decode clean fork JSON: %v\n%s", err, cleanOut)
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()
	cleanRec, err := store.getSession(context.Background(), cleanFork.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, err := readWorkspaceControlFilesManifest(sessionDirForRecord(stateRoot, cleanRec)); err != nil || !found {
		t.Fatalf("expected control-files.json on clean fork, found=%t err=%v", found, err)
	}
	cleanChanges, err := inspectWorkspaceControlFileChanges(sessionDirForRecord(stateRoot, cleanRec), cleanRec)
	if err != nil {
		t.Fatal(err)
	}
	if cleanChanges.Dirty() {
		t.Fatalf("expected clean fork control files to be clean, got %+v", cleanChanges)
	}

	// 2. Dirty fork preserves src's baseline control-files.json so the copied NOTES.md edit stays dirty.
	dirtyOut, errOut, err := runV051CLI(t, configPath, runtimes,
		"fork", "fork-src", "fork-dirty", "--dirty", "--no-deps", "--detach", "--json",
	)
	if err != nil {
		t.Fatalf("dirty fork failed: %v\nstderr: %s", err, errOut)
	}
	var dirtyFork sessionJSONOutput
	if err := json.Unmarshal([]byte(dirtyOut), &dirtyFork); err != nil {
		t.Fatalf("decode dirty fork JSON: %v\n%s", err, dirtyOut)
	}
	dirtyRec, err := store.getSession(context.Background(), dirtyFork.ID)
	if err != nil {
		t.Fatal(err)
	}
	dirtyChanges, err := inspectWorkspaceControlFileChanges(sessionDirForRecord(stateRoot, dirtyRec), dirtyRec)
	if err != nil {
		t.Fatal(err)
	}
	if !dirtyChanges.Dirty() || !slices.Contains(dirtyChanges.Modified, "NOTES.md") {
		t.Fatalf("expected dirty fork to report modified NOTES.md, got %+v", dirtyChanges)
	}
}
