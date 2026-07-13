package work

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const sessionStatusCloned = "cloned"

type gitProject struct {
	Root   string
	Branch string
	Key    string
}

func createRepositorySession(ctx context.Context, cfg *Config, name string) (sessionRecord, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return sessionRecord{}, fmt.Errorf("get current directory: %w", err)
	}
	project, err := detectGitProject(ctx, cwd)
	if err != nil {
		return sessionRecord{}, err
	}
	if err := ensureGitWorktreeClean(ctx, project.Root); err != nil {
		return sessionRecord{}, err
	}
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return sessionRecord{}, err
	}
	store, err := openStateStore(stateRoot)
	if err != nil {
		return sessionRecord{}, err
	}
	defer func() { _ = store.close() }()

	id, err := newUUIDv4()
	if err != nil {
		return sessionRecord{}, err
	}
	sessionRoot, repoPath, homePath, logsPath, err := createSessionDirectories(stateRoot, project.Key, id)
	if err != nil {
		return sessionRecord{}, err
	}
	if err := cloneGitProject(ctx, project.Root, project.Branch, repoPath); err != nil {
		return sessionRecord{}, removeSessionRootOnError(sessionRoot, err)
	}

	now := time.Now()
	projectRecord := projectRecord{
		Key:        project.Key,
		SourcePath: project.Root,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	session := sessionRecord{
		ID:                   id,
		ProjectKey:           project.Key,
		Name:                 name,
		RepoPath:             repoPath,
		HomePath:             homePath,
		LogsPath:             logsPath,
		ContainerProjectPath: project.Root,
		ContainerName:        "work-" + id,
		Image:                cfg.Container.BaseImage,
		Shell:                cfg.Container.Shell,
		Branch:               project.Branch,
		Status:               sessionStatusCloned,
		CreatedAt:            now,
		UpdatedAt:            now,
	}
	if err := store.createSession(ctx, projectRecord, session); err != nil {
		return sessionRecord{}, removeSessionRootOnError(sessionRoot, err)
	}
	return session, nil
}

func detectGitProject(ctx context.Context, cwd string) (gitProject, error) {
	root, err := runGit(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return gitProject{}, fmt.Errorf("detect git project root: %w", err)
	}
	root, err = filepath.Abs(strings.TrimSpace(root))
	if err != nil {
		return gitProject{}, fmt.Errorf("resolve git project root: %w", err)
	}
	branch, err := runGit(ctx, root, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return gitProject{}, fmt.Errorf("detect source branch for %s: %w; check out a branch before running `work on`", root, err)
	}
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return gitProject{}, fmt.Errorf("detect source branch for %s: git returned an empty branch", root)
	}
	return gitProject{Root: root, Branch: branch, Key: projectKeyForPath(root)}, nil
}

func ensureGitWorktreeClean(ctx context.Context, root string) error {
	status, err := runGit(ctx, root, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return fmt.Errorf("check git status for %s: %w", root, err)
	}
	status = strings.TrimSpace(status)
	if status == "" {
		return nil
	}
	return fmt.Errorf("working tree %s is dirty; commit, stash, or discard changes before running `work on`:\n%s", root, limitedLines(status, 20))
}

func cloneGitProject(ctx context.Context, sourceRoot, branch, repoPath string) error {
	if _, err := runGit(ctx, "", "clone", "--no-local", "--no-hardlinks", "--branch", branch, "--", sourceRoot, repoPath); err != nil {
		return fmt.Errorf("clone %s to %s: %w", sourceRoot, repoPath, err)
	}
	if err := copyGitRemotes(ctx, sourceRoot, repoPath); err != nil {
		return fmt.Errorf("copy git remotes from %s to %s: %w", sourceRoot, repoPath, err)
	}
	return nil
}

func copyGitRemotes(ctx context.Context, sourceRoot, repoPath string) error {
	if _, err := runGit(ctx, repoPath, "remote", "remove", "origin"); err != nil {
		return err
	}
	remoteOutput, err := runGit(ctx, sourceRoot, "remote")
	if err != nil {
		return err
	}
	for _, remote := range nonEmptyLines(remoteOutput) {
		fetchURLs, err := gitRemoteURLs(ctx, sourceRoot, remote, false)
		if err != nil {
			return err
		}
		if len(fetchURLs) == 0 {
			continue
		}
		if _, err := runGit(ctx, repoPath, "remote", "add", remote, fetchURLs[0]); err != nil {
			return err
		}
		for _, url := range fetchURLs[1:] {
			if _, err := runGit(ctx, repoPath, "remote", "set-url", "--add", remote, url); err != nil {
				return err
			}
		}
		pushURLs, err := gitRemoteURLs(ctx, sourceRoot, remote, true)
		if err != nil {
			return err
		}
		if sameStrings(fetchURLs, pushURLs) {
			continue
		}
		for _, url := range pushURLs {
			if _, err := runGit(ctx, repoPath, "remote", "set-url", "--add", "--push", remote, url); err != nil {
				return err
			}
		}
	}
	return nil
}

func gitRemoteURLs(ctx context.Context, repoPath, remote string, push bool) ([]string, error) {
	args := []string{"remote", "get-url"}
	if push {
		args = append(args, "--push")
	}
	args = append(args, "--all", remote)
	output, err := runGit(ctx, repoPath, args...)
	if err != nil {
		return nil, err
	}
	return nonEmptyLines(output), nil
}

func createSessionDirectories(stateRoot, projectKey, id string) (string, string, string, string, error) {
	projectRoot := filepath.Join(stateRoot, projectKey)
	if err := os.MkdirAll(projectRoot, 0o700); err != nil {
		return "", "", "", "", fmt.Errorf("create project state directory %s: %w", projectRoot, err)
	}
	if err := ensurePrivateDir(projectRoot, "project state directory"); err != nil {
		return "", "", "", "", err
	}
	sessionRoot := filepath.Join(projectRoot, id)
	if err := os.Mkdir(sessionRoot, 0o700); err != nil {
		return "", "", "", "", fmt.Errorf("create session directory %s: %w", sessionRoot, err)
	}
	if err := ensurePrivateDir(sessionRoot, "session directory"); err != nil {
		return "", "", "", "", removeSessionRootOnError(sessionRoot, err)
	}
	repoPath := filepath.Join(sessionRoot, "repo")
	homePath := filepath.Join(sessionRoot, "home")
	logsPath := filepath.Join(sessionRoot, "logs")
	for _, dir := range []struct {
		path  string
		label string
	}{
		{path: homePath, label: "session home directory"},
		{path: logsPath, label: "session logs directory"},
	} {
		if err := os.Mkdir(dir.path, 0o700); err != nil {
			return "", "", "", "", removeSessionRootOnError(sessionRoot, fmt.Errorf("create %s %s: %w", dir.label, dir.path, err))
		}
		if err := ensurePrivateDir(dir.path, dir.label); err != nil {
			return "", "", "", "", removeSessionRootOnError(sessionRoot, err)
		}
	}
	return sessionRoot, repoPath, homePath, logsPath, nil
}

func removeSessionRootOnError(sessionRoot string, cause error) error {
	if removeErr := os.RemoveAll(sessionRoot); removeErr != nil {
		return errors.Join(cause, fmt.Errorf("remove incomplete session directory %s: %w", sessionRoot, removeErr))
	}
	return cause
}

func projectKeyForPath(path string) string {
	cleaned := filepath.Clean(path)
	if strings.HasPrefix(cleaned, "/") || strings.HasPrefix(cleaned, `\`) {
		cleaned = cleaned[1:]
	}
	replacer := strings.NewReplacer("/", "-", `\`, "-", ":", "-")
	return "--" + replacer.Replace(cleaned) + "--"
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate session id: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	// #nosec G204 -- git is invoked directly without a shell; arguments are never shell-interpreted.
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		message := strings.TrimSpace(stderr.String())
		if message != "" {
			return "", fmt.Errorf("git command failed: %w: %s", err, message)
		}
		return "", fmt.Errorf("git command failed: %w", err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func nonEmptyLines(text string) []string {
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func limitedLines(text string, maxLines int) string {
	lines := strings.Split(text, "\n")
	if len(lines) <= maxLines {
		return text
	}
	return strings.Join(lines[:maxLines], "\n") + fmt.Sprintf("\n... %d more line(s)", len(lines)-maxLines)
}
