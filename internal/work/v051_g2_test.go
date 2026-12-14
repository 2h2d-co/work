package work

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func parseGitConfigEnvPairs(env []string) map[string][]string {
	keys := make(map[string]string)
	vals := make(map[string]string)
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if idx, found := strings.CutPrefix(k, "GIT_CONFIG_KEY_"); found {
			keys[idx] = v
		} else if idx, found := strings.CutPrefix(k, "GIT_CONFIG_VALUE_"); found {
			vals[idx] = v
		}
	}
	out := make(map[string][]string, len(keys))
	for idx, key := range keys {
		out[key] = append(out[key], vals[idx])
	}
	return out
}

func TestV051MiseLayeringAndContainerfile(t *testing.T) {
	ctx := context.Background()
	repo := initTestGitRepo(t)
	stateRoot := filepath.Join(t.TempDir(), "state")

	cfg := &Config{
		Container: ContainerConfig{
			Runtime:       runtimeDocker,
			BaseImage:     defaultBuiltImage,
			Shell:         "/bin/bash",
			CanonicalRoot: "/dev",
			Home:          "/home/work",
			ReadOnlyRoot:  true,
		},
		State: StateConfig{Root: stateRoot},
	}

	target, err := detectWorkspaceTarget(ctx, repo, false)
	if err != nil {
		t.Fatal(err)
	}
	session, sessionRoot := materializeTestSessionWorkspace(
		t, cfg, ProjectConfig{}, target, sessionCreateOptions{Name: "mise-layer"}, defaultBuiltImage,
	)
	defer cleanupSessionArtifacts(ctx, session, sessionRoot)

	spec, err := buildContainerStartSpec(ctx, cfg, ProjectConfig{}, session, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"MISE_SYSTEM_DATA_DIR=/mise",
		"MISE_DATA_DIR=/home/work/.local/share/mise",
		"MISE_STATE_DIR=/home/work/.local/state/mise",
		"PATH=/home/work/.local/share/mise/shims:/mise/shims:/usr/local/bin:/usr/bin:/bin",
	} {
		if !slices.Contains(spec.Env, want) {
			t.Fatalf("missing %q in container env: %v", want, spec.Env)
		}
	}

	// Custom container.home must propagate to MISE_DATA_DIR and PATH shim precedence.
	customSession := session
	customSession.ContainerHome = "/home/custom"
	customSpec, err := buildContainerStartSpec(ctx, cfg, ProjectConfig{}, customSession, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"MISE_SYSTEM_DATA_DIR=/mise",
		"MISE_DATA_DIR=/home/custom/.local/share/mise",
		"PATH=/home/custom/.local/share/mise/shims:/mise/shims:/usr/local/bin:/usr/bin:/bin",
	} {
		if !slices.Contains(customSpec.Env, want) {
			t.Fatalf("missing custom-home %q in container env: %v", want, customSpec.Env)
		}
	}

	// Verify embedded Containerfile sets runtime layering in ENV and login/interactive shells,
	// while keeping /mise as MISE_DATA_DIR during the image bake RUN step.
	cf := string(embeddedDefaultContainerfile)
	for _, want := range []string{
		"ENV MISE_SYSTEM_DATA_DIR=/mise",
		"ENV MISE_DATA_DIR=/home/work/.local/share/mise",
		"ENV PATH=/home/work/.local/share/mise/shims:/mise/shims:/usr/local/bin:/usr/bin:/bin",
		"/etc/profile.d/mise.sh",
		"/etc/bash.bashrc",
		"/etc/zsh/zshenv",
		`export MISE_SYSTEM_DATA_DIR="${MISE_SYSTEM_DATA_DIR:-/mise}"`,
		`export MISE_DATA_DIR="${MISE_DATA_DIR:-/home/work/.local/share/mise}"`,
		`export PATH="${MISE_DATA_DIR}/shims:${MISE_SYSTEM_DATA_DIR}/shims:$PATH"`,
		"export MISE_DATA_DIR=/mise;",
	} {
		if !strings.Contains(cf, want) {
			t.Fatalf("embedded debian13-mise.Containerfile missing %q", want)
		}
	}
}

func TestV051WritableCacheMountWithoutCacheRoot(t *testing.T) {
	// Even with an empty hostHome and no cache_root override, /cache itself must be mounted writable.
	emptyHome := t.TempDir()
	stateRoot := filepath.Join(t.TempDir(), "state")

	mounts, env := discoverHostCacheMounts(cacheMountOptions{HostHome: emptyHome, StateRoot: stateRoot, GOOS: "linux"})
	wantRoot := filepath.Join(stateRoot, "cache")
	if !slices.Contains(mounts, mountSpec{Source: wantRoot, Target: "/cache", ReadOnly: false}) {
		t.Fatalf("expected writable /cache mount from %s, got %+v", wantRoot, mounts)
	}
	for _, sub := range []string{"mise", filepath.Join("go", "build")} {
		if info, err := os.Stat(filepath.Join(wantRoot, sub)); err != nil || !info.IsDir() {
			t.Fatalf("expected subdir %s under %s: err=%v", sub, wantRoot, err)
		}
	}
	for _, wantEnv := range []string{
		"XDG_CACHE_HOME=/cache",
		"MISE_CACHE_DIR=/cache/mise",
		"GOCACHE=/cache/go/build",
		"UV_LINK_MODE=copy",
	} {
		if !slices.Contains(env, wantEnv) {
			t.Fatalf("missing %q in env: %v", wantEnv, env)
		}
	}

	// With host package caches present, /cache stays mounted writable AND host stores bind-mount cleanly
	// at /cache/<subpath> without duplicating MISE_CACHE_DIR.
	popHome := t.TempDir()
	hostMiseCache := filepath.Join(popHome, ".cache", "mise")
	hostNPMCache := filepath.Join(popHome, ".npm")
	hostGoModCache := filepath.Join(popHome, "go", "pkg", "mod")
	for _, dir := range []string{hostMiseCache, hostNPMCache, hostGoModCache} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	stateRoot2 := filepath.Join(t.TempDir(), "state2")
	mounts2, env2 := discoverHostCacheMounts(cacheMountOptions{HostHome: popHome, StateRoot: stateRoot2, GOOS: "linux"})
	if len(mounts2) == 0 || mounts2[0].Target != "/cache" || mounts2[0].ReadOnly {
		t.Fatalf("expected writable /cache root mount first, got %+v", mounts2)
	}
	for _, wantMount := range []mountSpec{
		{Source: hostMiseCache, Target: "/cache/mise"},
		{Source: hostNPMCache, Target: "/cache/npm"},
		{Source: hostGoModCache, Target: "/cache/go/pkg/mod"},
	} {
		if !slices.Contains(mounts2, wantMount) {
			t.Fatalf("missing host store mount %+v in %+v", wantMount, mounts2)
		}
	}
	miseCacheCount := 0
	for _, e := range env2 {
		if strings.HasPrefix(e, "MISE_CACHE_DIR=") {
			miseCacheCount++
		}
	}
	if miseCacheCount != 1 {
		t.Fatalf("expected MISE_CACHE_DIR exactly once, got %d in %v", miseCacheCount, env2)
	}
}

func TestV051ConditionalCommitGPGSign(t *testing.T) {
	ctx := context.Background()
	repo := initTestGitRepo(t)
	hostHome := t.TempDir()
	hostGitConfig := "[user]\n\tname = Ada Lovelace\n\temail = ada@example.invalid\n[commit]\n\tgpgsign = true\n[tag]\n\tgpgsign = true\n"
	if err := os.WriteFile(filepath.Join(hostHome, ".gitconfig"), []byte(hostGitConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	stateRoot := filepath.Join(t.TempDir(), "state")
	target, err := detectWorkspaceTarget(ctx, repo, false)
	if err != nil {
		t.Fatal(err)
	}

	buildSpec := func(sshCfg bool, sshAuthSock string) (containerStartSpec, string) {
		t.Helper()
		t.Setenv("SSH_AUTH_SOCK", sshAuthSock)
		cfg := &Config{
			Container: ContainerConfig{
				Runtime:       runtimeDocker,
				BaseImage:     defaultBuiltImage,
				Shell:         "/bin/bash",
				CanonicalRoot: "/dev",
				Home:          "/home/work",
				SSH:           sshCfg,
				ReadOnlyRoot:  true,
			},
			State: StateConfig{Root: stateRoot},
		}
		session, sessionRoot := materializeTestSessionWorkspace(
			t, cfg, ProjectConfig{}, target, sessionCreateOptions{Name: "gpg-check"}, defaultBuiltImage,
		)
		t.Cleanup(func() { cleanupSessionArtifacts(ctx, session, sessionRoot) })

		spec, err := buildContainerStartSpec(ctx, cfg, ProjectConfig{}, session, hostHome)
		if err != nil {
			t.Fatal(err)
		}
		return spec, session.HomePath
	}

	// 1. SSH enabled, but no SSH_AUTH_SOCK -> on macOS Docker, commit.gpgsign=false and
	//    tag.gpgsign=false are set at container creation; on Linux Docker, they are computed
	//    dynamically per-exec via GIT_CONFIG_PARAMETERS instead of frozen at creation.
	noSockSpec, noSockHome := buildSpec(true, "")
	noSockGit := parseGitConfigEnvPairs(noSockSpec.Env)
	if runtime.GOOS == "linux" {
		if _, frozen := noSockGit["commit.gpgsign"]; frozen {
			t.Fatalf("Linux Docker must not freeze commit.gpgsign at container creation when SSH is enabled: %+v", noSockGit)
		}
		execNoRelay := appendExecSSHEnvForOS("linux", runtimeDocker, true, nil, "")
		if !slices.Contains(execNoRelay, "GIT_CONFIG_PARAMETERS="+linuxUnsignedGitConfigParameters) {
			t.Fatalf("expected dynamic Linux unsigned commit override when relay is absent, got %v", execNoRelay)
		}
	} else {
		if !slices.Contains(noSockGit["commit.gpgsign"], "false") || !slices.Contains(noSockGit["tag.gpgsign"], "false") {
			t.Fatalf("expected commit.gpgsign=false and tag.gpgsign=false when SSH_AUTH_SOCK is empty, got %+v", noSockGit)
		}
	}
	copiedCfg, err := os.ReadFile(filepath.Clean(filepath.Join(noSockHome, ".gitconfig")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(copiedCfg), "name = Ada Lovelace") || !strings.Contains(string(copiedCfg), "email = ada@example.invalid") {
		t.Fatalf("expected user.name and user.email preserved in session .gitconfig:\n%s", string(copiedCfg))
	}

	// 2. SSH disabled even with SSH_AUTH_SOCK set -> commit.gpgsign=false and tag.gpgsign=false.
	sshOffSpec, _ := buildSpec(false, "/tmp/fake-ssh-agent.sock")
	sshOffGit := parseGitConfigEnvPairs(sshOffSpec.Env)
	if !slices.Contains(sshOffGit["commit.gpgsign"], "false") || !slices.Contains(sshOffGit["tag.gpgsign"], "false") {
		t.Fatalf("expected commit.gpgsign=false and tag.gpgsign=false when SSH is disabled, got %+v", sshOffGit)
	}

	// 3. SSH enabled AND SSH_AUTH_SOCK present -> leave user's signing preference intact.
	activeSpec, _ := buildSpec(true, "/tmp/fake-ssh-agent.sock")
	activeGit := parseGitConfigEnvPairs(activeSpec.Env)
	if _, overridden := activeGit["commit.gpgsign"]; overridden {
		t.Fatalf("commit.gpgsign must not be overridden when SSH agent is active: %+v", activeGit)
	}
	if _, overridden := activeGit["tag.gpgsign"]; overridden {
		t.Fatalf("tag.gpgsign must not be overridden when SSH agent is active: %+v", activeGit)
	}
}

func TestV051PitchforkDaemonNamesColliding63CharTerminates(t *testing.T) {
	longA := strings.Repeat("a", maxDNSLabelLen)
	boundaryHyphen := strings.Repeat("b", maxDNSLabelLen-5) + "-tail" // len == 63, hyphen at index 58

	ports := []publishedPort{
		{Name: longA, ContainerPort: 3000},
		{Name: longA, ContainerPort: 3000},
		{Name: longA, ContainerPort: 3000},
		{Name: longA, ContainerPort: 4000},
		{Name: boundaryHyphen, ContainerPort: 8080},
		{Name: boundaryHyphen, ContainerPort: 8080},
		{Name: boundaryHyphen, ContainerPort: 8080},
	}

	names := pitchforkDaemonNames(ports)
	if len(names) != len(ports) {
		t.Fatalf("len(names) = %d, want %d", len(names), len(ports))
	}

	seen := make(map[string]struct{}, len(names))
	for i, name := range names {
		if len(name) == 0 || len(name) > maxDNSLabelLen {
			t.Fatalf("names[%d] = %q has invalid len %d", i, name, len(name))
		}
		if strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") || strings.Contains(name, "--") {
			t.Fatalf("names[%d] = %q has invalid hyphen placement", i, name)
		}
		for _, r := range name {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				t.Fatalf("names[%d] = %q contains invalid DNS label char %q", i, name, r)
			}
		}
		if _, dup := seen[name]; dup {
			t.Fatalf("duplicate daemon name %q in %v", name, names)
		}
		seen[name] = struct{}{}
	}
}

func TestV051ParseAppleImageInspectID(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "apple container image inspect array with index digest",
			raw: `[
				{
					"name": "work-base:debian13-mise",
					"index": {
						"digest": "sha256:e7dcfab74f0cf104d08a345a3c9e9af011d53da3c0dfa4f3394821ed87ee11ed",
						"size": 2385,
						"mediaType": "application/vnd.oci.image.index.v1+json"
					},
					"variants": [
						{"config": {"digest": "sha256:111111"}}
					]
				}
			]`,
			want: "sha256:e7dcfab74f0cf104d08a345a3c9e9af011d53da3c0dfa4f3394821ed87ee11ed",
		},
		{
			name: "single object with index digest",
			raw:  `{"name":"work-base:debian13-mise","index":{"digest":"sha256:aaaa1111"}}`,
			want: "sha256:aaaa1111",
		},
		{
			name: "array with descriptor digest",
			raw:  `[{"reference":"work-base:debian13-mise","descriptor":{"digest":"sha256:bbbb2222"}}]`,
			want: "sha256:bbbb2222",
		},
		{
			name: "single object with top-level digest",
			raw:  `{"digest":"sha256:cccc3333"}`,
			want: "sha256:cccc3333",
		},
		{
			name: "array with top-level Id",
			raw:  `[{"Id":"sha256:dddd4444"}]`,
			want: "sha256:dddd4444",
		},
		{
			name: "array fallback to variant config digest",
			raw:  `[{"name":"work-base:debian13-mise","variants":[{"config":{"digest":"sha256:eeee5555"}}]}]`,
			want: "sha256:eeee5555",
		},
		{
			name: "empty array",
			raw:  `[]`,
			want: "",
		},
		{
			name: "empty string",
			raw:  "   ",
			want: "",
		},
		{
			name: "object with no digest",
			raw:  `[{"name":"work-base:debian13-mise"}]`,
			want: "",
		},
		{
			name: "invalid json",
			raw:  `not-json`,
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseAppleImageInspectID(tc.raw); got != tc.want {
				t.Fatalf("parseAppleImageInspectID() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestV051ReviewProfileEffectiveOfflineMetadata(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	repo := initTestGitRepo(t)
	fakeDocker := newFakeRuntime()
	runtimes := map[string]containerRuntime{runtimeDocker: fakeDocker}

	runCLI := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		app := newTestAppWithFakes(&out, &errOut, runtimes, nil)
		root := app.buildRootCommand()
		root.SetArgs(append([]string{"--config", configPath}, args...))
		err := root.Execute()
		return out.String(), err
	}

	if _, err := runCLI("init", "--runtime", "docker"); err != nil {
		t.Fatal(err)
	}

	// Create session with --profile review (without --offline).
	onOut, err := runCLI("on", "rev-offline", "--workspace", repo, "--profile", "review", "--detach", "--json")
	if err != nil {
		t.Fatalf("work on --profile review failed: %v", err)
	}
	var onJSON sessionJSONOutput
	if err := json.Unmarshal([]byte(onOut), &onJSON); err != nil {
		t.Fatal(err)
	}
	if onJSON.Profile != profileReview || !onJSON.Offline {
		t.Fatalf("work on --json = (profile=%q, offline=%v), want (review, true)", onJSON.Profile, onJSON.Offline)
	}
	if len(fakeDocker.startedSpecs) != 1 || fakeDocker.startedSpecs[0].Network != networkNone {
		t.Fatalf("review profile container must remain air-gapped (network=none): %+v", fakeDocker.startedSpecs)
	}

	// Verify SQLite persistence directly.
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
	defer func() { _ = store.close() }()

	sess, err := store.getSession(context.Background(), onJSON.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !sess.Offline {
		t.Fatalf("expected SQLite session.Offline=true for --profile review, got %+v", sess)
	}

	// Verify work status --json reports offline: true.
	statusOut, err := runCLI("status", "rev-offline", "--json")
	if err != nil {
		t.Fatalf("work status --json failed: %v", err)
	}
	var statusJSON sessionStatusOutput
	if err := json.Unmarshal([]byte(statusOut), &statusJSON); err != nil {
		t.Fatal(err)
	}
	if !statusJSON.Offline {
		t.Fatalf("work status --json expected offline=true, got %+v", statusJSON)
	}

	// Verify work list --json reports offline: true.
	listOut, err := runCLI("list", "--json")
	if err != nil {
		t.Fatalf("work list --json failed: %v", err)
	}
	var listJSON []sessionJSONOutput
	if err := json.Unmarshal([]byte(listOut), &listJSON); err != nil {
		t.Fatal(err)
	}
	if len(listJSON) != 1 || !listJSON[0].Offline {
		t.Fatalf("work list --json expected offline=true, got %+v", listJSON)
	}

	// Verify /run/work/session.json manifest on disk reports offline: true.
	manifestBytes, err := os.ReadFile(filepath.Clean(sessionManifestFilePath(stateRoot, sess)))
	if err != nil {
		t.Fatal(err)
	}
	var manifest sessionManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatal(err)
	}
	if !manifest.Offline || manifest.Profile != profileReview {
		t.Fatalf("session.json manifest = (profile=%q, offline=%v), want (review, true)", manifest.Profile, manifest.Offline)
	}

	// Verify buildSessionManifest also treats legacy review-profile records (Offline=false) as offline.
	legacyManifest := buildSessionManifest(cfg, sessionRecord{
		ID:      "legacy-review",
		Name:    "legacy-review",
		Profile: profileReview,
		Offline: false,
	})
	if !legacyManifest.Offline {
		t.Fatalf("expected buildSessionManifest to compute Offline=true for review profile: %+v", legacyManifest)
	}
}
