package work

import (
	"context"
	"fmt"
	"strings"
)

type hookEvent string

const (
	hookEventOnCreate hookEvent = "on_create"
	hookEventOnAttach hookEvent = "on_attach"
	hookEventOnStart  hookEvent = "on_start"
)

// hookTrustFunc authorizes executing lifecycle hooks loaded from sourceRoot.
// Returning (false, nil) skips executing the hooks cleanly; returning a non-nil
// error aborts the command.
type hookTrustFunc func(ctx context.Context, cfg *Config, sourceRoot string, event hookEvent, commands []string) (bool, error)

func filterHookCommands(lists ...[]string) []string {
	var result []string
	for _, list := range lists {
		for _, raw := range list {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" {
				continue
			}
			result = append(result, trimmed)
		}
	}
	return result
}

func (p ProjectConfig) effectiveOnCreateHooks() []string {
	return filterHookCommands(p.effectiveInit(), p.Hooks.OnCreate)
}

func (p ProjectConfig) effectiveOnAttachHooks() []string {
	return filterHookCommands(p.Hooks.OnAttach)
}

func (p ProjectConfig) effectiveOnStartHooks() []string {
	return filterHookCommands(p.Hooks.OnStart)
}

// hasConfiguredHooks reports whether work.toml defines any lifecycle hooks
// (including legacy top-level or container init commands).
func (p ProjectConfig) hasConfiguredHooks() bool {
	return len(p.effectiveOnCreateHooks()) > 0 ||
		len(p.effectiveOnAttachHooks()) > 0 ||
		len(p.effectiveOnStartHooks()) > 0
}

func (a *App) authorizeHooks(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	sourceRoot string,
	event hookEvent,
	commands []string,
	preloadedRaw []byte,
	hasPreloaded bool,
) (bool, error) {
	if len(commands) == 0 {
		return false, nil
	}
	if a.hookTrustCheck != nil {
		return a.hookTrustCheck(ctx, cfg, sourceRoot, event, commands)
	}
	if strings.TrimSpace(sourceRoot) == "" {
		return true, nil
	}
	var rawBytes []byte
	var found bool
	if hasPreloaded {
		rawBytes = preloadedRaw
		found = len(rawBytes) > 0
	} else {
		var err error
		_, rawBytes, found, err = loadProjectConfigWithRaw(sourceRoot)
		if err != nil {
			return false, err
		}
	}
	if !found || len(rawBytes) == 0 {
		return true, nil
	}
	activeStore := store
	var openedStore *stateStore
	if activeStore == nil && cfg != nil {
		if stateRoot, rootErr := cfg.StateRootPath(); rootErr == nil && strings.TrimSpace(stateRoot) != "" {
			var openErr error
			openedStore, openErr = openStateStore(stateRoot)
			if openErr != nil {
				return false, openErr
			}
			defer func() { _ = openedStore.close() }()
			activeStore = openedStore
		}
	}
	if err := requireTrustedProjectConfig(ctx, activeStore, cfg, sourceRoot, rawBytes); err != nil {
		return false, err
	}
	return true, nil
}

func (a *App) executeHookCommands(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	session sessionRecord,
	sourceRoot string,
	workdir string,
	event hookEvent,
	commands []string,
	preloadedRaw []byte,
	hasPreloaded bool,
) error {
	if len(commands) == 0 || rt == nil {
		return nil
	}
	allowed, err := a.authorizeHooks(ctx, cfg, store, sourceRoot, event, commands, preloadedRaw, hasPreloaded)
	if err != nil {
		return err
	}
	if !allowed {
		a.verbosef("skipping %s hooks for %s (untrusted)", event, sourceRoot)
		return nil
	}
	shell := strings.TrimSpace(session.Shell)
	if shell == "" {
		shell = "/bin/bash"
	}
	relaySock, stopRelay := a.maybeStartSSHAgentRelay(cfg, rt, session)
	defer stopRelay()
	execEnv := appendExecSSHEnv(cfg, rt, session, nil, relaySock)
	for _, cmd := range commands {
		if err := rt.Exec(ctx, containerExecSpec{
			ContainerName: session.ContainerName,
			Workdir:       workdir,
			Env:           execEnv,
			Command:       []string{shell, "-lc", cmd},
		}, nil, a.errOut, a.errOut); err != nil {
			return fmt.Errorf("work.toml %s hook %q failed: %w", event, cmd, err)
		}
	}
	return nil
}

func (a *App) runOnCreateHooks(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	session sessionRecord,
	projectCfg ProjectConfig,
) error {
	return a.runOnCreateHooksWithRaw(ctx, cfg, store, rt, session, projectCfg, nil, false)
}

func (a *App) runOnCreateHooksWithRaw(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	session sessionRecord,
	projectCfg ProjectConfig,
	rawProjectCfg []byte,
	hasRaw bool,
) error {
	return a.executeHookCommands(
		ctx, cfg, store, rt, session,
		session.SourcePath,
		session.ContainerProjectPath,
		hookEventOnCreate,
		projectCfg.effectiveOnCreateHooks(),
		rawProjectCfg,
		hasRaw,
	)
}

func (a *App) runOnStartHooks(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	session sessionRecord,
	projectCfg ProjectConfig,
) error {
	return a.runOnStartHooksWithRaw(ctx, cfg, store, rt, session, projectCfg, nil, false)
}

func (a *App) runOnStartHooksWithRaw(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	session sessionRecord,
	projectCfg ProjectConfig,
	rawProjectCfg []byte,
	hasRaw bool,
) error {
	return a.executeHookCommands(
		ctx, cfg, store, rt, session,
		session.SourcePath,
		session.ContainerProjectPath,
		hookEventOnStart,
		projectCfg.effectiveOnStartHooks(),
		rawProjectCfg,
		hasRaw,
	)
}

func (a *App) runOnAttachHooks(
	ctx context.Context,
	cfg *Config,
	store *stateStore,
	rt containerRuntime,
	session sessionRecord,
	repos []attachedRepo,
) error {
	if rt == nil || len(repos) == 0 {
		return nil
	}
	for _, repo := range repos {
		if strings.TrimSpace(repo.SourcePath) == "" {
			continue
		}
		repoCfg, repoRaw, found, err := loadAttachedRepoProjectConfigWithRaw(ctx, repo)
		if err != nil {
			return fmt.Errorf("load work.toml for attached repo %s: %w", repo.Name, err)
		}
		if !found || !repoCfg.hasConfiguredHooks() {
			continue
		}
		cmds := repoCfg.effectiveOnAttachHooks()
		if len(cmds) == 0 {
			continue
		}
		if err := a.executeHookCommands(
			ctx, cfg, store, rt, session,
			repo.SourcePath,
			containerRepoWorkdir(session, repo),
			hookEventOnAttach,
			cmds,
			repoRaw,
			true,
		); err != nil {
			return fmt.Errorf("repo %s: %w", repo.Name, err)
		}
	}
	return nil
}
