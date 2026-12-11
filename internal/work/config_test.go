package work

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultConfigPathUsesXDGConfigHome(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmp)

	got, err := DefaultConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(tmp, "work", "config.toml")
	if got != want {
		t.Fatalf("DefaultConfigPath() = %q, want %q", got, want)
	}
}

func TestLoadConfigMissingDoesNotInventDefaults(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.toml")
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Exists {
		t.Fatal("missing config reported as existing")
	}
	if cfg.Container.BaseImage != "" {
		t.Fatalf("missing config base image = %q, want empty", cfg.Container.BaseImage)
	}
}

func TestInitialConfigRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.toml")
	data, err := renderInitialConfig(configFile{
		Container: ContainerConfig{
			Runtime:       runtimeDocker,
			BaseImage:     "example:latest",
			Shell:         "/bin/sh",
			CanonicalRoot: "/workspaces",
			Home:          "/home/dev",
			SSH:           true,
			ReadOnlyRoot:  true,
		},
		State: StateConfig{Root: "~/.local/state/work"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Exists {
		t.Fatal("config did not exist")
	}
	if cfg.Container.EffectiveRuntime() != runtimeDocker {
		t.Fatalf("runtime = %q, want docker", cfg.Container.EffectiveRuntime())
	}
	if cfg.Container.BaseImage != "example:latest" {
		t.Fatalf("base image = %q", cfg.Container.BaseImage)
	}
	if cfg.Container.Shell != "/bin/sh" {
		t.Fatalf("shell = %q", cfg.Container.Shell)
	}
	if cfg.Container.EffectiveCanonicalRoot() != "/workspaces" {
		t.Fatalf("canonical root = %q", cfg.Container.EffectiveCanonicalRoot())
	}
	if cfg.Container.EffectiveHome() != "/home/dev" {
		t.Fatalf("home = %q", cfg.Container.EffectiveHome())
	}
}

func TestLoadConfigBackwardCompatibleWithV1Config(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.toml")
	legacy := `[container]
base_image = "debian:13-slim"
shell = "/bin/bash"
ssh = true
read_only_root = true

[state]
root = "~/.local/state/work"
`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Container.EffectiveRuntime() != runtimeAuto {
		t.Fatalf("legacy runtime = %q, want auto", cfg.Container.EffectiveRuntime())
	}
	if cfg.Container.EffectiveCanonicalRoot() != "/dev" {
		t.Fatalf("legacy canonical root = %q, want /dev", cfg.Container.EffectiveCanonicalRoot())
	}
	if cfg.Container.EffectiveHome() != "/home/work" {
		t.Fatalf("legacy home = %q, want /home/work", cfg.Container.EffectiveHome())
	}
}

func TestLoadConfigRejectsInvalidRuntime(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.toml")
	invalid := `[container]
runtime = "podman"
base_image = "debian:13-slim"
shell = "/bin/bash"

[state]
root = "~/.local/state/work"
`
	if err := os.WriteFile(path, []byte(invalid), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := LoadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "unsupported container.runtime") {
		t.Fatalf("expected invalid runtime error, got %v", err)
	}
}

func TestLoadProjectConfigParsesWorkTOML(t *testing.T) {
	dir := t.TempDir()
	content := `[container]
runtime = "docker"
image = "custom:1"
shell = "/bin/zsh"
cpus = 4
memory = "8G"

copy_ignored = [".env", ".env.local"]
init = ["mise trust"]
`
	if err := os.WriteFile(filepath.Join(dir, "work.toml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, found, err := loadProjectConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("expected work.toml to be found")
	}
	if cfg.Container.Runtime != "docker" || cfg.Container.Image != "custom:1" || cfg.Container.CPUs != 4 || cfg.Container.Memory != "8G" {
		t.Fatalf("parsed project config = %+v", cfg)
	}
	if len(cfg.effectiveCopyIgnored()) != 2 || len(cfg.effectiveInit()) != 1 {
		t.Fatalf("parsed project hooks = %+v", cfg)
	}
}
