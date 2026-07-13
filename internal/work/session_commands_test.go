package work

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestListAndPathCommandsReadState(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	cmd := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "init"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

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
	now := time.Unix(1_800_000_000, 0)
	project := projectRecord{Key: "project-key", SourcePath: "/Users/kaan/dev/example", CreatedAt: now, UpdatedAt: now}
	session := sessionRecord{
		ID:                   "session-1",
		ProjectKey:           project.Key,
		Name:                 "feature",
		RepoPath:             "/state/project/session/repo",
		HomePath:             "/state/project/session/home",
		LogsPath:             "/state/project/session/logs",
		ContainerProjectPath: "/Users/kaan/dev/example",
		ContainerName:        "work-session-1",
		Image:                "debian:13-slim",
		Shell:                "/bin/bash",
		Branch:               "main",
		Status:               "created",
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	if err := store.createSession(context.Background(), project, session); err != nil {
		_ = store.close()
		t.Fatal(err)
	}
	if err := store.close(); err != nil {
		t.Fatal(err)
	}

	var listOut bytes.Buffer
	cmd = newRootCommand("test", &listOut, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "list"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listOut.String(), "session-1") || !strings.Contains(listOut.String(), "feature") || !strings.Contains(listOut.String(), session.RepoPath) {
		t.Fatalf("list output = %q", listOut.String())
	}

	var pathOut bytes.Buffer
	cmd = newRootCommand("test", &pathOut, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "path", "session-1"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(pathOut.String()) != session.RepoPath {
		t.Fatalf("path output = %q, want %q", pathOut.String(), session.RepoPath)
	}
}

func TestPathCommandReportsMissingSession(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	configPath := filepath.Join(home, "config", "work", "config.toml")

	cmd := newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "init"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}

	cmd = newRootCommand("test", &bytes.Buffer{}, &bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "path", "missing"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), `session "missing" not found`) {
		t.Fatalf("missing path error = %v", err)
	}
}
