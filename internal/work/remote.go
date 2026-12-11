package work

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

func isRemoteHost(host string) bool {
	trimmed := strings.TrimSpace(host)
	return trimmed != "" && !strings.EqualFold(trimmed, "local")
}

func validateRemoteHost(host string) (string, error) {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return "", errors.New("remote host is required")
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("invalid remote host %q: must not start with '-'", trimmed)
	}
	if strings.ContainsAny(trimmed, " \t\r\n\x00") {
		return "", fmt.Errorf("invalid remote host %q: must not contain whitespace or NUL", trimmed)
	}
	return trimmed, nil
}

func buildSSHCommandArgs(host string, allocateTTY bool, remoteWorkArgs []string) ([]string, error) {
	cleanHost, err := validateRemoteHost(host)
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, 5)
	if allocateTTY {
		args = append(args, "-t")
	}
	args = append(args, "--", cleanHost, formatRemoteWorkCommand(remoteWorkArgs))
	return args, nil
}

func formatRemoteWorkCommand(remoteWorkArgs []string) string {
	parts := make([]string, 0, len(remoteWorkArgs)+1)
	parts = append(parts, "work")
	for _, arg := range remoteWorkArgs {
		parts = append(parts, shellQuote(arg))
	}
	return strings.Join(parts, " ")
}

func shellQuote(value string) string {
	if value == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func (a *App) dispatchRemote(ctx context.Context, host string, interactive bool, remoteWorkArgs []string) error {
	cleanHost, err := validateRemoteHost(host)
	if err != nil {
		return err
	}
	allocateTTY := interactive && isTerminalReader(a.stdin)
	a.verbosef("remote dispatch to %s: %s", cleanHost, formatRemoteWorkCommand(remoteWorkArgs))

	if a.remoteRunner != nil {
		return a.remoteRunner(ctx, cleanHost, allocateTTY, remoteWorkArgs, a.stdin, a.out, a.errOut)
	}

	sshArgs, err := buildSSHCommandArgs(cleanHost, allocateTTY, remoteWorkArgs)
	if err != nil {
		return err
	}
	return runProcess(ctx, "ssh", sshArgs, processOptions{
		Stdin:  a.stdin,
		Stdout: a.out,
		Stderr: a.errOut,
	})
}
