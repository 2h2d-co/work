package work

import (
	"os"
	"path/filepath"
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
		Container: ContainerConfig{BaseImage: "example:latest", Shell: "/bin/sh", SSH: true, ReadOnlyRoot: true},
		State:     StateConfig{Root: "~/.local/state/work"},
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
	if cfg.Container.BaseImage != "example:latest" {
		t.Fatalf("base image = %q", cfg.Container.BaseImage)
	}
	if cfg.Container.Shell != "/bin/sh" {
		t.Fatalf("shell = %q", cfg.Container.Shell)
	}
}
