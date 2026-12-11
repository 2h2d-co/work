package work

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitCommandWritesConfigAndStateRoot(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd := newRootCommand("test", &out, &errOut)
	cmd.SetArgs([]string{
		"--config", configPath,
		"init",
		"--runtime", "docker",
		"--base-image", "example:latest",
		"--shell", "/bin/sh",
		"--canonical-root", "/workspaces",
		"--home", "/home/agent",
	})

	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Initialized "+configPath) {
		t.Fatalf("init output = %q", out.String())
	}
	if errOut.Len() != 0 {
		t.Fatalf("unexpected stderr: %q", errOut.String())
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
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
	if cfg.Container.EffectiveHome() != "/home/agent" {
		t.Fatalf("home = %q", cfg.Container.EffectiveHome())
	}
	if !cfg.Container.SSH {
		t.Fatal("ssh default is false")
	}
	if !cfg.Container.ReadOnlyRoot {
		t.Fatal("read_only_root default is false")
	}

	stateRoot := filepath.Join(home, ".local", "state", "work")
	assertPrivatePath(t, stateRoot, true, 0o700)
	assertPrivatePath(t, stateDBPath(stateRoot), false, 0o600)
}

func TestInitCommandRefusesOverwriteWithoutForce(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	var firstOut bytes.Buffer
	cmd := newRootCommand("test", &firstOut, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "init"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	cmd = newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "init"})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("second init succeeded without --force")
	}
	if !strings.Contains(err.Error(), "--force") {
		t.Fatalf("overwrite error = %q", err.Error())
	}
}

func TestInitCommandForceOverwritesConfig(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	cmd := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "init", "--base-image", "first:latest"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	cmd = newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "init", "--force", "--runtime", "apple", "--base-image", "second:latest", "--shell", "/bin/bash"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Container.EffectiveRuntime() != runtimeApple {
		t.Fatalf("runtime = %q", cfg.Container.EffectiveRuntime())
	}
	if cfg.Container.BaseImage != "second:latest" {
		t.Fatalf("base image = %q", cfg.Container.BaseImage)
	}
	if cfg.Container.Shell != "/bin/bash" {
		t.Fatalf("shell = %q", cfg.Container.Shell)
	}
}
