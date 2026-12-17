package work

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestWritableMountRuleAllProfiles(t *testing.T) {
	tmp := t.TempDir()
	hostHome := filepath.Join(tmp, "host-home")
	stateRoot := filepath.Join(tmp, "state")

	// Populate host $HOME with agent dirs, cloud dirs, and package caches.
	mustWriteFile := func(p string, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", p, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	mustWriteFile(filepath.Join(hostHome, ".pi/agent/auth.json"), `{"token":"pi"}`)
	mustWriteFile(filepath.Join(hostHome, ".pi/agent/sessions/host-only.jsonl"), "secret")
	mustWriteFile(filepath.Join(hostHome, ".claude/.credentials.json"), `{"token":"claude"}`)
	mustWriteFile(filepath.Join(hostHome, ".claude.json"), `{"ok":true}`)
	mustWriteFile(filepath.Join(hostHome, ".claude/projects/host-only.jsonl"), "secret")
	mustWriteFile(filepath.Join(hostHome, ".codex/auth.json"), `{"token":"codex"}`)
	mustWriteFile(filepath.Join(hostHome, ".gemini/antigravity-cli/settings.json"), `{"theme":"dark"}`)
	mustWriteFile(filepath.Join(hostHome, ".gemini/oauth_creds.json"), `{"token":"agy"}`)
	mustWriteFile(filepath.Join(hostHome, ".config/gh/hosts.yml"), "github.com:\n")
	mustWriteFile(filepath.Join(hostHome, ".azure/accessTokens.json"), "azure")
	mustWriteFile(filepath.Join(hostHome, ".wrangler/config/default.toml"), "wrangler")
	mustWriteFile(filepath.Join(hostHome, "go/pkg/mod/cache.txt"), "gomod")
	mustWriteFile(filepath.Join(hostHome, ".npm/cache.txt"), "npm")

	// Add a user-owned symlink dotfile (Stow/Nix style) for Pi settings.json.
	stowTarget := filepath.Join(tmp, "stow-settings.json")
	mustWriteFile(stowTarget, `{"stowed":true}`)
	if err := os.Symlink(stowTarget, filepath.Join(hostHome, ".pi/agent/settings.json")); err != nil {
		t.Fatalf("symlink stowed settings: %v", err)
	}

	store, err := openSessionStore(stateRoot)
	if err != nil {
		t.Fatalf("openSessionStore: %v", err)
	}
	canonStateRoot := store.Root()

	t.Setenv("MY_ALLOWED_TOKEN", "secret-val")

	cfg := &Config{
		Container: ContainerConfig{
			Runtime:        runtimeDocker,
			BaseImage:      defaultBuiltImage,
			Shell:          "/bin/bash",
			CanonicalRoot:  "/dev",
			Home:           "/home/work",
			SSH:            true,
			ReadOnlyRoot:   true,
			EnvPassthrough: []string{"MY_ALLOWED_TOKEN"},
		},
		State: StateConfig{Root: stateRoot},
	}

	profiles := []string{profileTrusted, profileRestricted, profileReview}
	for _, prof := range profiles {
		t.Run(prof, func(t *testing.T) {
			sessName := "sess-" + prof
			stageDir, err := store.CreateStage(sessName)
			if err != nil {
				t.Fatalf("CreateStage: %v", err)
			}
			resolvedProf, err := resolveProfile(cfg, prof)
			if err != nil {
				t.Fatalf("resolveProfile: %v", err)
			}
			var envPass []string
			if resolvedProf.EnvPassthrough != nil {
				envPass = resolvedProf.EnvPassthrough
			} else {
				envPass = cfg.Container.EnvPassthrough
			}
			sshOn := cfg.Container.SSH
			if resolvedProf.SSHExplicit {
				sshOn = resolvedProf.SSH
			}
			spec := SessionSpec{
				Name:                 sessName,
				ContainerName:        containerNameForSession(sessName),
				Runtime:              runtimeDocker,
				Image:                defaultBuiltImage,
				Shell:                "/bin/bash",
				ContainerProjectPath: "/dev/demo",
				ContainerHome:        "/home/work",
				Profile:              prof,
				Offline:              resolvedProf.Network == networkNone,
				SSH:                  sshOn,
				ReadOnlyRoot:         true,
				EnvPassthrough:       envPass,
			}
			sessionDir, err := store.PublishStage(stageDir, spec)
			if err != nil {
				t.Fatalf("PublishStage: %v", err)
			}

			startSpec, err := buildContainerStartSpec(cfg, spec, sessionDir, hostHome)
			if err != nil {
				t.Fatalf("buildContainerStartSpec(%s): %v", prof, err)
			}

			// RULE 1 INVARIANT: EVERY mount must be read-only OR strictly within canonicalStateRoot.
			for _, m := range startSpec.Mounts {
				if !m.ReadOnly && !isPathWithin(m.Source, canonStateRoot) {
					t.Errorf("Rule 1 VIOLATION in profile %s: writable mount %q -> %q outside stateRoot %q",
						prof, m.Source, m.Target, canonStateRoot)
				}
				if strings.Contains(m.Source, filepath.Join(hostHome, ".codex")) ||
					strings.Contains(m.Source, filepath.Join(hostHome, ".gemini")) ||
					strings.Contains(m.Source, filepath.Join(hostHome, ".pi")) ||
					strings.Contains(m.Source, filepath.Join(hostHome, ".claude")) ||
					strings.Contains(m.Source, filepath.Join(hostHome, ".azure")) ||
					strings.Contains(m.Source, filepath.Join(hostHome, ".wrangler")) ||
					strings.Contains(m.Source, filepath.Join(hostHome, "go")) ||
					strings.Contains(m.Source, filepath.Join(hostHome, ".npm")) {
					t.Errorf("unexpected host $HOME mount in profile %s: %+v", prof, m)
				}
			}

			// Verify NO placeholder files were created in host ~/.codex or ~/.gemini/antigravity-cli.
			for _, shouldNotExist := range []string{
				filepath.Join(hostHome, ".codex/hooks.json"),
				filepath.Join(hostHome, ".codex/config.toml"),
				filepath.Join(hostHome, ".gemini/antigravity-cli/statusline.sh"),
			} {
				if _, err := os.Lstat(shouldNotExist); !os.IsNotExist(err) {
					t.Errorf("host $HOME was polluted with %s", shouldNotExist)
				}
			}

			// Verify all 4 agents seeded allowlisted files into <session>/home.
			sessHome := filepath.Join(sessionDir, "home")
			for _, rel := range []string{
				".pi/agent/auth.json",
				".pi/agent/settings.json",
				".claude/.credentials.json",
				".claude.json",
				".codex/auth.json",
				".gemini/antigravity-cli/settings.json",
				".gemini/oauth_creds.json",
			} {
				if _, err := os.Stat(filepath.Join(sessHome, filepath.FromSlash(rel))); err != nil {
					t.Errorf("expected seeded file %s in session home: %v", rel, err)
				}
			}

			// Verify host transcripts were NOT copied.
			if _, err := os.Stat(filepath.Join(sessHome, ".pi/agent/sessions/host-only.jsonl")); !os.IsNotExist(err) {
				t.Errorf("host pi transcripts must not be copied into session home")
			}

			// Verify profile-specific constraints.
			hasEnv := func(kv string) bool { return slices.Contains(startSpec.Env, kv) }
			if !hasEnv("MISE_IGNORED_CONFIG_PATHS=/dev/demo") {
				t.Errorf("expected MISE_IGNORED_CONFIG_PATHS=/dev/demo by default, got env: %v", startSpec.Env)
			}
			if !hasEnv("MISE_TRUSTED_CONFIG_PATHS=/home/work:/mise") {
				t.Errorf("expected MISE_TRUSTED_CONFIG_PATHS=/home/work:/mise by default, got env: %v", startSpec.Env)
			}

			switch prof {
			case profileTrusted:
				if !hasEnv("MY_ALLOWED_TOKEN=secret-val") {
					t.Errorf("trusted should pass configured env_passthrough")
				}
				foundGH := false
				for _, m := range startSpec.Mounts {
					if m.Target == "/home/work/.config/gh" {
						foundGH = true
						if !m.ReadOnly {
							t.Errorf("gh config mount must be read-only")
						}
					}
				}
				if !foundGH {
					t.Errorf("trusted should mount ~/.config/gh read-only")
				}
			case profileRestricted:
				if startSpec.SSH {
					t.Errorf("restricted must disable SSH")
				}
				if hasEnv("MY_ALLOWED_TOKEN=secret-val") {
					t.Errorf("restricted must default env_passthrough to empty")
				}
				foundIsolated := false
				for _, m := range startSpec.Mounts {
					if m.Target == "/cache" && strings.HasSuffix(m.Source, "cache-isolated") && !m.ReadOnly {
						foundIsolated = true
					}
				}
				if !foundIsolated {
					t.Errorf("restricted should use isolated cache under state.root")
				}
			case profileReview:
				if startSpec.SSH {
					t.Errorf("review must disable SSH")
				}
				if startSpec.Network != networkNone {
					t.Errorf("review must set network=none, got %q", startSpec.Network)
				}
				if hasEnv("MY_ALLOWED_TOKEN=secret-val") {
					t.Errorf("review must default env_passthrough to empty")
				}
				for _, m := range startSpec.Mounts {
					if (m.Target == "/dev/demo" || m.Target == "/cache") && !m.ReadOnly {
						t.Errorf("review mount %s must be read-only", m.Target)
					}
				}
			}
		})
	}

	// Verify validateWritableMountRule fails closed on an out-of-root RW mount.
	err = validateWritableMountRule([]mountSpec{
		{Source: filepath.Join(hostHome, ".codex"), Target: "/home/work/.codex", ReadOnly: false},
	}, stateRoot)
	if err == nil || ExitCodeForError(err) != ExitPolicyRefused {
		t.Fatalf("expected ExitPolicyRefused for out-of-root RW mount, got %v", err)
	}
}

func TestBuildContainerStartSpecTrustMiseOptIn(t *testing.T) {
	tmp := t.TempDir()
	stateRoot := filepath.Join(tmp, "state")
	store, err := openSessionStore(stateRoot)
	if err != nil {
		t.Fatalf("openSessionStore: %v", err)
	}
	stageDir, err := store.CreateStage("trusted-mise")
	if err != nil {
		t.Fatalf("CreateStage: %v", err)
	}
	spec := SessionSpec{
		Name:                 "trusted-mise",
		ContainerName:        containerNameForSession("trusted-mise"),
		Runtime:              runtimeDocker,
		Image:                defaultBuiltImage,
		Shell:                "/bin/bash",
		ContainerProjectPath: "/dev/demo",
		ContainerHome:        "/home/work",
		Profile:              profileTrusted,
		TrustMise:            true,
	}
	sessionDir, err := store.PublishStage(stageDir, spec)
	if err != nil {
		t.Fatalf("PublishStage: %v", err)
	}
	cfg := &Config{
		Container: ContainerConfig{
			Runtime:       runtimeDocker,
			BaseImage:     defaultBuiltImage,
			Shell:         "/bin/bash",
			CanonicalRoot: "/dev",
			Home:          "/home/work",
		},
		State: StateConfig{Root: stateRoot},
	}
	startSpec, err := buildContainerStartSpec(cfg, spec, sessionDir, "")
	if err != nil {
		t.Fatalf("buildContainerStartSpec: %v", err)
	}
	if !slices.Contains(startSpec.Env, "MISE_TRUSTED_CONFIG_PATHS=/dev/demo:/home/work:/mise") {
		t.Errorf("expected /dev/demo in MISE_TRUSTED_CONFIG_PATHS when TrustMise=true, got %v", startSpec.Env)
	}
	for _, e := range startSpec.Env {
		if strings.HasPrefix(e, "MISE_IGNORED_CONFIG_PATHS=") {
			t.Errorf("did not expect MISE_IGNORED_CONFIG_PATHS when TrustMise=true: %s", e)
		}
	}
}
