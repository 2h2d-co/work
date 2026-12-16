package work

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFinalIntOnPlanUsesEffectiveBaseAndBranchCommitForDepsAndConfig(t *testing.T) {
	ctx := context.Background()
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	cfgPath := filepath.Join(home, "config.toml")
	repo := initTestGitRepoAt(t, filepath.Join(t.TempDir(), "plan-base-repo"))

	// Base commit ("old"): no uv.lock, work.toml has only a port (8080) and no hooks.
	oldCfg := "ports = [\"api:8080\"]\n"
	if err := os.WriteFile(filepath.Join(repo, "work.toml"), []byte(oldCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", "work.toml"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-m", "old config without uv.lock"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "branch", "old"); err != nil {
		t.Fatal(err)
	}

	// Main commit: adds uv.lock + pyproject.toml and changes work.toml to include hooks + port 9090.
	mainCfg := "ports = [\"api:9090\"]\n\n[hooks]\non_start = [\"echo from-main\"]\n"
	if err := os.WriteFile(filepath.Join(repo, "work.toml"), []byte(mainCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "pyproject.toml"), []byte("[project]\nname = \"demo\"\nversion = \"0.1.0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "uv.lock"), []byte("version = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "add", "work.toml", "pyproject.toml", "uv.lock"); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(ctx, repo, "commit", "-m", "main adds uv.lock and hooks"); err != nil {
		t.Fatal(err)
	}

	fakeRT := newFakeRuntime()
	runCLI := func(args ...string) (string, string, int) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, map[string]containerRuntime{runtimeDocker: fakeRT}, nil)
		code := app.execute(append([]string{"--config", cfgPath}, args...))
		return out.String(), errOut.String(), code
	}
	if _, errStr, code := runCLI("init", "--runtime", "docker"); code != ExitSuccess {
		t.Fatalf("init failed (%d): %s", code, errStr)
	}

	assertOldPlan := func(label string, args ...string) {
		t.Helper()
		out, errStr, code := runCLI(args...)
		if code != ExitSuccess {
			t.Fatalf("%s failed (%d): %s", label, code, errStr)
		}
		var plan onPlanOutput
		if err := json.Unmarshal([]byte(out), &plan); err != nil {
			t.Fatalf("%s invalid json (%v): %s", label, err, out)
		}
		if len(plan.DepsPlan) != 0 {
			t.Fatalf("%s expected zero deps_plan items for commit without uv.lock, got %+v", label, plan.DepsPlan)
		}
		if plan.HooksConfigured || plan.TrustRequired {
			t.Fatalf("%s expected old work.toml without hooks/trust, got hooks=%v trust_required=%v", label, plan.HooksConfigured, plan.TrustRequired)
		}
		if len(plan.Ports) != 1 || plan.Ports[0].ContainerPort != 8080 {
			t.Fatalf("%s expected port 8080 from old work.toml, got %+v", label, plan.Ports)
		}
	}

	// 1. Explicit --base old: must report zero auto-uv and read old's work.toml.
	assertOldPlan("--base old", "on", "preview", "--workspace", repo, "--plan", "--json", "--base", "old")

	// 2. Existing --branch old (without --base): matches effectiveOnConfigRef and reads old's tree & work.toml.
	assertOldPlan("--branch old", "on", "preview-branch", "--workspace", repo, "--plan", "--json", "--branch", "old")

	// 3. Default main: sees auto-uv, hooks, trust_required, and port 9090.
	out, errStr, code := runCLI("on", "preview-main", "--workspace", repo, "--plan", "--json")
	if code != ExitSuccess {
		t.Fatalf("main plan failed (%d): %s", code, errStr)
	}
	var mainPlan onPlanOutput
	if err := json.Unmarshal([]byte(out), &mainPlan); err != nil {
		t.Fatalf("main plan invalid json (%v): %s", err, out)
	}
	if len(mainPlan.DepsPlan) != 1 || mainPlan.DepsPlan[0].Target != "auto-uv" {
		t.Fatalf("expected auto-uv on main, got %+v", mainPlan.DepsPlan)
	}
	if !mainPlan.HooksConfigured || !mainPlan.TrustRequired {
		t.Fatalf("expected hooks & trust_required on main, got hooks=%v trust_required=%v", mainPlan.HooksConfigured, mainPlan.TrustRequired)
	}
	if len(mainPlan.Ports) != 1 || mainPlan.Ports[0].ContainerPort != 9090 {
		t.Fatalf("expected port 9090 from main work.toml, got %+v", mainPlan.Ports)
	}
}

func TestFinalIntQuarantineFailedAttachedRepoRefusesIntermediateSymlink(t *testing.T) {
	sessionDir := t.TempDir()
	wsDir := filepath.Join(sessionDir, "workspace")
	manifestDir := filepath.Join(sessionDir, "manifest")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(manifestDir, 0o700); err != nil {
		t.Fatal(err)
	}

	manifestFile := filepath.Join(manifestDir, "session.json")
	const manifestContent = "{\"version\":1,\"session\":\"keep\"}\n"
	if err := os.WriteFile(manifestFile, []byte(manifestContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// Container plants intermediate symlink: workspace/apps -> ../manifest.
	if err := os.Symlink("../manifest", filepath.Join(wsDir, "apps")); err != nil {
		t.Fatal(err)
	}

	session := sessionRecord{
		ID:            "sess-1",
		Name:          "quarantine-test",
		WorkspaceMode: workspaceModeWorkspace,
		RepoPath:      wsDir,
	}

	// 1. Intermediate symlink workspace/apps -> ../manifest must be refused and leave manifest untouched.
	recoveryPath, err := quarantineFailedAttachedRepo(sessionDir, session, attachedRepo{
		Name:         "apps/session.json",
		WorktreePath: filepath.Join(wsDir, "apps", "session.json"),
	})
	if err == nil {
		t.Fatalf("expected quarantineFailedAttachedRepo to refuse intermediate symlink, got recoveryPath=%q", recoveryPath)
	}
	if recoveryPath != "" {
		t.Fatalf("expected empty recoveryPath on error, got %q", recoveryPath)
	}
	gotManifest, readErr := os.ReadFile(filepath.Clean(manifestFile))
	if readErr != nil {
		t.Fatalf("manifest/session.json must remain intact after refused quarantine: %v", readErr)
	}
	if string(gotManifest) != manifestContent {
		t.Fatalf("manifest/session.json modified: got %q", string(gotManifest))
	}
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".failed-attach-") {
			t.Fatalf("unexpected quarantine artifact created: %s", entry.Name())
		}
	}

	// 2. Leaf symlink inside a real intermediate directory must also be refused.
	realParent := filepath.Join(wsDir, "real-apps")
	if err := os.MkdirAll(realParent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../manifest", filepath.Join(realParent, "api")); err != nil {
		t.Fatal(err)
	}
	if _, err := quarantineFailedAttachedRepo(sessionDir, session, attachedRepo{
		Name:         "real-apps/api",
		WorktreePath: filepath.Join(realParent, "api"),
	}); err == nil {
		t.Fatal("expected quarantineFailedAttachedRepo to refuse leaf symlink")
	}
	if _, statErr := os.Stat(manifestFile); statErr != nil {
		t.Fatalf("manifest/session.json must remain intact after refused leaf symlink: %v", statErr)
	}

	// 3. Legitimate real nested repository directory quarantines cleanly via FD-pinned Renameat.
	realRepoDir := filepath.Join(realParent, "web")
	if err := os.MkdirAll(realRepoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realRepoDir, "WIP.txt"), []byte("unsaved container work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	recoveryPath, err = quarantineFailedAttachedRepo(sessionDir, session, attachedRepo{
		Name:         "real-apps/web",
		WorktreePath: realRepoDir,
	})
	if err != nil {
		t.Fatalf("expected real nested repo quarantine to succeed, got err: %v", err)
	}
	if recoveryPath == "" || !strings.HasPrefix(filepath.Base(recoveryPath), ".failed-attach-real-apps_web-") {
		t.Fatalf("unexpected recoveryPath %q", recoveryPath)
	}
	gotWIP, err := os.ReadFile(filepath.Clean(filepath.Join(recoveryPath, "WIP.txt")))
	if err != nil || string(gotWIP) != "unsaved container work\n" {
		t.Fatalf("expected quarantined WIP.txt preserved, err=%v got=%q", err, string(gotWIP))
	}
	if _, statErr := os.Stat(realRepoDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected original repo dir moved out of workspace, statErr=%v", statErr)
	}
	if _, statErr := os.Stat(manifestFile); statErr != nil {
		t.Fatalf("manifest/session.json must remain intact: %v", statErr)
	}
}
