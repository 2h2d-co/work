package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func setupAllHostsTestEnv(t *testing.T, hostsTOML string) (string, *fakeRuntime) {
	t.Helper()

	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	initCmd := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	initCmd.SetArgs([]string{"--config", configPath, "init"})
	if err := initCmd.Execute(); err != nil {
		t.Fatal(err)
	}

	if strings.TrimSpace(hostsTOML) != "" {
		cfgRoot, err := os.OpenRoot(filepath.Dir(configPath))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cfgRoot.Close() }()
		existing, err := cfgRoot.ReadFile("config.toml")
		if err != nil {
			t.Fatal(err)
		}
		updated := string(existing) + "\n" + hostsTOML + "\n"
		if err := cfgRoot.WriteFile("config.toml", []byte(updated), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	rt := newFakeRuntime()
	return configPath, rt
}

func seedAllHostsLocalSessions(t *testing.T, configPath string, rt *fakeRuntime, sessions []sessionRecord) {
	t.Helper()

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	root, err := cfg.StateRootPath()
	if err != nil {
		t.Fatal(err)
	}
	store, err := openStateStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := store.close(); closeErr != nil {
			t.Errorf("close state store: %v", closeErr)
		}
	}()

	now := time.Unix(1_800_000_000, 0)
	project := projectRecord{
		Key:        "project-local",
		SourcePath: "/tmp/local-project",
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	for _, sess := range sessions {
		sess.ProjectKey = project.Key
		sess.SourcePath = project.SourcePath
		if sess.CreatedAt.IsZero() {
			sess.CreatedAt = now
		}
		if sess.UpdatedAt.IsZero() {
			sess.UpdatedAt = now
		}
		if err := store.createSession(t.Context(), project, sess); err != nil {
			t.Fatal(err)
		}
		if rt != nil && sess.ContainerName != "" {
			rt.states[sess.ContainerName] = containerState(sess.Status)
		}
	}
}

func TestAllHostsFlagValidation(t *testing.T) {
	configPath, rt := setupAllHostsTestEnv(t, "")
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "list rejects --host with --all-hosts",
			args:    []string{"--config", configPath, "list", "--all-hosts", "--host", "devbox"},
			wantErr: "--all-hosts cannot be combined with --host",
		},
		{
			name:    "list rejects --host local with --all-hosts",
			args:    []string{"--config", configPath, "list", "--all-hosts", "--host", "local"},
			wantErr: "--all-hosts cannot be combined with --host",
		},
		{
			name:    "status rejects --host with --all-hosts",
			args:    []string{"--config", configPath, "status", "--all-hosts", "--host", "devbox"},
			wantErr: "--all-hosts cannot be combined with --host",
		},
		{
			name:    "status rejects positional SESSION with --all-hosts",
			args:    []string{"--config", configPath, "status", "--all-hosts", "my-session"},
			wantErr: "--all-hosts cannot be combined with a SESSION argument",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, runtimes, func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, _, _ io.Writer) error {
				t.Fatal("remote runner should not be called on invalid flags")
				return nil
			})
			cmd := app.buildRootCommand()
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Execute(%v) error = %v, want substring %q", tc.args, err, tc.wantErr)
			}
			if gotCode := ExitCodeForError(err); gotCode != ExitUsage {
				t.Fatalf("ExitCodeForError(%v) = %d, want %d", tc.args, gotCode, ExitUsage)
			}
			if gotErrCode := ErrorCodeForError(err); gotErrCode != ErrCodeInvalidArgument {
				t.Fatalf("ErrorCodeForError(%v) = %q, want %q", tc.args, gotErrCode, ErrCodeInvalidArgument)
			}
		})
	}
}

func TestListAllHostsPartialFailureJSONAndText(t *testing.T) {
	hostsTOML := `
[hosts.alpha-box]
ssh = "ssh-alpha.invalid"
forward_agent = true

[hosts.offline-box]
ssh = "ssh-offline.invalid"
`
	configPath, rt := setupAllHostsTestEnv(t, hostsTOML)

	seedAllHostsLocalSessions(t, configPath, rt, []sessionRecord{
		{
			ID:                   "loc-2",
			Name:                 "zeta",
			RepoPath:             "/state/local/zeta",
			HomePath:             "/state/local/zeta/home",
			LogsPath:             "/state/local/zeta/logs",
			ContainerProjectPath: "/dev/zeta",
			ContainerHome:        "/home/work",
			ContainerName:        "work-loc-2",
			Runtime:              runtimeDocker,
			WorkspaceMode:        workspaceModeWorktree,
			Image:                defaultBuiltImage,
			Shell:                "/bin/bash",
			Branch:               "work/zeta",
			Status:               sessionStatusRunning,
		},
		{
			ID:                   "loc-1",
			Name:                 "beta",
			RepoPath:             "/state/local/beta",
			HomePath:             "/state/local/beta/home",
			LogsPath:             "/state/local/beta/logs",
			ContainerProjectPath: "/dev/beta",
			ContainerHome:        "/home/work",
			ContainerName:        "work-loc-1",
			Runtime:              runtimeDocker,
			WorkspaceMode:        workspaceModeWorkspace,
			Image:                defaultBuiltImage,
			Shell:                "/bin/bash",
			Branch:               "work/beta",
			Status:               sessionStatusRunning,
		},
	})
	// Simulate live container reconciliation noticing loc-2 is stopped.
	rt.states["work-loc-2"] = containerStateStopped

	remoteFn := func(ctx context.Context, host string, allocateTTY bool, args []string, _ io.Reader, stdout, stderr io.Writer) error {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			return errors.New("expected per-host timeout deadline on context")
		}
		if allocateTTY {
			return errors.New("unexpected TTY allocation for list --all-hosts")
		}
		if !slices.Equal(args, prependClientProtocolArgs([]string{"list", "--json"})) {
			return fmt.Errorf("unexpected remote args: %v", args)
		}
		switch host {
		case "ssh-alpha.invalid":
			remoteItems := []sessionJSONOutput{
				{
					ID:            "rem-2",
					Name:          "zebra",
					Runtime:       runtimeDocker,
					Host:          "local",
					WorkspaceMode: workspaceModeWorktree,
					ContainerPath: "/dev/zebra",
					WorkspacePath: "/remote/zebra",
					Branch:        "work/zebra",
					Status:        sessionStatusRunning,
				},
				{
					ID:            "rem-1",
					Name:          "aardvark",
					Runtime:       runtimeDocker,
					Host:          "local",
					WorkspaceMode: workspaceModeWorktree,
					ContainerPath: "/dev/aardvark",
					WorkspacePath: "/remote/aardvark",
					Branch:        "work/aardvark",
					Status:        sessionStatusStopped,
				},
			}
			return json.NewEncoder(stdout).Encode(remoteItems)
		case "ssh-offline.invalid":
			_, _ = fmt.Fprintln(stderr, "ssh: connect to host ssh-offline.invalid: Connection refused")
			return errors.New("ssh exited with exit status 255")
		default:
			return fmt.Errorf("unexpected remote host %q", host)
		}
	}

	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	t.Run("json", func(t *testing.T) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, remoteFn)
		cmd := app.buildRootCommand()
		cmd.SetArgs([]string{"--config", configPath, "list", "--all-hosts", "--json"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("list --all-hosts --json failed: %v", err)
		}
		if errOut.Len() != 0 {
			t.Fatalf("expected empty stderr in --json mode, got %q", errOut.String())
		}

		var got allHostsListOutput
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal list --all-hosts --json: %v\nraw: %s", err, out.String())
		}
		if len(got.Sessions) != 4 {
			t.Fatalf("len(sessions) = %d, want 4: %+v", len(got.Sessions), got.Sessions)
		}

		wantOrder := []struct {
			host   string
			name   string
			status string
		}{
			{"local", "beta", sessionStatusRunning},
			{"local", "zeta", sessionStatusStopped},
			{"alpha-box", "aardvark", sessionStatusStopped},
			{"alpha-box", "zebra", sessionStatusRunning},
		}
		for i, want := range wantOrder {
			s := got.Sessions[i]
			if s.Host != want.host || s.Name != want.name || s.Status != want.status {
				t.Fatalf("session[%d] = {host:%q name:%q status:%q}, want %+v", i, s.Host, s.Name, s.Status, want)
			}
		}

		if len(got.HostErrors) != 1 {
			t.Fatalf("host_errors = %+v, want exactly offline-box", got.HostErrors)
		}
		if !strings.Contains(got.HostErrors["offline-box"], "Connection refused") {
			t.Fatalf("host_errors[offline-box] = %q, want Connection refused", got.HostErrors["offline-box"])
		}
	})

	t.Run("text", func(t *testing.T) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, remoteFn)
		cmd := app.buildRootCommand()
		cmd.SetArgs([]string{"--config", configPath, "list", "--all-hosts"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("list --all-hosts failed: %v", err)
		}

		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if len(lines) != 5 {
			t.Fatalf("expected header + 4 rows, got %d lines:\n%s", len(lines), out.String())
		}
		headerFields := strings.Fields(lines[0])
		wantHeaders := []string{"HOST", "ID", "NAME", "RUNTIME", "MODE", "STATUS", "BRANCH", "CONTAINER_PATH", "WORKSPACE"}
		if !slices.Equal(headerFields, wantHeaders) {
			t.Fatalf("header = %v, want %v", headerFields, wantHeaders)
		}

		wantRows := [][2]string{
			{"local", "beta"},
			{"local", "zeta"},
			{"alpha-box", "aardvark"},
			{"alpha-box", "zebra"},
		}
		for i, want := range wantRows {
			fields := strings.Fields(lines[i+1])
			if len(fields) < 3 || fields[0] != want[0] || fields[2] != want[1] {
				t.Fatalf("row %d = %q, want host=%q name=%q", i, lines[i+1], want[0], want[1])
			}
		}

		if !strings.Contains(errOut.String(), "offline-box") || !strings.Contains(errOut.String(), "Connection refused") {
			t.Fatalf("expected offline-box warning on stderr, got %q", errOut.String())
		}
	})
}

func TestStatusAllHostsPartialFailureJSONAndText(t *testing.T) {
	hostsTOML := `
[hosts.alpha-box]
ssh = "ssh-alpha.invalid"

[hosts.offline-box]
ssh = "ssh-offline.invalid"
`
	configPath, rt := setupAllHostsTestEnv(t, hostsTOML)

	seedAllHostsLocalSessions(t, configPath, rt, []sessionRecord{
		{
			ID:                   "loc-s1",
			Name:                 "local-api",
			RepoPath:             "/state/local/api",
			HomePath:             "/state/local/api/home",
			LogsPath:             "/state/local/api/logs",
			ContainerProjectPath: "/dev/api",
			ContainerHome:        "/home/work",
			ContainerName:        "work-loc-s1",
			Runtime:              runtimeDocker,
			WorkspaceMode:        workspaceModeWorktree,
			Image:                defaultBuiltImage,
			Shell:                "/bin/bash",
			Branch:               "work/local-api",
			Status:               sessionStatusRunning,
		},
	})
	rt.ports["work-loc-s1"] = []publishedPort{
		{
			Name:          "web",
			ContainerPort: 3000,
			HostIP:        "127.0.0.1",
			HostPort:      49152,
			URL:           "http://127.0.0.1:49152",
		},
	}

	remoteFn := func(ctx context.Context, host string, allocateTTY bool, args []string, _ io.Reader, stdout, stderr io.Writer) error {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			return errors.New("expected per-host timeout deadline on context")
		}
		if allocateTTY {
			return errors.New("unexpected TTY allocation for status --all-hosts")
		}
		if !slices.Equal(args, prependClientProtocolArgs([]string{"status", "--json"})) {
			return fmt.Errorf("unexpected remote args: %v", args)
		}
		switch host {
		case "ssh-alpha.invalid":
			remoteStatuses := []sessionStatusOutput{
				{
					ID:            "rem-s2",
					Name:          "worker-b",
					Runtime:       runtimeDocker,
					Host:          "local",
					ContainerPath: "/dev/worker-b",
					Branch:        "work/worker-b",
					Status:        sessionStatusRunning,
					Repos:         []repoGitStatus{{Name: "worker", Branch: "work/worker-b", Dirty: true, Unstaged: 2}},
				},
				{
					ID:            "rem-s1",
					Name:          "worker-a",
					Runtime:       runtimeDocker,
					Host:          "local",
					ContainerPath: "/dev/worker-a",
					Branch:        "work/worker-a",
					Status:        sessionStatusStopped,
					Repos:         []repoGitStatus{},
				},
			}
			return json.NewEncoder(stdout).Encode(remoteStatuses)
		case "ssh-offline.invalid":
			_, _ = fmt.Fprintln(stderr, "ssh: Could not resolve hostname ssh-offline.invalid")
			return errors.New("ssh exited with exit status 255")
		default:
			return fmt.Errorf("unexpected remote host %q", host)
		}
	}

	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	t.Run("json", func(t *testing.T) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, remoteFn)
		cmd := app.buildRootCommand()
		cmd.SetArgs([]string{"--config", configPath, "status", "--all-hosts", "--json"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("status --all-hosts --json failed: %v", err)
		}
		if errOut.Len() != 0 {
			t.Fatalf("expected empty stderr in --json mode, got %q", errOut.String())
		}

		var got allHostsStatusOutput
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal status --all-hosts --json: %v\nraw: %s", err, out.String())
		}
		if len(got.Sessions) != 3 {
			t.Fatalf("len(sessions) = %d, want 3: %+v", len(got.Sessions), got.Sessions)
		}
		wantOrder := [][2]string{
			{"local", "local-api"},
			{"alpha-box", "worker-a"},
			{"alpha-box", "worker-b"},
		}
		for i, want := range wantOrder {
			if got.Sessions[i].Host != want[0] || got.Sessions[i].Name != want[1] {
				t.Fatalf("session[%d] = {host:%q name:%q}, want %v", i, got.Sessions[i].Host, got.Sessions[i].Name, want)
			}
		}
		if len(got.Sessions[0].Ports) != 1 || got.Sessions[0].Ports[0].HostPort != 49152 {
			t.Fatalf("expected local session published ports, got %+v", got.Sessions[0].Ports)
		}
		if len(got.HostErrors) != 1 || !strings.Contains(got.HostErrors["offline-box"], "Could not resolve hostname") {
			t.Fatalf("host_errors = %+v", got.HostErrors)
		}
	})

	t.Run("text", func(t *testing.T) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, remoteFn)
		cmd := app.buildRootCommand()
		cmd.SetArgs([]string{"--config", configPath, "status", "--all-hosts"})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("status --all-hosts failed: %v", err)
		}

		text := out.String()
		localIdx := strings.Index(text, "[local] Session: local-api (loc-s1) [running]")
		workerAIdx := strings.Index(text, "[alpha-box] Session: worker-a (rem-s1) [stopped]")
		workerBIdx := strings.Index(text, "[alpha-box] Session: worker-b (rem-s2) [running]")
		if localIdx < 0 || workerAIdx < 0 || workerBIdx < 0 {
			t.Fatalf("missing expected host-prefixed session headers in output:\n%s", text)
		}
		if localIdx >= workerAIdx || workerAIdx >= workerBIdx {
			t.Fatalf("unexpected status output ordering:\n%s", text)
		}
		if !strings.Contains(errOut.String(), "offline-box") || !strings.Contains(errOut.String(), "Could not resolve hostname") {
			t.Fatalf("expected offline-box warning on stderr, got %q", errOut.String())
		}
	})
}

func TestAllHostsEmptyJSONOmitsHostErrorsAndNonNullArray(t *testing.T) {
	hostsTOML := `
[hosts.clean-box]
ssh = "ssh-clean.invalid"
`
	configPath, rt := setupAllHostsTestEnv(t, hostsTOML)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	remoteFn := func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, stdout, _ io.Writer) error {
		_, err := fmt.Fprintln(stdout, "[]")
		return err
	}

	for _, subcmd := range []string{"list", "status"} {
		t.Run(subcmd, func(t *testing.T) {
			var out, errOut bytes.Buffer
			app := newTestAppWithFakes(&out, &errOut, runtimes, remoteFn)
			cmd := app.buildRootCommand()
			cmd.SetArgs([]string{"--config", configPath, subcmd, "--all-hosts", "--json"})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("%s --all-hosts --json failed: %v", subcmd, err)
			}
			raw := strings.TrimSpace(out.String())
			if raw != `{"sessions":[]}` {
				t.Fatalf("%s --all-hosts --json = %s, want %s", subcmd, raw, `{"sessions":[]}`)
			}
			if errOut.Len() != 0 {
				t.Fatalf("unexpected stderr: %q", errOut.String())
			}
		})
	}
}

func TestAllHostsMalformedRemoteJSONRecordedAsHostError(t *testing.T) {
	hostsTOML := `
[hosts.broken-box]
ssh = "ssh-broken.invalid"
`
	configPath, rt := setupAllHostsTestEnv(t, hostsTOML)
	runtimes := map[string]containerRuntime{runtimeDocker: rt}

	remoteFn := func(_ context.Context, _ string, _ bool, _ []string, _ io.Reader, stdout, _ io.Writer) error {
		_, err := fmt.Fprintln(stdout, "not-valid-json")
		return err
	}

	var out, errOut bytes.Buffer
	app := newTestAppWithFakes(&out, &errOut, runtimes, remoteFn)
	cmd := app.buildRootCommand()
	cmd.SetArgs([]string{"--config", configPath, "list", "--all-hosts", "--json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("list --all-hosts --json failed: %v", err)
	}
	var got allHostsListOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Sessions) != 0 {
		t.Fatalf("expected 0 sessions, got %+v", got.Sessions)
	}
	if !strings.Contains(got.HostErrors["broken-box"], "parse remote list JSON") {
		t.Fatalf("expected JSON parse error in host_errors, got %+v", got.HostErrors)
	}
}

func TestFanOutAllHostsBoundedConcurrencyAndTimeout(t *testing.T) {
	targets := []allHostsTarget{
		{alias: "local", local: true},
		{alias: "box-1", sshTarget: "box-1"},
		{alias: "box-2", sshTarget: "box-2"},
		{alias: "box-3", sshTarget: "box-3"},
		{alias: "box-4", sshTarget: "box-4"},
		{alias: "hanging-box", sshTarget: "hanging-box"},
	}

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32

	items, hostErrors := fanOutAllHosts(t.Context(), targets, 2, 60*time.Millisecond, func(hostCtx context.Context, target allHostsTarget) ([]string, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		if target.alias == "hanging-box" {
			<-hostCtx.Done()
			return nil, hostCtx.Err()
		}
		time.Sleep(15 * time.Millisecond)
		return []string{target.alias}, nil
	})

	if peak := maxInFlight.Load(); peak > 2 {
		t.Fatalf("max concurrent queries = %d, exceeded bound 2", peak)
	}
	if peak := maxInFlight.Load(); peak < 2 {
		t.Fatalf("max concurrent queries = %d, expected parallel execution", peak)
	}
	if len(items) != 5 {
		t.Fatalf("len(items) = %d, want 5: %v", len(items), items)
	}
	if len(hostErrors) != 1 || !strings.Contains(hostErrors["hanging-box"], context.DeadlineExceeded.Error()) {
		t.Fatalf("hostErrors = %+v, want deadline exceeded for hanging-box", hostErrors)
	}
}
