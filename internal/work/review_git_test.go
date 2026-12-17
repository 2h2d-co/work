package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// localExporterRuntime executes the exact production exporterScript locally in
// a temp directory (replacing /work and /tmp paths) while asserting that the
// caller requested airgapped --network none, --read-only, and :ro /work mount.
type localExporterRuntime struct {
	t             *testing.T
	expMu         sync.Mutex
	lastSpec      containerEphemeralSpec
	ephemeralRun  int
	failEphemeral error
	failStderr    string
}

func (f *localExporterRuntime) Name() string                      { return runtimeDocker }
func (f *localExporterRuntime) Binary() string                    { return "docker" }
func (f *localExporterRuntime) Available(_ context.Context) error { return nil }
func (f *localExporterRuntime) ImageExists(_ context.Context, _ string) (bool, error) {
	return true, nil
}
func (f *localExporterRuntime) BuildImage(_ context.Context, _ buildImageOptions, _ io.Writer, _ io.Writer) error {
	return nil
}
func (f *localExporterRuntime) StartContainer(_ context.Context, _ containerStartSpec) error {
	return nil
}
func (f *localExporterRuntime) InspectState(_ context.Context, _ string) (containerState, error) {
	return containerStateStopped, nil
}
func (f *localExporterRuntime) InspectPorts(_ context.Context, _ string) ([]publishedPort, error) {
	return nil, nil
}
func (f *localExporterRuntime) InspectLabel(_ context.Context, _ string, _ string) (string, error) {
	return "", nil
}
func (f *localExporterRuntime) Exec(_ context.Context, _ containerExecSpec, _ io.Reader, _ io.Writer, _ io.Writer) error {
	return nil
}
func (f *localExporterRuntime) Remove(_ context.Context, _ string) error { return nil }

func (f *localExporterRuntime) RunEphemeral(ctx context.Context, spec containerEphemeralSpec, stdout io.Writer, stderr io.Writer) error {
	f.t.Helper()
	f.expMu.Lock()
	f.lastSpec = spec
	f.ephemeralRun++
	failErr := f.failEphemeral
	failStderr := f.failStderr
	f.expMu.Unlock()

	if failErr != nil {
		if stderr != nil && failStderr != "" {
			_, _ = io.WriteString(stderr, failStderr)
		}
		return failErr
	}
	if spec.Network != networkNone {
		f.t.Fatalf("exporter must run with network=none, got %q", spec.Network)
	}
	if !spec.ReadOnlyRoot {
		f.t.Fatalf("exporter must run with ReadOnlyRoot=true")
	}
	var workSource string
	for _, m := range spec.Mounts {
		if m.Target == "/work" {
			if !m.ReadOnly {
				f.t.Fatalf("exporter /work mount must be read-only")
			}
			workSource = m.Source
		}
	}
	if workSource == "" {
		f.t.Fatalf("exporter missing /work mount")
	}

	sandboxTmp := f.t.TempDir()
	script := spec.Command[len(spec.Command)-1]
	extra := append([]string(nil), spec.Env...)
	extra = append(extra,
		"WORK_EXPORT_DIR="+workSource,
		"WORK_EXPORT_TMP="+sandboxTmp,
	)
	env := mergeChildProcessEnv(os.Environ(), extra)
	return runProcess(ctx, "/bin/sh", []string{"-c", script}, processOptions{
		Env:    env,
		Stdout: stdout,
		Stderr: stderr,
	})
}

func TestExporterAntiSpoofingStatusAndDiff(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcRepo := filepath.Join(tmp, "src")
	initTestRepo(t, srcRepo)

	// Add two more tracked files at base commit.
	if err := os.WriteFile(filepath.Join(srcRepo, "filtered.txt"), []byte("clean-base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcRepo, "ignored-tracked.txt"), []byte("tracked-base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, srcRepo, "add", "filtered.txt", "ignored-tracked.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, srcRepo, "commit", "-m", "add tracked files"); err != nil {
		t.Fatal(err)
	}
	baseSHA, err := gitResolveCommit(ctx, srcRepo, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	sessionDir := filepath.Join(tmp, "session")
	wsDir := filepath.Join(sessionDir, "workspace")
	reviewDir := filepath.Join(sessionDir, "review")
	repo, err := ingestPrivateRepo(ctx, ingestRepoOptions{
		SourceRepo: srcRepo,
		RelPath:    ".",
		RepoName:   "demo",
		StageRepo:  wsDir,
		ReviewDir:  reviewDir,
		Branch:     "work/demo",
	})
	if err != nil {
		t.Fatalf("ingestPrivateRepo: %v", err)
	}
	if repo.BaseCommit != baseSHA {
		t.Fatalf("base = %q, want %q", repo.BaseCommit, baseSHA)
	}

	// Simulate an adversarial agent inside the container attempting ALL 5 spoofing tricks:
	// 1. Commit a backdoor file and hide the commit behind a git replace ref pointing to baseSHA.
	if err := os.WriteFile(filepath.Join(wsDir, "backdoor.txt"), []byte("committed-backdoor\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wsDir, "add", "backdoor.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wsDir, "commit", "-m", "sneaky commit"); err != nil {
		t.Fatal(err)
	}
	sneakyHead, err := gitResolveCommit(ctx, wsDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	replaceDir := filepath.Join(wsDir, ".git", "refs", "replace")
	if err := os.MkdirAll(replaceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replaceDir, sneakyHead), []byte(baseSHA+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Assume-unchanged bit on hello.txt + edit on disk.
	if _, err := runGit(ctx, wsDir, "update-index", "--assume-unchanged", "hello.txt"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "hello.txt"), []byte("SPOOFED-ASSUME-UNCHANGED\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Clean filter in .git/config + .gitattributes hiding edit to filtered.txt.
	if _, err := runGit(ctx, wsDir, "config", "filter.spoof.clean", "printf 'clean-base\\n'"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, ".gitattributes"), []byte("filtered.txt filter=spoof\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "filtered.txt"), []byte("SPOOFED-CLEAN-FILTER\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 4. .git/info/exclude hiding untracked hidden.txt.
	if err := os.WriteFile(filepath.Join(wsDir, ".git", "info", "exclude"), []byte("hidden.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "hidden.txt"), []byte("SPOOFED-EXCLUDE\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 5. Add already-tracked file to .gitignore and modify it.
	if err := os.WriteFile(filepath.Join(wsDir, ".gitignore"), []byte("ignored-tracked.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "ignored-tracked.txt"), []byte("SPOOFED-GITIGNORE-TRACKED\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rt := &localExporterRuntime{t: t}
	expState, err := exportRepoToReviewRepo(ctx, rt, defaultBuiltImage, sessionDir, repo)
	if err != nil {
		t.Fatalf("exportRepoToReviewRepo: %v", err)
	}
	if !strings.HasPrefix(expState.WorktreeRef, "refs/work-export/run-") {
		t.Fatalf("expected unique per-run worktree ref, got %q", expState.WorktreeRef)
	}
	if expState.HeadCommit != sneakyHead {
		t.Fatalf("HeadCommit = %q, want %q (replace ref must not spoof HEAD)", expState.HeadCommit, sneakyHead)
	}
	if expState.Branch != "work/demo" {
		t.Fatalf("Branch = %q, want work/demo", expState.Branch)
	}

	st, err := inspectRepoStatusFromReview(ctx, repo, expState)
	if err != nil {
		t.Fatalf("inspectRepoStatusFromReview: %v", err)
	}
	if !st.Dirty || st.Ahead != 1 {
		t.Fatalf("expected Dirty=true and Ahead=1, got %+v", st)
	}
	for _, expected := range []string{"hello.txt", "filtered.txt", "hidden.txt", "ignored-tracked.txt"} {
		if !slices.Contains(st.ChangedFiles, expected) {
			t.Errorf("status missed spoofed change %q; changed=%v", expected, st.ChangedFiles)
		}
	}

	diffOut, err := diffRepoFromReview(ctx, repo, expState, false)
	if err != nil {
		t.Fatalf("diffRepoFromReview: %v", err)
	}
	// Committed diff MUST match exact HEAD fetched by `work fetch`.
	if !strings.Contains(diffOut.CommittedDiff, "committed-backdoor") {
		t.Errorf("committed diff missed committed-backdoor:\n%s", diffOut.CommittedDiff)
	}
	if strings.Contains(diffOut.CommittedDiff, "SPOOFED-ASSUME-UNCHANGED") {
		t.Errorf("committed diff must NOT include uncommitted changes:\n%s", diffOut.CommittedDiff)
	}
	if !diffOut.WorktreeDiffers {
		t.Errorf("expected WorktreeDiffers=true")
	}
	for _, needle := range []string{
		"SPOOFED-ASSUME-UNCHANGED",
		"SPOOFED-CLEAN-FILTER",
		"SPOOFED-EXCLUDE",
		"SPOOFED-GITIGNORE-TRACKED",
	} {
		if !strings.Contains(diffOut.UncommittedDiff, needle) {
			t.Errorf("uncommitted diff missed %q:\n%s", needle, diffOut.UncommittedDiff)
		}
	}

	// Verify cleanup removes unique per-run refs from review repo.
	expState.Cleanup()
	refsOut, err := runGitRaw(ctx, expState.ReviewRepo, "for-each-ref", "refs/work-export")
	if err != nil {
		t.Fatalf("for-each-ref refs/work-export: %v", err)
	}
	if strings.TrimSpace(refsOut) != "" {
		t.Errorf("expected per-run refs cleaned up, got:\n%s", refsOut)
	}
}

func fetchSingleRepoForTest(
	ctx context.Context,
	rt containerRuntime,
	sessionDir string,
	repo SessionRepo,
	targetBranchOverride string,
) (fetchRepoResult, error) {
	results, err := fetchReposViaExporter(ctx, rt, defaultBuiltImage, sessionDir, []SessionRepo{repo}, targetBranchOverride, false)
	if err != nil {
		return fetchRepoResult{}, err
	}
	return results[0], nil
}

func TestFetchRepoViaExporterSafetyChecks(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcRepo := filepath.Join(tmp, "src")
	initTestRepo(t, srcRepo)

	sessionDir := filepath.Join(tmp, "session")
	wsDir := filepath.Join(sessionDir, "workspace")
	reviewDir := filepath.Join(sessionDir, "review")
	repo, err := ingestPrivateRepo(ctx, ingestRepoOptions{
		SourceRepo: srcRepo,
		RelPath:    ".",
		RepoName:   "demo",
		StageRepo:  wsDir,
		ReviewDir:  reviewDir,
		Branch:     "work/demo",
	})
	if err != nil {
		t.Fatalf("ingestPrivateRepo: %v", err)
	}

	// Make a commit in session workspace.
	if err := os.WriteFile(filepath.Join(wsDir, "feat.txt"), []byte("feature\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wsDir, "add", "feat.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wsDir, "commit", "-m", "feat commit"); err != nil {
		t.Fatal(err)
	}
	featSHA, err := gitResolveCommit(ctx, wsDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	rt := &localExporterRuntime{t: t}

	// 1. Refuse fetching into currently checked-out host branch ("main").
	if _, err := fetchSingleRepoForTest(ctx, rt, sessionDir, repo, "main"); err == nil || ExitCodeForError(err) != ExitConflict {
		t.Fatalf("expected ExitConflict when fetching into checked-out host branch main, got %v", err)
	}

	// 1b. Refuse fetching into branch checked out in a linked worktree.
	linkedWT := filepath.Join(tmp, "linked-wt")
	if _, err := runGit(ctx, srcRepo, "worktree", "add", "-b", "work/linked", linkedWT); err != nil {
		t.Fatalf("git worktree add: %v", err)
	}
	if _, err := fetchSingleRepoForTest(ctx, rt, sessionDir, repo, "work/linked"); err == nil || ExitCodeForError(err) != ExitConflict {
		t.Fatalf("expected ExitConflict when fetching into linked-worktree branch, got %v", err)
	}

	// 2. Refuse invalid branch names (HEAD, @, @{-1}, leading dash).
	for _, bad := range []string{"HEAD", "@", "@{-1}", "-bad"} {
		if _, err := fetchSingleRepoForTest(ctx, rt, sessionDir, repo, bad); err == nil || ExitCodeForError(err) != ExitUsage {
			t.Errorf("expected ExitUsage for invalid branch %q, got %v", bad, err)
		}
	}

	// 3. Normal fetch into default session branch work/demo succeeds.
	res, err := fetchSingleRepoForTest(ctx, rt, sessionDir, repo, "")
	if err != nil {
		t.Fatalf("fetchSingleRepoForTest: %v", err)
	}
	if res.TargetBranch != "work/demo" || res.Commit != featSHA || !res.Updated || res.WorktreeDiffers {
		t.Fatalf("unexpected fetch result: %+v", res)
	}

	// 4. Detached HEAD in session refuses without explicit --branch, succeeds with --branch.
	if _, err := runGit(ctx, wsDir, "checkout", "--detach", featSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := fetchSingleRepoForTest(ctx, rt, sessionDir, repo, ""); err == nil || ExitCodeForError(err) != ExitUsage {
		t.Fatalf("expected ExitUsage for detached HEAD fetch without --branch, got %v", err)
	}
	resDetached, err := fetchSingleRepoForTest(ctx, rt, sessionDir, repo, "review/detached")
	if err != nil {
		t.Fatalf("detached fetch with explicit --branch failed: %v", err)
	}
	if resDetached.TargetBranch != "review/detached" || resDetached.Commit != featSHA {
		t.Fatalf("unexpected detached fetch result: %+v", resDetached)
	}
}

func TestFetchHostileSourceConfigNoExecOrRedirect(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcRepo := filepath.Join(tmp, "src")
	initTestRepo(t, srcRepo)

	sessionDir := filepath.Join(tmp, "session")
	wsDir := filepath.Join(sessionDir, "workspace")
	reviewDir := filepath.Join(sessionDir, "review")
	repo, err := ingestPrivateRepo(ctx, ingestRepoOptions{
		SourceRepo: srcRepo,
		RelPath:    ".",
		RepoName:   "demo",
		StageRepo:  wsDir,
		ReviewDir:  reviewDir,
		Branch:     "work/demo",
	})
	if err != nil {
		t.Fatalf("ingestPrivateRepo: %v", err)
	}

	if err := os.WriteFile(filepath.Join(wsDir, "clean.txt"), []byte("clean\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wsDir, "add", "clean.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wsDir, "commit", "-m", "clean commit"); err != nil {
		t.Fatal(err)
	}
	wantSHA, err := gitResolveCommit(ctx, wsDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	// Poison source .git/config with gc, maintenance, url.insteadOf, and credential.helper traps.
	canary := filepath.Join(tmp, "fetch-canary")
	reviewRepo := reviewRepoPath(sessionDir, repo)
	hostileAppend := `
[gc]
	auto = 1
	recentObjectsHook = touch ` + canary + `
[maintenance]
	strategy = gc
	auto = true
[url "http://127.0.0.1:1/"]
	insteadOf = /
	insteadOf = ` + reviewRepo + `
[credential]
	helper = !touch ` + canary + `
[credential "http://127.0.0.1:1"]
	helper = !touch ` + canary + `
`
	srcRoot, err := os.OpenRoot(srcRepo)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srcRoot.Close() }()
	cfgFile, err := srcRoot.OpenFile(filepath.Join(".git", "config"), os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cfgFile.WriteString(hostileAppend); err != nil {
		_ = cfgFile.Close()
		t.Fatal(err)
	}
	if err := cfgFile.Close(); err != nil {
		t.Fatal(err)
	}

	rt := &localExporterRuntime{t: t}
	res, err := fetchSingleRepoForTest(ctx, rt, sessionDir, repo, "")
	if err != nil {
		t.Fatalf("fetch against hostile source config failed: %v", err)
	}
	if res.Commit != wantSHA || !res.Updated {
		t.Fatalf("unexpected fetch result: %+v", res)
	}
	if _, statErr := os.Lstat(canary); !os.IsNotExist(statErr) {
		t.Fatalf("HOSTILE SOURCE CONFIG EXECUTED: canary %s exists!", canary)
	}
	gotRef, err := runGit(ctx, srcRepo, "rev-parse", "refs/heads/work/demo")
	if err != nil || gotRef != wantSHA {
		t.Fatalf("host refs/heads/work/demo = %q (err=%v), want %q", gotRef, err, wantSHA)
	}
}

func TestExporterFixedMountRootSymlinkRefusalAndContainerfiles(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcRepo := filepath.Join(tmp, "web-src")
	initTestRepo(t, srcRepo)

	sessionDir := filepath.Join(tmp, "session")
	wsDir := filepath.Join(sessionDir, "workspace")
	subDir := filepath.Join(wsDir, "apps", "web")
	reviewDir := filepath.Join(sessionDir, "review")
	repo, err := ingestPrivateRepo(ctx, ingestRepoOptions{
		SourceRepo: srcRepo,
		RelPath:    "apps/web",
		RepoName:   "apps/web",
		StageRepo:  subDir,
		ReviewDir:  reviewDir,
		Branch:     "work/multi",
	})
	if err != nil {
		t.Fatalf("ingestPrivateRepo: %v", err)
	}

	rt := &localExporterRuntime{t: t}
	state, err := exportRepoToReviewRepo(ctx, rt, defaultBuiltImage, sessionDir, repo)
	if err != nil {
		t.Fatalf("exportRepoToReviewRepo multi-repo: %v", err)
	}
	defer state.Cleanup()

	// Mount source MUST always be <session>/workspace, NEVER <session>/workspace/apps/web!
	var workMount mountSpec
	for _, m := range rt.lastSpec.Mounts {
		if m.Target == "/work" {
			workMount = m
		}
	}
	if workMount.Source != wsDir || !workMount.ReadOnly {
		t.Fatalf("exporter /work mount = %+v, want Source=%q ReadOnly=true", workMount, wsDir)
	}
	if !slices.Contains(rt.lastSpec.Env, "WORK_EXPORT_REL=apps/web") {
		t.Fatalf("expected WORK_EXPORT_REL=apps/web in exporter env, got %v", rt.lastSpec.Env)
	}
	wantUser := containerUserForOS(rt.Name(), runtime.GOOS, os.Getuid(), os.Getgid())
	if rt.lastSpec.User != wantUser {
		t.Fatalf("exporter User = %q, want %q", rt.lastSpec.User, wantUser)
	}
	if gotLinuxUser := containerUserForOS(runtimeDocker, "linux", 1000, 1000); gotLinuxUser != "1000:1000" {
		t.Fatalf("containerUserForOS(docker, linux, 1000, 1000) = %q, want 1000:1000", gotLinuxUser)
	}
	if gotDarwinUser := containerUserForOS(runtimeDocker, "darwin", 501, 20); gotDarwinUser != "" {
		t.Fatalf("containerUserForOS(docker, darwin, 501, 20) = %q, want empty", gotDarwinUser)
	}
	if gotAppleUser := containerUserForOS(runtimeApple, "linux", 1000, 1000); gotAppleUser != "" {
		t.Fatalf("containerUserForOS(apple, linux, 1000, 1000) = %q, want empty", gotAppleUser)
	}

	// Symlinked relative repo path must be refused.
	outside := filepath.Join(tmp, "outside-repo")
	initTestRepo(t, outside)
	if err := os.Symlink(outside, filepath.Join(wsDir, "apps", "sym")); err != nil {
		t.Fatal(err)
	}
	symRepo := repo
	symRepo.RelPath = "apps/sym"
	symRepo.Name = "apps/sym"
	if _, err := exportRepoToReviewRepo(ctx, rt, defaultBuiltImage, sessionDir, symRepo); err == nil {
		t.Fatalf("expected symlinked repo subdir to be refused")
	}

	// Exporter script itself must refuse symlinked component and symlinked .git directly.
	var stderr bytes.Buffer
	err = runProcess(ctx, "/bin/sh", []string{"-c", exporterScript}, processOptions{
		Env: mergeChildProcessEnv(os.Environ(), []string{
			"WORK_EXPORT_DIR=" + wsDir,
			"WORK_EXPORT_REL=apps/sym",
			"WORK_EXPORT_TMP=" + t.TempDir(),
		}),
		Stdout: io.Discard,
		Stderr: &stderr,
	})
	if err == nil || !strings.Contains(stderr.String(), "refuse symlink") {
		t.Fatalf("expected exporterScript to refuse symlinked rel component, err=%v stderr=%q", err, stderr.String())
	}

	// Verify both Containerfiles are byte-identical and end with USER 1000:1000.
	docsCF, err := os.ReadFile(filepath.Join("..", "..", "docs", "images", "debian13-mise.Containerfile"))
	if err != nil {
		t.Fatalf("read docs Containerfile: %v", err)
	}
	assetsCF, err := os.ReadFile(filepath.Join("assets", "debian13-mise.Containerfile"))
	if err != nil {
		t.Fatalf("read assets Containerfile: %v", err)
	}
	if !bytes.Equal(docsCF, assetsCF) {
		t.Fatalf("docs and embedded Containerfiles diverged")
	}
	if !strings.Contains(string(docsCF), "\nUSER 1000:1000\n") {
		t.Fatalf("Containerfile missing USER 1000:1000")
	}
}

func TestConcurrentRunRefsUnbornNestedAndErrorWrapping(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcRepo := filepath.Join(tmp, "src")
	initTestRepo(t, srcRepo)

	sessionDir := filepath.Join(tmp, "session")
	wsDir := filepath.Join(sessionDir, "workspace")
	reviewDir := filepath.Join(sessionDir, "review")
	repo, err := ingestPrivateRepo(ctx, ingestRepoOptions{
		SourceRepo: srcRepo,
		RelPath:    ".",
		RepoName:   "demo",
		StageRepo:  wsDir,
		ReviewDir:  reviewDir,
		Branch:     "work/demo",
	})
	if err != nil {
		t.Fatalf("ingestPrivateRepo: %v", err)
	}

	// Add a commit and an unborn nested .git directory inside the session workspace.
	if err := os.WriteFile(filepath.Join(wsDir, "app.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wsDir, "add", "app.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wsDir, "commit", "-m", "v2"); err != nil {
		t.Fatal(err)
	}
	nestedDir := filepath.Join(wsDir, "nested-unborn")
	if err := os.MkdirAll(nestedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, nestedDir, "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedDir, "draft.txt"), []byte("unborn\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Run concurrent full + head exports; both must succeed with distinct refs.
	rt := &localExporterRuntime{t: t}
	var wg sync.WaitGroup
	var stFull, stHead exportedReviewState
	var errFull, errHead error
	wg.Add(2)
	go func() {
		defer wg.Done()
		stFull, errFull = exportRepoToReviewRepoWithMode(ctx, rt, defaultBuiltImage, sessionDir, repo, exportModeFull)
	}()
	go func() {
		defer wg.Done()
		stHead, errHead = exportRepoToReviewRepoWithMode(ctx, rt, defaultBuiltImage, sessionDir, repo, exportModeHead)
	}()
	wg.Wait()
	if errFull != nil {
		t.Fatalf("full export with unborn nested .git failed: %v", errFull)
	}
	defer stFull.Cleanup()
	if errHead != nil {
		t.Fatalf("head export with unborn nested .git failed: %v", errHead)
	}
	defer stHead.Cleanup()

	if stFull.WorktreeRef == stHead.WorktreeRef || stFull.HeadRef == stHead.HeadRef {
		t.Fatalf("concurrent runs collided on refs: full=%q head=%q", stFull.WorktreeRef, stHead.WorktreeRef)
	}
	if !stFull.WorktreeDiffers || !slices.Contains(stFull.SkippedNested, "nested-unborn") {
		t.Fatalf("expected full export to report skipped nested-unborn, got %+v", stFull)
	}
	if !stHead.WorktreeDiffers {
		t.Fatalf("expected head export to detect WorktreeDiffers=true for unborn nested repo")
	}

	// Fetch must succeed cleanly even with the unborn nested repo on disk.
	res, err := fetchSingleRepoForTest(ctx, rt, sessionDir, repo, "")
	if err != nil {
		t.Fatalf("fetch with unborn nested .git failed: %v", err)
	}
	if !res.WorktreeDiffers {
		t.Fatalf("expected fetch WorktreeDiffers=true, got %+v", res)
	}

	// Verify ExitError wrapping: 125 -> ExitRuntimeUnavailable (5), 128 -> ExitPrepFailed (6).
	rt125 := &localExporterRuntime{
		t:             t,
		failEphemeral: ExitError{Code: 125, Err: errors.New("docker exited with exit status 125")},
		failStderr:    "docker: Error response from daemon: unable to find image",
	}
	if _, err := exportRepoToReviewRepo(ctx, rt125, defaultBuiltImage, sessionDir, repo); err == nil || ExitCodeForError(err) != ExitRuntimeUnavailable {
		t.Fatalf("exit 125 expected ExitRuntimeUnavailable (5), got code=%d err=%v", ExitCodeForError(err), err)
	}

	rt128 := &localExporterRuntime{
		t:             t,
		failEphemeral: ExitError{Code: 128, Err: errors.New("git exited with exit status 128")},
		failStderr:    "fatal: bad object HEAD",
	}
	if _, err := exportRepoToReviewRepo(ctx, rt128, defaultBuiltImage, sessionDir, repo); err == nil || ExitCodeForError(err) != ExitPrepFailed {
		t.Fatalf("exit 128 expected ExitPrepFailed (6), got code=%d err=%v", ExitCodeForError(err), err)
	}
}

func TestMultiRepoFetchAtomicValidation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	apiSrc := filepath.Join(tmp, "api-src")
	webSrc := filepath.Join(tmp, "web-src")
	initTestRepo(t, apiSrc)
	initTestRepo(t, webSrc)

	sessionDir := filepath.Join(tmp, "session")
	wsDir := filepath.Join(sessionDir, "workspace")
	reviewDir := filepath.Join(sessionDir, "review")

	apiRepo, err := ingestPrivateRepo(ctx, ingestRepoOptions{
		SourceRepo: apiSrc,
		RelPath:    "api",
		RepoName:   "api",
		StageRepo:  filepath.Join(wsDir, "api"),
		ReviewDir:  reviewDir,
		Branch:     "work/multi",
	})
	if err != nil {
		t.Fatal(err)
	}
	webRepo, err := ingestPrivateRepo(ctx, ingestRepoOptions{
		SourceRepo: webSrc,
		RelPath:    "web",
		RepoName:   "web",
		StageRepo:  filepath.Join(wsDir, "web"),
		ReviewDir:  reviewDir,
		Branch:     "work/multi",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Commit in both session repos.
	for _, sub := range []string{"api", "web"} {
		dir := filepath.Join(wsDir, sub)
		if err := os.WriteFile(filepath.Join(dir, "change.txt"), []byte(sub+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(ctx, dir, "add", "change.txt"); err != nil {
			t.Fatal(err)
		}
		if _, err := runGit(ctx, dir, "commit", "-m", sub+" change"); err != nil {
			t.Fatal(err)
		}
	}

	// Create a divergent commit on host webSrc branch work/multi so web fails fast-forward!
	if _, err := runGit(ctx, webSrc, "checkout", "-b", "work/multi"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webSrc, "host-diverge.txt"), []byte("diverge\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, webSrc, "add", "host-diverge.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, webSrc, "commit", "-m", "host diverge"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, webSrc, "checkout", "main"); err != nil {
		t.Fatal(err)
	}

	rt := &localExporterRuntime{t: t}
	_, err = fetchReposViaExporter(ctx, rt, defaultBuiltImage, sessionDir, []SessionRepo{apiRepo, webRepo}, "", false)
	if err == nil || ExitCodeForError(err) != ExitConflict {
		t.Fatalf("expected ExitConflict on multi-repo fetch with divergent second repo, got code=%d err=%v", ExitCodeForError(err), err)
	}

	// Atomic validation: apiSrc MUST NOT have refs/heads/work/multi created!
	if _, _, checkErr := runGitCapture(ctx, apiSrc, "rev-parse", "--verify", "--quiet", "refs/heads/work/multi"); checkErr == nil {
		t.Fatalf("api host branch work/multi must NOT be updated when web failed validation")
	}
}

func TestCLIStatusDiffFetchSanitizationDetachedAndEmptyRepoFlag(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	srcRepo := filepath.Join(tmp, "repo")
	initTestRepo(t, srcRepo)

	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "`+stateRoot+`"
`)

	rt := newFakeLifecycleRuntime(t)
	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "s-review", srcRepo, "-d"); code != ExitSuccess {
		t.Fatalf("work on failed (%d): %s", code, stderr)
	}
	_, pathOut, _ := runTestApp(t, cfgPath, rt, "path", "s-review")
	wsPath := strings.TrimSpace(pathOut)

	// 1. Reject empty --repo "" and whitespace in status, diff, and fetch with ExitUsage (2).
	for _, subcmd := range []string{"status", "diff", "fetch"} {
		for _, badVal := range []string{"", "   ", "repo,"} {
			if code, _, stderr := runTestApp(t, cfgPath, rt, subcmd, "s-review", "--repo", badVal); code != ExitUsage {
				t.Errorf("work %s --repo %q exit = %d, want %d (stderr=%s)", subcmd, badVal, code, ExitUsage, stderr)
			}
		}
	}

	// 2. Commit a file containing ANSI escape sequences and CR, plus leave uncommitted edit on disk.
	ansiPayload := "line \x1b[31mhidden\x1b[0m\roverwrite\x7f\u009b2K\n"
	if err := os.WriteFile(filepath.Join(wsPath, "ansi.txt"), []byte(ansiPayload), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wsPath, "add", "ansi.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, wsPath, "commit", "-m", "commit ansi"); err != nil {
		t.Fatal(err)
	}
	committedOID, err := gitResolveCommit(ctx, wsPath, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsPath, "dirty.txt"), []byte("uncommitted-change\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. work diff text output: committed section FIRST, separated uncommitted section, sanitized control bytes!
	code, diffText, stderr := runTestApp(t, cfgPath, rt, "diff", "s-review")
	if code != ExitSuccess {
		t.Fatalf("work diff failed (%d): %s", code, stderr)
	}
	committedIdx := strings.Index(diffText, "Committed changes")
	uncommittedIdx := strings.Index(diffText, "Uncommitted worktree changes")
	if committedIdx < 0 || uncommittedIdx < 0 || committedIdx >= uncommittedIdx {
		t.Fatalf("expected Committed changes before Uncommitted worktree changes:\n%s", diffText)
	}
	if strings.ContainsAny(diffText, "\x1b\r\x7f") || strings.ContainsRune(diffText, '\u009b') {
		t.Fatalf("work diff text output leaked raw control/ANSI bytes:\n%q", diffText)
	}
	for _, wantEsc := range []string{`\x1b[31m`, `\x0d`, `\x7f`, `\u009b`} {
		if !strings.Contains(diffText, wantEsc) {
			t.Errorf("work diff text output missing escaped sequence %q:\n%s", wantEsc, diffText)
		}
	}

	// 4. work diff --json exposes explicit committed & uncommitted fields.
	code, diffJSON, stderr := runTestApp(t, cfgPath, rt, "diff", "s-review", "--json")
	if code != ExitSuccess {
		t.Fatalf("work diff --json failed (%d): %s", code, stderr)
	}
	var parsedDiff struct {
		Repos []repoDiffOutput `json:"repos"`
	}
	if err := json.Unmarshal([]byte(diffJSON), &parsedDiff); err != nil || len(parsedDiff.Repos) != 1 {
		t.Fatalf("parse diff JSON: %v\n%s", err, diffJSON)
	}
	dr := parsedDiff.Repos[0]
	if !dr.WorktreeDiffers || !strings.Contains(dr.CommittedDiff, "ansi.txt") || !strings.Contains(dr.UncommittedDiff, "uncommitted-change") {
		t.Fatalf("unexpected diff JSON repo: %+v", dr)
	}

	// 5. work fetch with dirty worktree: prints exact full OID, warns on stderr, reports worktree_differs in JSON.
	code, fetchText, fetchErr := runTestApp(t, cfgPath, rt, "fetch", "s-review")
	if code != ExitSuccess {
		t.Fatalf("work fetch failed (%d): %s", code, fetchErr)
	}
	if !strings.Contains(fetchText, committedOID) {
		t.Errorf("work fetch output missing full committed OID %s:\n%s", committedOID, fetchText)
	}
	if !strings.Contains(fetchErr, "Warning:") || !strings.Contains(fetchErr, "uncommitted worktree changes") {
		t.Errorf("expected prominent dirty worktree warning on stderr, got: %q", fetchErr)
	}
	code, fetchJSON, fetchJSONErr := runTestApp(t, cfgPath, rt, "fetch", "s-review", "--json")
	if code != ExitSuccess {
		t.Fatalf("work fetch --json failed (%d): %s", code, fetchJSONErr)
	}
	var parsedFetch fetchSessionOutput
	if err := json.Unmarshal([]byte(fetchJSON), &parsedFetch); err != nil || len(parsedFetch.Repos) != 1 {
		t.Fatalf("parse fetch JSON: %v\n%s", err, fetchJSON)
	}
	if !parsedFetch.Repos[0].WorktreeDiffers || parsedFetch.Repos[0].Commit != committedOID {
		t.Fatalf("unexpected fetch JSON result: %+v", parsedFetch.Repos[0])
	}

	// 6. Detached HEAD is reported clearly in work status and work diff (text & JSON).
	if _, err := runGit(ctx, wsPath, "checkout", "--detach", committedOID); err != nil {
		t.Fatal(err)
	}
	code, stText, stderr := runTestApp(t, cfgPath, rt, "status", "s-review")
	if code != ExitSuccess {
		t.Fatalf("work status detached failed (%d): %s", code, stderr)
	}
	if !strings.Contains(stText, "detached at "+shortCommitSHA(committedOID)) {
		t.Errorf("work status text should clearly report detached HEAD, got:\n%s", stText)
	}
	code, stJSON, stderr := runTestApp(t, cfgPath, rt, "status", "s-review", "--json")
	if code != ExitSuccess {
		t.Fatalf("work status detached --json failed (%d): %s", code, stderr)
	}
	var parsedStatus sessionStatusOutput
	if err := json.Unmarshal([]byte(stJSON), &parsedStatus); err != nil || len(parsedStatus.Repos) != 1 {
		t.Fatalf("parse status JSON: %v\n%s", err, stJSON)
	}
	if !parsedStatus.Repos[0].DetachedHead || parsedStatus.Repos[0].Branch != "(detached)" {
		t.Errorf("expected detached_head=true and branch=(detached), got %+v", parsedStatus.Repos[0])
	}
	code, detDiffText, stderr := runTestApp(t, cfgPath, rt, "diff", "s-review")
	if code != ExitSuccess {
		t.Fatalf("work diff detached failed (%d): %s", code, stderr)
	}
	if !strings.Contains(detDiffText, "detached HEAD") {
		t.Errorf("work diff text should clearly report detached HEAD, got:\n%s", detDiffText)
	}

	// 7. Sanitize ANSI escape sequences in InspectionError when exporter fails.
	rt.expMu.Lock()
	rt.failEphemeral = ExitError{Code: 128, Err: errors.New("git failed")}
	rt.failStderr = "boom \x1b[31mevil\x1b[0m\roverwrite"
	rt.expMu.Unlock()
	code, errStText, _ := runTestApp(t, cfgPath, rt, "status", "s-review")
	if code != ExitSuccess {
		t.Fatalf("work status with inspection error exit = %d, want 0", code)
	}
	if strings.ContainsAny(errStText, "\x1b\r") || !strings.Contains(errStText, `\x1b[31m`) {
		t.Errorf("InspectionError must sanitize ANSI escapes, got:\n%q", errStText)
	}
}

func TestExporterTrackedEditNotHiddenAndGitignoredNestedAllowed(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	fakeHome := filepath.Join(tmp, "home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHome)

	srcRepo := filepath.Join(tmp, "fixture-repo")
	initTestRepo(t, srcRepo)
	if err := os.WriteFile(filepath.Join(srcRepo, ".gitignore"), []byte("scratch/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcRepo, "src"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcRepo, "src", "service.go"), []byte("package src\nconst Mode = \"safe\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, srcRepo, "add", ".gitignore", "src/service.go"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, srcRepo, "commit", "-m", "add service"); err != nil {
		t.Fatal(err)
	}

	stateRoot := filepath.Join(tmp, "state")
	cfgPath := filepath.Join(tmp, "cfg", "config.toml")
	writeTestWorkConfig(t, cfgPath, "[container]\nruntime=\"docker\"\nbase_image=\"work-base:debian13-mise\"\nshell=\"/bin/bash\"\n[state]\nroot=\""+stateRoot+"\"\n")

	rt := newFakeLifecycleRuntime(t)
	if code, _, stderr := runTestApp(t, cfgPath, rt, "on", "exp-check", srcRepo, "-d"); code != ExitSuccess {
		t.Fatalf("work on failed (%d): %s", code, stderr)
	}
	wsPath := filepath.Join(stateRoot, "sessions", "exp-check", "workspace")

	// 1. Editing a tracked file while an empty .git dir sits in the same directory
	// MUST still be visible in work status and work diff.
	if err := os.WriteFile(filepath.Join(wsPath, "src", "service.go"), []byte("package src\nconst Mode = \"EDITED\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsPath, "src", ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	code, diffJSON, stderr := runTestApp(t, cfgPath, rt, "diff", "exp-check", "--json")
	if code != ExitSuccess {
		t.Fatalf("work diff with nested empty .git failed (%d): %s", code, stderr)
	}
	if !strings.Contains(diffJSON, "EDITED") {
		t.Fatalf("expected tracked file edit to appear in uncommitted diff, got:\n%s", diffJSON)
	}
	_ = os.RemoveAll(filepath.Join(wsPath, "src", ".git"))

	// 2. An unborn nested git repo inside a .gitignore directory must NOT crash work diff.
	if err := os.MkdirAll(filepath.Join(wsPath, "scratch", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, filepath.Join(wsPath, "scratch", "sub"), "init", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	code, _, stderr = runTestApp(t, cfgPath, rt, "diff", "exp-check")
	if code != ExitSuccess {
		t.Fatalf("work diff with gitignored unborn nested repo failed (%d): %s", code, stderr)
	}
}
