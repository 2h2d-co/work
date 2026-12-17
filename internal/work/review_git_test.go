package work

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// localExporterRuntime executes the exact production exporterScript locally in
// a temp directory (replacing /work and /tmp paths) while asserting that the
// caller requested airgapped --network none, --read-only, and :ro /work mount.
type localExporterRuntime struct {
	t            *testing.T
	lastSpec     containerEphemeralSpec
	ephemeralRun int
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
func (f *localExporterRuntime) Exec(_ context.Context, _ containerExecSpec, _ io.Reader, _ io.Writer, _ io.Writer) error {
	return nil
}
func (f *localExporterRuntime) Remove(_ context.Context, _ string) error { return nil }

func (f *localExporterRuntime) RunEphemeral(ctx context.Context, spec containerEphemeralSpec, stdout io.Writer, stderr io.Writer) error {
	f.t.Helper()
	f.lastSpec = spec
	f.ephemeralRun++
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
	for _, needle := range []string{
		"committed-backdoor",
		"SPOOFED-ASSUME-UNCHANGED",
		"SPOOFED-CLEAN-FILTER",
		"SPOOFED-EXCLUDE",
		"SPOOFED-GITIGNORE-TRACKED",
	} {
		if !strings.Contains(diffOut.Diff, needle) {
			t.Errorf("diff missed %q:\n%s", needle, diffOut.Diff)
		}
	}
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
	if _, err := fetchRepoViaExporter(ctx, rt, defaultBuiltImage, sessionDir, repo, "main", false); err == nil {
		t.Fatalf("expected refusal when fetching into checked-out host branch main")
	}

	// 2. Refuse invalid branch names (HEAD, @, @{-1}, leading dash).
	for _, bad := range []string{"HEAD", "@", "@{-1}", "-bad"} {
		if _, err := fetchRepoViaExporter(ctx, rt, defaultBuiltImage, sessionDir, repo, bad, false); err == nil {
			t.Errorf("expected invalid branch %q to be rejected", bad)
		}
	}

	// 3. Normal fetch into default session branch work/demo succeeds.
	res, err := fetchRepoViaExporter(ctx, rt, defaultBuiltImage, sessionDir, repo, "", false)
	if err != nil {
		t.Fatalf("fetchRepoViaExporter: %v", err)
	}
	if res.TargetBranch != "work/demo" || res.Commit != featSHA || !res.Updated {
		t.Fatalf("unexpected fetch result: %+v", res)
	}

	// 4. Detached HEAD in session refuses without explicit --branch, succeeds with --branch.
	if _, err := runGit(ctx, wsDir, "checkout", "--detach", featSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := fetchRepoViaExporter(ctx, rt, defaultBuiltImage, sessionDir, repo, "", false); err == nil {
		t.Fatalf("expected detached HEAD fetch without --branch to fail")
	}
	resDetached, err := fetchRepoViaExporter(ctx, rt, defaultBuiltImage, sessionDir, repo, "review/detached", false)
	if err != nil {
		t.Fatalf("detached fetch with explicit --branch failed: %v", err)
	}
	if resDetached.TargetBranch != "review/detached" || resDetached.Commit != featSHA {
		t.Fatalf("unexpected detached fetch result: %+v", resDetached)
	}
}
