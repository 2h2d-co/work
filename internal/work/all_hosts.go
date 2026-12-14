package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
)

const (
	allHostsMaxConcurrency = 8
	allHostsPerHostTimeout = 15 * time.Second
)

type allHostsListOutput struct {
	Sessions   []sessionJSONOutput `json:"sessions"`
	HostErrors map[string]string   `json:"host_errors,omitempty"`
}

type allHostsStatusOutput struct {
	Sessions   []sessionStatusOutput `json:"sessions"`
	HostErrors map[string]string     `json:"host_errors,omitempty"`
}

type allHostsTarget struct {
	alias        string
	sshTarget    string
	forwardAgent bool
	local        bool
}

type allHostsQueryResult[T any] struct {
	alias string
	items []T
	err   error
}

func collectAllHostsTargets(cfg *Config) []allHostsTarget {
	targets := []allHostsTarget{
		{alias: "local", local: true},
	}
	if cfg == nil || len(cfg.Hosts) == 0 {
		return targets
	}
	aliases := make([]string, 0, len(cfg.Hosts))
	for alias := range cfg.Hosts {
		if !isRemoteHost(alias) {
			continue
		}
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	for _, alias := range aliases {
		sshTarget, forwardAgent, _ := cfg.ResolveHostAlias(alias)
		targets = append(targets, allHostsTarget{
			alias:        alias,
			sshTarget:    sshTarget,
			forwardAgent: forwardAgent,
		})
	}
	return targets
}

func fanOutAllHosts[T any](
	ctx context.Context,
	targets []allHostsTarget,
	maxConcurrency int,
	perHostTimeout time.Duration,
	query func(hostCtx context.Context, target allHostsTarget) ([]T, error),
) ([]T, map[string]string) {
	if ctx == nil {
		ctx = context.Background()
	}
	if maxConcurrency <= 0 {
		maxConcurrency = allHostsMaxConcurrency
	}
	if perHostTimeout <= 0 {
		perHostTimeout = allHostsPerHostTimeout
	}

	results := make([]allHostsQueryResult[T], len(targets))
	sem := make(chan struct{}, maxConcurrency)
	var wg sync.WaitGroup

	for i, target := range targets {
		wg.Add(1)
		go func(idx int, tgt allHostsTarget) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[idx] = allHostsQueryResult[T]{
					alias: tgt.alias,
					err:   ctx.Err(),
				}
				return
			}

			hostCtx, cancel := context.WithTimeout(ctx, perHostTimeout)
			defer cancel()

			items, err := query(hostCtx, tgt)
			results[idx] = allHostsQueryResult[T]{
				alias: tgt.alias,
				items: items,
				err:   err,
			}
		}(i, target)
	}
	wg.Wait()

	allItems := make([]T, 0)
	var hostErrors map[string]string
	for _, res := range results {
		if res.err != nil {
			if hostErrors == nil {
				hostErrors = make(map[string]string)
			}
			hostErrors[res.alias] = res.err.Error()
			continue
		}
		allItems = append(allItems, res.items...)
	}
	return allItems, hostErrors
}

func (a *App) logAllHostsTargets(command string, targets []allHostsTarget) {
	if !a.verbose && !a.debug {
		return
	}
	names := make([]string, 0, len(targets))
	for _, target := range targets {
		names = append(names, target.alias)
	}
	a.verbosef("all-hosts %s targets: %s", command, strings.Join(names, ", "))
}

func (a *App) dispatchRemoteCaptured(ctx context.Context, target allHostsTarget, remoteArgs []string) ([]byte, error) {
	var stdoutBuf bytes.Buffer
	var stderrBuf bytes.Buffer
	hostApp := *a
	hostApp.verbose = false
	hostApp.debug = false
	hostApp.stdin = nil
	hostApp.out = &stdoutBuf
	hostApp.errOut = &stderrBuf

	if err := hostApp.dispatchRemoteWithOptions(ctx, target.sshTarget, false, target.forwardAgent, remoteArgs); err != nil {
		return nil, errors.New(formatAllHostsRemoteError(err, stderrBuf.String()))
	}
	return stdoutBuf.Bytes(), nil
}

func formatAllHostsRemoteError(err error, stderr string) string {
	trimmed := strings.TrimSpace(stderr)
	if trimmed == "" {
		return err.Error()
	}
	return fmt.Sprintf("%v: %s", err, trimmed)
}

func parseAllHostsListJSON(raw []byte, hostAlias string) ([]sessionJSONOutput, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []sessionJSONOutput{}, nil
	}
	var items []sessionJSONOutput
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, fmt.Errorf("parse remote list JSON: %w", err)
	}
	for i := range items {
		items[i].Host = hostAlias
	}
	return items, nil
}

func parseAllHostsStatusJSON(raw []byte, hostAlias string) ([]sessionStatusOutput, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return []sessionStatusOutput{}, nil
	}
	var items []sessionStatusOutput
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, fmt.Errorf("parse remote status JSON: %w", err)
	}
	for i := range items {
		items[i].Host = hostAlias
	}
	return items, nil
}

func (a *App) listLocalSessionsJSON(ctx context.Context, cfg *Config, host string) ([]sessionJSONOutput, error) {
	store, err := a.openConfiguredStateStore(cfg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = store.close() }()

	sessions, err := store.listSessions(ctx)
	if err != nil {
		return nil, err
	}
	sessions = a.reconcileSessionsLiveStatus(ctx, cfg, sessions)

	items := make([]sessionJSONOutput, 0, len(sessions))
	for _, session := range sessions {
		items = append(items, sessionToJSON(session, host))
	}
	return items, nil
}

func (a *App) statusLocalSessions(ctx context.Context, cfg *Config, host string) ([]sessionStatusOutput, error) {
	stateRoot, err := cfg.StateRootPath()
	if err != nil {
		return nil, err
	}
	store, err := a.openConfiguredStateStore(cfg)
	if err != nil {
		return nil, err
	}
	defer func() { _ = store.close() }()

	sessions, err := store.listSessions(ctx)
	if err != nil {
		return nil, err
	}
	reconciled := a.reconcileSessionsLiveStatus(ctx, cfg, sessions)

	results := make([]sessionStatusOutput, 0, len(reconciled))
	for _, session := range reconciled {
		ports := a.inspectPortsForSessionStatus(ctx, cfg, session)
		results = append(results, buildSessionStatusOutput(ctx, stateRoot, session, host, ports))
	}
	return results, nil
}

func compareAllHostsOrder(hostA, nameA, idA, hostB, nameB, idB string) int {
	if hostA != hostB {
		if hostA == "local" {
			return -1
		}
		if hostB == "local" {
			return 1
		}
		return strings.Compare(hostA, hostB)
	}
	if nameA != nameB {
		return strings.Compare(nameA, nameB)
	}
	return strings.Compare(idA, idB)
}

func (a *App) printAllHostsErrors(hostErrors map[string]string) {
	if len(hostErrors) == 0 {
		return
	}
	hosts := make([]string, 0, len(hostErrors))
	for host := range hostErrors {
		hosts = append(hosts, host)
	}
	slices.SortFunc(hosts, func(left, right string) int {
		if left == right {
			return 0
		}
		if left == "local" {
			return -1
		}
		if right == "local" {
			return 1
		}
		return strings.Compare(left, right)
	})
	for _, host := range hosts {
		_, _ = fmt.Fprintf(a.errOut, "warning: host %s: %s\n", host, hostErrors[host])
	}
}

func (a *App) runAllHostsList(ctx context.Context, jsonOutput bool) error {
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	targets := collectAllHostsTargets(cfg)
	a.logAllHostsTargets("list", targets)

	sessions, hostErrors := fanOutAllHosts(ctx, targets, allHostsMaxConcurrency, allHostsPerHostTimeout, func(hostCtx context.Context, target allHostsTarget) ([]sessionJSONOutput, error) {
		if target.local {
			return a.listLocalSessionsJSON(hostCtx, cfg, target.alias)
		}
		raw, dispatchErr := a.dispatchRemoteCaptured(hostCtx, target, []string{"list", "--json"})
		if dispatchErr != nil {
			return nil, dispatchErr
		}
		return parseAllHostsListJSON(raw, target.alias)
	})

	slices.SortFunc(sessions, func(left, right sessionJSONOutput) int {
		return compareAllHostsOrder(left.Host, left.Name, left.ID, right.Host, right.Name, right.ID)
	})

	if jsonOutput {
		return json.NewEncoder(a.out).Encode(allHostsListOutput{
			Sessions:   sessions,
			HostErrors: hostErrors,
		})
	}

	if len(sessions) > 0 {
		writer := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
		_, _ = fmt.Fprintln(writer, "HOST\tID\tNAME\tRUNTIME\tMODE\tSTATUS\tBRANCH\tCONTAINER_PATH\tWORKSPACE")
		for _, session := range sessions {
			rtName := session.Runtime
			if rtName == "" {
				rtName = "-"
			}
			mode := session.WorkspaceMode
			if mode == "" {
				mode = "-"
			}
			_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				session.Host, session.ID, session.Name, rtName, mode, session.Status, session.Branch, session.ContainerPath, session.WorkspacePath)
		}
		if err := writer.Flush(); err != nil {
			return err
		}
	}
	a.printAllHostsErrors(hostErrors)
	return nil
}

func (a *App) runAllHostsStatus(ctx context.Context, jsonOutput bool) error {
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	targets := collectAllHostsTargets(cfg)
	a.logAllHostsTargets("status", targets)

	sessions, hostErrors := fanOutAllHosts(ctx, targets, allHostsMaxConcurrency, allHostsPerHostTimeout, func(hostCtx context.Context, target allHostsTarget) ([]sessionStatusOutput, error) {
		if target.local {
			return a.statusLocalSessions(hostCtx, cfg, target.alias)
		}
		raw, dispatchErr := a.dispatchRemoteCaptured(hostCtx, target, []string{"status", "--json"})
		if dispatchErr != nil {
			return nil, dispatchErr
		}
		return parseAllHostsStatusJSON(raw, target.alias)
	})

	slices.SortFunc(sessions, func(left, right sessionStatusOutput) int {
		return compareAllHostsOrder(left.Host, left.Name, left.ID, right.Host, right.Name, right.ID)
	})

	if jsonOutput {
		return json.NewEncoder(a.out).Encode(allHostsStatusOutput{
			Sessions:   sessions,
			HostErrors: hostErrors,
		})
	}

	for i, item := range sessions {
		if i > 0 {
			_, _ = fmt.Fprintln(a.out)
		}
		hostLabel := item.Host
		if hostLabel == "" {
			hostLabel = "local"
		}
		a.printSessionStatusWithHost(item, hostLabel)
	}
	a.printAllHostsErrors(hostErrors)
	return nil
}
