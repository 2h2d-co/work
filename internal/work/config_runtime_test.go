package work

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestReservedContainerRootsAndEnvKeysAndRefs(t *testing.T) {
	// /dev itself is allowed as canonical_root, but /dev/shm, /dev/pts, /dev/null, /dev/fd are reserved.
	if err := validateContainerAbsPath("canonical_root", "/dev"); err != nil {
		t.Errorf("expected /dev to be allowed as canonical_root, got %v", err)
	}
	if err := validateContainerAbsPath("project_path", "/dev/my-repo"); err != nil {
		t.Errorf("expected /dev/my-repo to be allowed, got %v", err)
	}
	for _, reserved := range []string{"/dev/shm", "/dev/pts", "/dev/null", "/dev/zero", "/dev/fd", "/dev/tty", "/dev/stderr", "/dev/shm/sub"} {
		if err := validateContainerAbsPath("canonical_root", reserved); err == nil {
			t.Errorf("expected reserved path %q to be rejected", reserved)
		}
	}

	// Reserved env keys rejected in config and exec -e.
	for _, reservedKey := range []string{
		"HOME", "PATH", "USER", "LOGNAME", "SSH_AUTH_SOCK",
		"XDG_CONFIG_HOME", "MISE_TRUSTED_CONFIG_PATHS", "GIT_SSH_COMMAND", "WORK_SESSION_NAME",
	} {
		if err := validateContainerEnvKey(reservedKey); err == nil {
			t.Errorf("expected reserved env key %q to be rejected", reservedKey)
		}
		if _, err := parseExecEnvFlags([]string{reservedKey + "=evil"}); err == nil {
			t.Errorf("expected exec -e %s=evil to be rejected", reservedKey)
		}
	}
	if err := validateContainerEnvKey("OPENAI_API_KEY"); err != nil {
		t.Errorf("expected OPENAI_API_KEY to be allowed, got %v", err)
	}

	// Image refs & container names reject leading dash, whitespace, control chars.
	for _, bad := range []string{"", "-evil", "bad image", "bad\nimg", "bad\x00img"} {
		if err := validateContainerImageRef("image", bad); err == nil {
			t.Errorf("expected invalid image ref %q to be rejected", bad)
		}
		if err := validateContainerName(bad); err == nil {
			t.Errorf("expected invalid container name %q to be rejected", bad)
		}
	}
}

func TestConfigWorkspaceMatchByPathAndCacheRootRule(t *testing.T) {
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "my-workspace")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stateRoot := filepath.Join(tmp, "state")

	cfgDir := filepath.Join(tmp, "cfg")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(cfgDir, "config.toml")
	cfgContent := `
[container]
runtime = "docker"
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "` + stateRoot + `"
cache_root = "` + filepath.Join(stateRoot, "custom-cache") + `"

[hosts.devbox]
target = "dev@remote-box"

[workspaces.demo]
path = "` + wsDir + `"
image = "custom:latest"
ports = ["web:3000", 8080]
profile = "restricted"
trust_mise = true
`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	alias, ws, ok := cfg.ResolveWorkspaceByPath(wsDir)
	if !ok || alias != "demo" || ws.Image != "custom:latest" || !ws.TrustMise {
		t.Fatalf("ResolveWorkspaceByPath failed: ok=%v alias=%q ws=%+v", ok, alias, ws)
	}
	target, _ := cfg.ResolveHostAlias("devbox")
	if target != "dev@remote-box" {
		t.Fatalf("ResolveHostAlias = %q, want dev@remote-box", target)
	}

	// state.cache_root outside state.root must fail validation.
	badCfgPath := filepath.Join(cfgDir, "bad-config.toml")
	badContent := `
[container]
base_image = "work-base:debian13-mise"
shell = "/bin/bash"

[state]
root = "` + stateRoot + `"
cache_root = "` + filepath.Join(tmp, "outside-cache") + `"
`
	if err := os.WriteFile(badCfgPath, []byte(badContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(badCfgPath); err == nil {
		t.Fatalf("expected cache_root outside state.root to fail validation")
	}
}

func TestRemoteArgv64VerbatimRoundTrip(t *testing.T) {
	original := []string{"exec", "my-sess", "--host", "remote-box", "--", "sh", "-c", "echo 'hello $WORLD' && printf \"%s\\n\" \"a b\""}
	host, forwarded, err := extractHostFlag(original)
	if err != nil {
		t.Fatalf("extractHostFlag: %v", err)
	}
	if host != "remote-box" {
		t.Fatalf("host = %q, want remote-box", host)
	}
	encoded, err := encodeArgv64(forwarded)
	if err != nil {
		t.Fatalf("encodeArgv64: %v", err)
	}
	decoded, err := decodeArgv64IfPresent([]string{"--argv64", encoded})
	if err != nil {
		t.Fatalf("decodeArgv64IfPresent: %v", err)
	}
	if !slices.Equal(decoded, forwarded) {
		t.Fatalf("round-trip mismatch:\ngot:  %#v\nwant: %#v", decoded, forwarded)
	}
}

func TestContainerfilesIdenticalAndCacheDir(t *testing.T) {
	assetsBytes, err := os.ReadFile(filepath.Join("assets", "debian13-mise.Containerfile"))
	if err != nil {
		t.Fatalf("read assets Containerfile: %v", err)
	}
	docsBytes, err := os.ReadFile(filepath.Join("..", "..", "docs", "images", "debian13-mise.Containerfile"))
	if err != nil {
		t.Fatalf("read docs Containerfile: %v", err)
	}
	if string(assetsBytes) != string(docsBytes) {
		t.Fatalf("assets and docs debian13-mise.Containerfile differ")
	}
	if !slices.Contains(splitLines(string(assetsBytes)), "ENV MISE_CACHE_DIR=/cache/mise") {
		t.Fatalf("expected ENV MISE_CACHE_DIR=/cache/mise in Containerfile")
	}
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}
