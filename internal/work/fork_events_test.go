package work

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func runForkTestCmd(t *testing.T, rt *fakeRuntime, remoteFn remoteRunnerFunc, args ...string) (string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{
		runtimeDocker: rt,
		runtimeApple:  rt,
	}, remoteFn)
	cmd := app.buildRootCommand()
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestWorkForkCleanWorktreeAndPrivateIsolation(t *testing.T) {
	for _, isoMode := range []string{isolationWorktree, isolationPrivate} {
		t.Run(isoMode, func(t *testing.T) {
			configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
			repo := initTestGitRepo(t)

			// Create source session with profile, offline, ports, owner, labels, and isolation.
			onOut, err := runForkTestCmd(t, rt, nil,
				"--config", configPath,
				"on", "src-session",
				"--workspace", repo,
				"--isolation", isoMode,
				"--profile", "restricted",
				"--offline",
				"--owner", "alice",
				"--label", "team=core",
				"--label", "stage=dev",
				"--port", "web:3000",
				"--mount-path", "/custom/proj",
				"--no-deps",
				"--json",
			)
			if err != nil {
				t.Fatalf("work on src-session failed: %v", err)
			}
			var srcJSON sessionJSONOutput
			if err := json.Unmarshal([]byte(onOut), &srcJSON); err != nil {
				t.Fatalf("decode src JSON: %v\nraw: %s", err, onOut)
			}

			// Make a new commit inside SRC plus uncommitted tracked & untracked changes.
			commitFileInRepo(t, srcJSON.WorkspacePath, "committed-in-src.txt", "from-src-commit\n", "commit inside src")
			srcHead, err := gitResolveCommit(context.Background(), srcJSON.WorkspacePath, "HEAD")
			if err != nil {
				t.Fatalf("resolve src HEAD: %v", err)
			}
			if err := os.WriteFile(filepath.Join(srcJSON.WorkspacePath, "committed-in-src.txt"), []byte("uncommitted-edit\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(srcJSON.WorkspacePath, "untracked-in-src.txt"), []byte("untracked\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			// Fork cleanly (no --dirty) with explicit branch, owner override, label override.
			forkOut, err := runForkTestCmd(t, rt, nil,
				"--config", configPath,
				"fork", "src-session", "child-clean",
				"--branch", "feat/forked-clean",
				"--owner", "bob",
				"--label", "stage=exp",
				"--no-deps",
				"--json",
			)
			if err != nil {
				t.Fatalf("work fork clean failed: %v", err)
			}
			var childJSON forkSessionJSONOutput
			if err := json.Unmarshal([]byte(forkOut), &childJSON); err != nil {
				t.Fatalf("decode fork JSON: %v\nraw: %s", err, forkOut)
			}

			if childJSON.Name != "child-clean" {
				t.Fatalf("child name = %q, want child-clean", childJSON.Name)
			}
			if childJSON.SourceSessionID != srcJSON.ID || childJSON.SourceSessionName != "src-session" {
				t.Fatalf("fork source metadata = (%q, %q), want (%q, src-session)", childJSON.SourceSessionID, childJSON.SourceSessionName, srcJSON.ID)
			}
			if childJSON.Dirty {
				t.Fatal("expected dirty=false in clean fork output")
			}
			if childJSON.IsolationMode != isoMode {
				t.Fatalf("isolation_mode = %q, want %q", childJSON.IsolationMode, isoMode)
			}
			if childJSON.WorkspaceMode != srcJSON.WorkspaceMode {
				t.Fatalf("workspace_mode = %q, want %q", childJSON.WorkspaceMode, srcJSON.WorkspaceMode)
			}
			if childJSON.Profile != "restricted" || !childJSON.Offline {
				t.Fatalf("preserved profile/offline = (%q, %t), want (restricted, true)", childJSON.Profile, childJSON.Offline)
			}
			if childJSON.ContainerPath != "/custom/proj" || childJSON.ContainerHome != srcJSON.ContainerHome {
				t.Fatalf("preserved container paths = (%q, %q), want (/custom/proj, %q)", childJSON.ContainerPath, childJSON.ContainerHome, srcJSON.ContainerHome)
			}
			if childJSON.Runtime != srcJSON.Runtime || childJSON.Image != srcJSON.Image {
				t.Fatalf("preserved runtime/image = (%q, %q), want (%q, %q)", childJSON.Runtime, childJSON.Image, srcJSON.Runtime, srcJSON.Image)
			}
			if childJSON.Branch != "feat/forked-clean" || childJSON.BaseCommit != srcHead {
				t.Fatalf("branch/base = (%q, %q), want (feat/forked-clean, %q)", childJSON.Branch, childJSON.BaseCommit, srcHead)
			}
			if childJSON.Owner != "bob" || childJSON.Labels["team"] != "core" || childJSON.Labels["stage"] != "exp" {
				t.Fatalf("owner/labels = (%q, %+v)", childJSON.Owner, childJSON.Labels)
			}
			if len(childJSON.Ports) != 1 || childJSON.Ports[0].Name != "web" || childJSON.Ports[0].ContainerPort != 3000 {
				t.Fatalf("preserved ports = %+v, want web:3000", childJSON.Ports)
			}

			// Verify child HEAD matches SRC's latest commit and working tree is clean (excludes SRC uncommitted edits).
			childHead, err := gitResolveCommit(context.Background(), childJSON.WorkspacePath, "HEAD")
			if err != nil {
				t.Fatalf("resolve child HEAD: %v", err)
			}
			if childHead != srcHead {
				t.Fatalf("child HEAD = %q, want %q", childHead, srcHead)
			}
			data, err := os.ReadFile(filepath.Join(childJSON.WorkspacePath, "committed-in-src.txt"))
			if err != nil {
				t.Fatalf("read committed-in-src.txt in child: %v", err)
			}
			if string(data) != "from-src-commit\n" {
				t.Fatalf("child committed-in-src.txt = %q, want committed content (not dirty edit)", string(data))
			}
			if _, err := os.Stat(filepath.Join(childJSON.WorkspacePath, "untracked-in-src.txt")); !os.IsNotExist(err) {
				t.Fatalf("clean fork should not contain untracked file from SRC; stat err = %v", err)
			}

			// Verify /run/work/session.json and workspace mounts on forked container.
			lastSpec := rt.startedSpecs[len(rt.startedSpecs)-1]
			wsMount, wsOK := findMountByTarget(lastSpec.Mounts, childJSON.ContainerPath)
			if !wsOK || wsMount.Source != childJSON.WorkspacePath {
				t.Fatalf("expected workspace mount %s -> %s, got %+v", childJSON.WorkspacePath, childJSON.ContainerPath, wsMount)
			}
			manifestMount, ok := findMountByTarget(lastSpec.Mounts, containerManifestMountDir)
			if !ok || !manifestMount.ReadOnly {
				t.Fatalf("expected read-only %s mount on forked container, got %+v", containerManifestMountDir, manifestMount)
			}
			manifest := readManifestFromFile(t, filepath.Join(manifestMount.Source, sessionManifestFileName))
			if manifest.SessionID != childJSON.ID || manifest.Name != "child-clean" || manifest.IsolationMode != isoMode {
				t.Fatalf("unexpected forked manifest: %+v", manifest)
			}

			// Verify ports.json was copied into child session dir.
			store, err := openStateStore(stateRoot)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.close() }()
			childRec, err := store.getSession(context.Background(), childJSON.ID)
			if err != nil {
				t.Fatal(err)
			}
			copiedPorts, err := loadSessionPorts(sessionDirForRecord(stateRoot, childRec))
			if err != nil || len(copiedPorts) != 1 || copiedPorts[0].ContainerPort != 3000 {
				t.Fatalf("copied ports.json = %+v, err = %v", copiedPorts, err)
			}

			// Reject duplicate NEW name.
			if _, err := runForkTestCmd(t, rt, nil,
				"--config", configPath,
				"fork", "src-session", "child-clean",
				"--detach",
			); err == nil || !strings.Contains(err.Error(), "already exists") {
				t.Fatalf("expected duplicate name rejection, got err=%v", err)
			}

			// Verify session.forked event was recorded with source_session_id and dirty=false.
			events, err := store.listEvents(context.Background(), childJSON.ID, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(events) != 1 || events[0].Type != eventSessionForked {
				t.Fatalf("child events = %+v, want single session.forked", events)
			}
			if events[0].Payload["source_session_id"] != srcJSON.ID || events[0].Payload["dirty"] != false {
				t.Fatalf("session.forked payload = %+v", events[0].Payload)
			}
		})
	}
}

func TestWorkForkDirtyPreservesEditsStagedIndexDepsAndIsolatesSource(t *testing.T) {
	for _, isoMode := range []string{isolationWorktree, isolationPrivate} {
		t.Run(isoMode, func(t *testing.T) {
			configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
			repo := initTestGitRepo(t)
			commitFileInRepo(t, repo, "tracked.txt", "v1\n", "add tracked")
			commitFileInRepo(t, repo, "to-delete.txt", "bye\n", "add deletable")

			onOut, err := runForkTestCmd(t, rt, nil,
				"--config", configPath,
				"on", "dirty-src",
				"--workspace", repo,
				"--isolation", isoMode,
				"--no-deps",
				"--json",
			)
			if err != nil {
				t.Fatalf("work on dirty-src failed: %v", err)
			}
			var srcJSON sessionJSONOutput
			if err := json.Unmarshal([]byte(onOut), &srcJSON); err != nil {
				t.Fatal(err)
			}

			// Commit inside SRC so HEAD advances past host repo.
			commitFileInRepo(t, srcJSON.WorkspacePath, "src-only.txt", "committed\n", "src commit")
			srcHead, err := gitResolveCommit(context.Background(), srcJSON.WorkspacePath, "HEAD")
			if err != nil {
				t.Fatal(err)
			}

			// Stage a modification to tracked.txt, then edit it again in working tree (MM).
			if err := os.WriteFile(filepath.Join(srcJSON.WorkspacePath, "tracked.txt"), []byte("v2-staged\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := runGit(context.Background(), srcJSON.WorkspacePath, "add", "tracked.txt"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(srcJSON.WorkspacePath, "tracked.txt"), []byte("v3-working\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			// Stage a brand-new file (A ).
			if err := os.WriteFile(filepath.Join(srcJSON.WorkspacePath, "staged-new.txt"), []byte("brand-new-staged\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := runGit(context.Background(), srcJSON.WorkspacePath, "add", "staged-new.txt"); err != nil {
				t.Fatal(err)
			}

			// Delete a tracked file in working tree ( D).
			if err := os.Remove(filepath.Join(srcJSON.WorkspacePath, "to-delete.txt")); err != nil {
				t.Fatal(err)
			}

			// Add untracked file and cached node_modules + .venv.
			if err := os.WriteFile(filepath.Join(srcJSON.WorkspacePath, "untracked.txt"), []byte("untracked-val\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(srcJSON.WorkspacePath, "node_modules", "pkg"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(srcJSON.WorkspacePath, "node_modules", "pkg", "index.js"), []byte("module.exports = 1;\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(srcJSON.WorkspacePath, ".venv", "bin"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(srcJSON.WorkspacePath, ".venv", "bin", "python"), []byte("#!/bin/sh\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			forkOut, err := runForkTestCmd(t, rt, nil,
				"--config", configPath,
				"fork", "dirty-src", "dirty-child",
				"--dirty",
				"--json",
			)
			if err != nil {
				t.Fatalf("work fork --dirty failed: %v", err)
			}
			var childJSON forkSessionJSONOutput
			if err := json.Unmarshal([]byte(forkOut), &childJSON); err != nil {
				t.Fatal(err)
			}
			if !childJSON.Dirty {
				t.Fatal("expected dirty=true in fork JSON output")
			}

			// Verify child has its own branch at SRC's HEAD.
			childHead, err := gitResolveCommit(context.Background(), childJSON.WorkspacePath, "HEAD")
			if err != nil {
				t.Fatal(err)
			}
			if childHead != srcHead {
				t.Fatalf("child HEAD = %q, want %q", childHead, srcHead)
			}
			childBranch, err := runGit(context.Background(), childJSON.WorkspacePath, "branch", "--show-current")
			if err != nil {
				t.Fatal(err)
			}
			if childBranch == srcJSON.Branch || childBranch != childJSON.Branch {
				t.Fatalf("child branch = %q (src=%q, expected=%q)", childBranch, srcJSON.Branch, childJSON.Branch)
			}

			// Verify staged diff matches SRC's staged changes.
			cachedDiff, err := runGit(context.Background(), childJSON.WorkspacePath, "diff", "--cached")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(cachedDiff, "+v2-staged") || !strings.Contains(cachedDiff, "+brand-new-staged") {
				t.Fatalf("child staged diff missing expected changes:\n%s", cachedDiff)
			}

			// Verify working-tree edits, deletion, untracked file, node_modules, and .venv.
			gotTracked, err := os.ReadFile(filepath.Join(childJSON.WorkspacePath, "tracked.txt"))
			if err != nil || string(gotTracked) != "v3-working\n" {
				t.Fatalf("child tracked.txt = %q, err=%v", string(gotTracked), err)
			}
			if _, err := os.Stat(filepath.Join(childJSON.WorkspacePath, "to-delete.txt")); !os.IsNotExist(err) {
				t.Fatalf("deleted tracked file should remain deleted in dirty fork, err=%v", err)
			}
			gotUntracked, err := os.ReadFile(filepath.Join(childJSON.WorkspacePath, "untracked.txt"))
			if err != nil || string(gotUntracked) != "untracked-val\n" {
				t.Fatalf("child untracked.txt = %q, err=%v", string(gotUntracked), err)
			}
			gotDep, err := os.ReadFile(filepath.Join(childJSON.WorkspacePath, "node_modules", "pkg", "index.js"))
			if err != nil || string(gotDep) != "module.exports = 1;\n" {
				t.Fatalf("child node_modules file = %q, err=%v", string(gotDep), err)
			}
			if _, err := os.Stat(filepath.Join(childJSON.WorkspacePath, ".venv", "bin", "python")); err != nil {
				t.Fatalf("child .venv missing: %v", err)
			}

			// Mutate child files & commit in child: SRC must remain completely untouched!
			if err := os.WriteFile(filepath.Join(childJSON.WorkspacePath, "tracked.txt"), []byte("child-only-mutation\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(childJSON.WorkspacePath, "untracked.txt"), []byte("child-mutated-untracked\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(childJSON.WorkspacePath, "node_modules", "pkg", "index.js"), []byte("module.exports = 2;\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			commitFileInRepo(t, childJSON.WorkspacePath, "child-commit.txt", "new-commit\n", "commit in child")

			srcTracked, err := os.ReadFile(filepath.Join(srcJSON.WorkspacePath, "tracked.txt"))
			if err != nil || string(srcTracked) != "v3-working\n" {
				t.Fatalf("SRC tracked.txt mutated by child! got %q", string(srcTracked))
			}
			srcUntracked, err := os.ReadFile(filepath.Join(srcJSON.WorkspacePath, "untracked.txt"))
			if err != nil || string(srcUntracked) != "untracked-val\n" {
				t.Fatalf("SRC untracked.txt mutated by child! got %q", string(srcUntracked))
			}
			srcDep, err := os.ReadFile(filepath.Join(srcJSON.WorkspacePath, "node_modules", "pkg", "index.js"))
			if err != nil || string(srcDep) != "module.exports = 1;\n" {
				t.Fatalf("SRC node_modules mutated by child! got %q", string(srcDep))
			}
			srcHeadAfter, err := gitResolveCommit(context.Background(), srcJSON.WorkspacePath, "HEAD")
			if err != nil || srcHeadAfter != srcHead {
				t.Fatalf("SRC HEAD changed from %q to %q", srcHead, srcHeadAfter)
			}

			// Verify session.forked event records dirty=true.
			store, err := openStateStore(stateRoot)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.close() }()
			events, err := store.listEvents(context.Background(), childJSON.ID, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(events) != 1 || events[0].Type != eventSessionForked || events[0].Payload["dirty"] != true {
				t.Fatalf("dirty fork events = %+v", events)
			}
		})
	}
}

func TestWorkForkInteractiveShellAndMultiRepoWorkspace(t *testing.T) {
	configPath, _, rt := initTestConfigAndFakeRuntime(t)

	wsRoot := filepath.Join(t.TempDir(), "mono")
	if err := os.MkdirAll(wsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	initTestGitRepoAt(t, filepath.Join(wsRoot, "api"))
	initTestGitRepoAt(t, filepath.Join(wsRoot, "web"))

	// Create multi-repo workspace session with both repos attached.
	onOut, err := runForkTestCmd(t, rt, nil,
		"--config", configPath,
		"on", "ws-src",
		"--workspace", wsRoot,
		"--workspace-root",
		"--repos", "api,web",
		"--no-deps",
		"--json",
	)
	if err != nil {
		t.Fatalf("work on ws-src failed: %v", err)
	}
	var srcJSON sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &srcJSON); err != nil {
		t.Fatal(err)
	}

	commitFileInRepo(t, filepath.Join(srcJSON.WorkspacePath, "api"), "api-v2.txt", "api\n", "api v2")
	commitFileInRepo(t, filepath.Join(srcJSON.WorkspacePath, "web"), "web-v2.txt", "web\n", "web v2")

	// Fork without --detach or --json: enters interactive shell via rt.Exec.
	execCountBefore := len(rt.execSpecs)
	forkOut, err := runForkTestCmd(t, rt, nil,
		"--config", configPath,
		"fork", "ws-src", "ws-child",
		"--no-deps",
	)
	if err != nil {
		t.Fatalf("interactive fork failed: %v", err)
	}
	if len(rt.execSpecs) != execCountBefore+1 {
		t.Fatalf("expected interactive shell exec call, got %d new execs", len(rt.execSpecs)-execCountBefore)
	}
	lastExec := rt.execSpecs[len(rt.execSpecs)-1]
	if !lastExec.Interactive || len(lastExec.Command) == 0 || lastExec.Command[0] != "/bin/bash" {
		t.Fatalf("unexpected interactive exec spec: %+v", lastExec)
	}
	if !strings.Contains(forkOut, "exec:") {
		t.Fatalf("expected shell output from fake runtime, got %q", forkOut)
	}

	// Verify both repos exist at SRC's latest commits in ws-child.
	pathOut, err := runForkTestCmd(t, rt, nil, "--config", configPath, "path", "ws-child")
	if err != nil {
		t.Fatal(err)
	}
	childWS := strings.TrimSpace(pathOut)
	for _, rel := range []string{"api/api-v2.txt", "web/web-v2.txt"} {
		if _, err := os.Stat(filepath.Join(childWS, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("expected %s in forked workspace: %v", rel, err)
		}
	}
}

func TestWorkEventsLifecycleReplayFilterAndCursorResume(t *testing.T) {
	configPath, _, rt := initTestConfigAndFakeRuntime(t)

	wsRoot := filepath.Join(t.TempDir(), "ws")
	if err := os.MkdirAll(wsRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	initTestGitRepoAt(t, filepath.Join(wsRoot, "api"))
	initTestGitRepoAt(t, filepath.Join(wsRoot, "web"))

	// 1. session.created
	onOut, err := runForkTestCmd(t, rt, nil,
		"--config", configPath,
		"on", "alpha",
		"--workspace", wsRoot,
		"--workspace-root",
		"--repos", "api",
		"--no-deps",
		"--json",
	)
	if err != nil {
		t.Fatalf("work on alpha: %v", err)
	}
	var alpha sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &alpha); err != nil {
		t.Fatal(err)
	}

	// 2. repo.attached
	if _, err := runForkTestCmd(t, rt, nil, "--config", configPath, "attach", "alpha", "web", "--no-deps"); err != nil {
		t.Fatalf("work attach: %v", err)
	}
	// 3. snapshot.saved
	if _, err := runForkTestCmd(t, rt, nil, "--config", configPath, "snapshot", "save", "alpha", "cp1"); err != nil {
		t.Fatalf("work snapshot save: %v", err)
	}
	// 4. snapshot.restored
	if _, err := runForkTestCmd(t, rt, nil, "--config", configPath, "snapshot", "restore", "alpha", "cp1"); err != nil {
		t.Fatalf("work snapshot restore: %v", err)
	}
	// 5. session.forked (creates second session beta)
	if _, err := runForkTestCmd(t, rt, nil, "--config", configPath, "fork", "alpha", "beta", "--no-deps", "--detach"); err != nil {
		t.Fatalf("work fork beta: %v", err)
	}
	// 6. session.stopped
	if _, err := runForkTestCmd(t, rt, nil, "--config", configPath, "stop", "alpha"); err != nil {
		t.Fatalf("work stop alpha: %v", err)
	}
	// 7. session.resumed
	if _, err := runForkTestCmd(t, rt, nil, "--config", configPath, "resume", "alpha", "--", "true"); err != nil {
		t.Fatalf("work resume alpha: %v", err)
	}
	// 8. session.removed
	if _, err := runForkTestCmd(t, rt, nil, "--config", configPath, "rm", "alpha", "--force"); err != nil {
		t.Fatalf("work rm alpha: %v", err)
	}

	// Replay all events in JSON array mode.
	allOut, err := runForkTestCmd(t, rt, nil, "--config", configPath, "events", "--json")
	if err != nil {
		t.Fatalf("work events --json: %v", err)
	}
	var allEvents []sessionEvent
	if err := json.Unmarshal([]byte(allOut), &allEvents); err != nil {
		t.Fatalf("decode events array: %v\nraw: %s", err, allOut)
	}
	wantAllTypes := []string{
		eventSessionCreated,
		eventRepoAttached,
		eventSnapshotSaved,
		eventSnapshotRestored,
		eventSessionForked,
		eventSessionStopped,
		eventSessionResumed,
		eventSessionRemoved,
	}
	gotTypes := make([]string, 0, len(allEvents))
	for _, ev := range allEvents {
		gotTypes = append(gotTypes, ev.Type)
	}
	if !slices.Equal(gotTypes, wantAllTypes) {
		t.Fatalf("all event types = %v, want %v", gotTypes, wantAllTypes)
	}

	// Filter by removed session name "alpha" — must still return all 7 alpha events (excluding beta's fork event).
	alphaOut, err := runForkTestCmd(t, rt, nil, "--config", configPath, "events", "alpha", "--json")
	if err != nil {
		t.Fatalf("work events alpha --json: %v", err)
	}
	var alphaEvents []sessionEvent
	if err := json.Unmarshal([]byte(alphaOut), &alphaEvents); err != nil {
		t.Fatal(err)
	}
	if len(alphaEvents) != 7 {
		t.Fatalf("alpha events len = %d, want 7: %+v", len(alphaEvents), alphaEvents)
	}
	for _, ev := range alphaEvents {
		if ev.SessionID != alpha.ID || ev.SessionName != "alpha" {
			t.Fatalf("unexpected non-alpha event in filtered output: %+v", ev)
		}
	}

	// Filter by active session "beta" — returns only session.forked.
	betaOut, err := runForkTestCmd(t, rt, nil, "--config", configPath, "events", "beta", "--json")
	if err != nil {
		t.Fatalf("work events beta --json: %v", err)
	}
	var betaEvents []sessionEvent
	if err := json.Unmarshal([]byte(betaOut), &betaEvents); err != nil {
		t.Fatal(err)
	}
	if len(betaEvents) != 1 || betaEvents[0].Type != eventSessionForked {
		t.Fatalf("beta events = %+v", betaEvents)
	}

	// Cursor resume with --after and --limit.
	page1Out, err := runForkTestCmd(t, rt, nil, "--config", configPath, "events", "--after", "0", "--limit", "3", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var page1 []sessionEvent
	if err := json.Unmarshal([]byte(page1Out), &page1); err != nil {
		t.Fatal(err)
	}
	if len(page1) != 3 {
		t.Fatalf("page1 len = %d, want 3", len(page1))
	}

	cursor := page1[len(page1)-1].ID
	page2Out, err := runForkTestCmd(t, rt, nil, "--config", configPath, "events", "--after", strconv.FormatInt(cursor, 10), "--json")
	if err != nil {
		t.Fatal(err)
	}
	var page2 []sessionEvent
	if err := json.Unmarshal([]byte(page2Out), &page2); err != nil {
		t.Fatal(err)
	}
	if len(page2) != len(allEvents)-len(page1) {
		t.Fatalf("page2 len = %d, want %d", len(page2), len(allEvents)-len(page1))
	}
	if page2[0].ID <= cursor {
		t.Fatalf("page2 first ID = %d, want > %d", page2[0].ID, cursor)
	}

	// Human-readable table output contains headers and event types.
	tableOut, err := runForkTestCmd(t, rt, nil, "--config", configPath, "events", "beta")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tableOut, "ID") || !strings.Contains(tableOut, "session.forked") || !strings.Contains(tableOut, "beta") {
		t.Fatalf("unexpected human table output:\n%s", tableOut)
	}
}

func TestWorkEventsFollowNDJSONLiveStreamingUnderRace(t *testing.T) {
	configPath, stateRoot, rt := initTestConfigAndFakeRuntime(t)
	store, err := openStateStore(stateRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.close() }()

	// Seed initial event before starting --follow.
	firstID, err := store.appendEvent(context.Background(), "sess-live-1", "live-one", eventSessionCreated, map[string]any{"seq": 1})
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := store.appendEvent(context.Background(), "sess-live-1", "live-one", eventSessionStopped, map[string]any{"seq": 2})
	if err != nil {
		t.Fatal(err)
	}

	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var errBuf bytes.Buffer
	app := &App{
		version: "test",
		stdin:   strings.NewReader(""),
		out:     pw,
		errOut:  &errBuf,
		runtimeFactory: func(_ string) (containerRuntime, error) {
			return rt, nil
		},
	}
	cmd := app.buildRootCommand()
	cmd.SetArgs([]string{
		"--config", configPath,
		"events", "live-one",
		"--after", strconv.FormatInt(firstID, 10),
		"--follow",
		"--json",
	})

	doneCh := make(chan error, 1)
	go func() {
		err := cmd.ExecuteContext(ctx)
		_ = pw.Close()
		doneCh <- err
	}()

	// Read streamed NDJSON lines in a scanner goroutine.
	eventsCh := make(chan sessionEvent, 10)
	scanErrCh := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(pr)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var ev sessionEvent
			if unmarshalErr := json.Unmarshal([]byte(line), &ev); unmarshalErr != nil {
				scanErrCh <- unmarshalErr
				return
			}
			eventsCh <- ev
		}
		scanErrCh <- scanner.Err()
	}()

	// Expect event #2 immediately (since --after firstID skipped #1).
	select {
	case ev := <-eventsCh:
		if ev.ID != secondID || ev.Type != eventSessionStopped {
			t.Fatalf("first streamed event = %+v, want ID=%d type=%s", ev, secondID, eventSessionStopped)
		}
	case err := <-scanErrCh:
		t.Fatalf("scanner exited early: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial backlog event")
	}

	// Concurrently append an event for a different session (should be filtered out)
	// and two more events for live-one (should stream in order without duplicates).
	if _, err := store.appendEvent(context.Background(), "sess-other", "other", eventSessionCreated, nil); err != nil {
		t.Fatal(err)
	}
	thirdID, err := store.appendEvent(context.Background(), "sess-live-1", "live-one", eventSessionResumed, map[string]any{"seq": 3})
	if err != nil {
		t.Fatal(err)
	}
	fourthID, err := store.appendEvent(context.Background(), "sess-live-1", "live-one", eventSessionRemoved, map[string]any{"seq": 4})
	if err != nil {
		t.Fatal(err)
	}

	wantNext := []struct {
		id  int64
		typ string
	}{
		{id: thirdID, typ: eventSessionResumed},
		{id: fourthID, typ: eventSessionRemoved},
	}
	for _, want := range wantNext {
		select {
		case ev := <-eventsCh:
			if ev.ID != want.id || ev.Type != want.typ {
				t.Fatalf("streamed event = %+v, want ID=%d type=%s", ev, want.id, want.typ)
			}
		case err := <-scanErrCh:
			t.Fatalf("scanner error: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for streamed event %s (id=%d)", want.typ, want.id)
		}
	}

	// Cancel context and verify clean shutdown without duplicates.
	cancel()
	if err := <-doneCh; err != nil {
		t.Fatalf("follow command returned error on cancel: %v (stderr=%q)", err, errBuf.String())
	}
	if err := <-scanErrCh; err != nil {
		t.Fatalf("scanner returned error: %v", err)
	}
	select {
	case extra := <-eventsCh:
		t.Fatalf("unexpected duplicate/extra event after stream end: %+v", extra)
	default:
	}
}

func TestWorkForkAndEventsRemoteHostDispatch(t *testing.T) {
	rt := newFakeRuntime()

	t.Run("fork remote json", func(t *testing.T) {
		var gotHost string
		var gotTTY bool
		var gotArgs []string
		remoteFn := func(_ context.Context, host string, allocateTTY bool, args []string, _ io.Reader, stdout io.Writer, _ io.Writer) error {
			gotHost = host
			gotTTY = allocateTTY
			gotArgs = slices.Clone(args)
			_, err := io.WriteString(stdout, `{"id":"fork-1","name":"child","host":"local","source_session_id":"src-1","dirty":true}`+"\n")
			return err
		}

		out, err := runForkTestCmd(t, rt, remoteFn,
			"fork", "src", "child",
			"--dirty",
			"--branch", "feat/x",
			"--owner", "bot",
			"--label", "a=1",
			"--detach",
			"--no-deps",
			"--host", "devbox",
			"--json",
		)
		if err != nil {
			t.Fatalf("remote fork failed: %v", err)
		}
		if gotHost != "devbox" || gotTTY {
			t.Fatalf("remote fork host/tty = (%q, %t), want (devbox, false)", gotHost, gotTTY)
		}
		wantArgs := prependClientProtocolArgs([]string{"fork", "src", "child", "--dirty", "--branch", "feat/x", "--owner", "bot", "--label", "a=1", "--detach", "--no-deps", "--json"})
		if !slices.Equal(gotArgs, wantArgs) {
			t.Fatalf("remote fork args = %v, want %v", gotArgs, wantArgs)
		}
		var decoded forkSessionJSONOutput
		if err := json.Unmarshal([]byte(out), &decoded); err != nil {
			t.Fatalf("decode rewritten fork JSON: %v\nraw: %s", err, out)
		}
		if decoded.Host != "devbox" {
			t.Fatalf("rewritten host = %q, want devbox", decoded.Host)
		}
	})

	t.Run("events remote follow streams live", func(t *testing.T) {
		var gotHost string
		var gotArgs []string
		remoteFn := func(_ context.Context, host string, _ bool, args []string, _ io.Reader, stdout io.Writer, _ io.Writer) error {
			gotHost = host
			gotArgs = slices.Clone(args)
			_, err := io.WriteString(stdout, `{"id":11,"session_id":"s1","session_name":"alpha","type":"session.created","payload":{},"created_at":"2026-12-13T00:00:00Z"}`+"\n")
			return err
		}

		out, err := runForkTestCmd(t, rt, remoteFn,
			"events", "alpha",
			"--after", "10",
			"--limit", "5",
			"--follow",
			"--host", "devbox",
			"--json",
		)
		if err != nil {
			t.Fatalf("remote events --follow failed: %v", err)
		}
		if gotHost != "devbox" {
			t.Fatalf("remote events host = %q, want devbox", gotHost)
		}
		wantArgs := prependClientProtocolArgs([]string{"events", "alpha", "--after", "10", "--limit", "5", "--follow", "--json"})
		if !slices.Equal(gotArgs, wantArgs) {
			t.Fatalf("remote events args = %v, want %v", gotArgs, wantArgs)
		}
		if !strings.Contains(out, `"id":11`) {
			t.Fatalf("expected streamed NDJSON line in stdout, got %q", out)
		}
	})

	t.Run("events remote oneshot json", func(t *testing.T) {
		var gotArgs []string
		remoteFn := func(_ context.Context, _ string, _ bool, args []string, _ io.Reader, stdout io.Writer, _ io.Writer) error {
			gotArgs = slices.Clone(args)
			_, err := io.WriteString(stdout, `[{"id":1,"session_id":"s1","session_name":"alpha","type":"session.created","payload":{},"created_at":"2026-12-13T00:00:00Z"}]`+"\n")
			return err
		}

		out, err := runForkTestCmd(t, rt, remoteFn,
			"events", "--after", "0", "--limit", "2", "--host", "devbox", "--json",
		)
		if err != nil {
			t.Fatalf("remote events oneshot failed: %v", err)
		}
		wantArgs := prependClientProtocolArgs([]string{"events", "--limit", "2", "--json"})
		if !slices.Equal(gotArgs, wantArgs) {
			t.Fatalf("remote events oneshot args = %v, want %v", gotArgs, wantArgs)
		}
		var events []sessionEvent
		if err := json.Unmarshal([]byte(out), &events); err != nil {
			t.Fatalf("decode remote events array: %v", err)
		}
		if len(events) != 1 || events[0].ID != 1 {
			t.Fatalf("remote events = %+v", events)
		}
	})
}

func TestStateStoreMigratesExistingV4AddsSessionEvents(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	store, err := openStateStore(root)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-v0.5.0 v4 database without session_events.
	if _, err := store.db.Exec(`DROP TABLE session_events`); err != nil {
		_ = store.close()
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`PRAGMA user_version = 4`); err != nil {
		_ = store.close()
		t.Fatal(err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := openStateStore(root)
	if err != nil {
		t.Fatalf("reopen v4 db without session_events: %v", err)
	}
	defer func() { _ = reopened.close() }()

	// Verify schema version bumped cleanly from v4 to v5.
	version, err := readStateDBVersion(reopened.db)
	if err != nil {
		t.Fatalf("read migrated db version: %v", err)
	}
	if version != stateDBVersion {
		t.Fatalf("migrated db version = %d, want %d", version, stateDBVersion)
	}
	if stateDBVersion != 5 {
		t.Fatalf("stateDBVersion = %d, want 5", stateDBVersion)
	}

	// Verify idempotent table & index creation and round-trip append/list.
	var tableName string
	if err := reopened.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'session_events'`).Scan(&tableName); err != nil {
		t.Fatalf("session_events table missing after migration: %v", err)
	}
	for _, idxName := range []string{"session_events_session_id_idx", "session_events_id_idx"} {
		var foundIdx string
		if err := reopened.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?`, idxName).Scan(&foundIdx); err != nil {
			t.Fatalf("index %s missing after migration: %v", idxName, err)
		}
	}
	id, err := reopened.appendEvent(context.Background(), "s-mig", "migrated", eventSessionCreated, map[string]any{"ok": true})
	if err != nil {
		t.Fatalf("appendEvent after migration: %v", err)
	}
	events, err := reopened.listEvents(context.Background(), "s-mig", 0, 0)
	if err != nil {
		t.Fatalf("listEvents after migration: %v", err)
	}
	if len(events) != 1 || events[0].ID != id || events[0].Payload["ok"] != true {
		t.Fatalf("events after migration = %+v", events)
	}
}

func TestWorkForkTypedExitCodes(t *testing.T) {
	configPath, _, rt := initTestConfigAndFakeRuntime(t)
	repoDir := initTestGitRepo(t)
	runtimes := map[string]containerRuntime{runtimeDocker: rt, runtimeApple: rt}

	// Create source session.
	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
	if code := app.execute([]string{"--config", configPath, "on", "src-sess", "--workspace", repoDir, "--no-deps", "--detach", "--json"}); code != ExitSuccess {
		t.Fatalf("create src-sess failed: code=%d stderr=%q", code, errOut.String())
	}

	// Missing source session returns ExitNotFound (3) / not_found.
	out.Reset()
	errOut.Reset()
	appMissing := newTestAppWithFakes(&out, &errOut, runtimes, nil)
	if code := appMissing.execute([]string{"--config", configPath, "fork", "does-not-exist", "new-fork", "--json"}); code != ExitNotFound {
		t.Fatalf("fork missing src exit code = %d, want %d; stderr=%q", code, ExitNotFound, errOut.String())
	}
	var missingEnv ErrorEnvelope
	if err := json.Unmarshal(errOut.Bytes(), &missingEnv); err != nil {
		t.Fatalf("unmarshal missing error envelope: %v\nraw: %s", err, errOut.String())
	}
	if missingEnv.Error.Code != ErrCodeNotFound || missingEnv.Error.ExitCode != ExitNotFound {
		t.Fatalf("missing error envelope = %+v", missingEnv)
	}

	// Duplicate target name returns ExitConflict (4) / conflict.
	out.Reset()
	errOut.Reset()
	appDup := newTestAppWithFakes(&out, &errOut, runtimes, nil)
	if code := appDup.execute([]string{"--config", configPath, "fork", "src-sess", "src-sess", "--json"}); code != ExitConflict {
		t.Fatalf("fork duplicate target exit code = %d, want %d; stderr=%q", code, ExitConflict, errOut.String())
	}
	var dupEnv ErrorEnvelope
	if err := json.Unmarshal(errOut.Bytes(), &dupEnv); err != nil {
		t.Fatalf("unmarshal dup error envelope: %v\nraw: %s", err, errOut.String())
	}
	if dupEnv.Error.Code != ErrCodeConflict || dupEnv.Error.ExitCode != ExitConflict {
		t.Fatalf("dup error envelope = %+v", dupEnv)
	}
}
