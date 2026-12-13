package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	return buildSSHCommandArgsWithOptions(host, allocateTTY, false, remoteWorkArgs)
}

func buildSSHCommandArgsWithOptions(host string, allocateTTY bool, forwardAgent bool, remoteWorkArgs []string) ([]string, error) {
	cleanHost, err := validateRemoteHost(host)
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, 6)
	if allocateTTY {
		args = append(args, "-t")
	}
	if forwardAgent {
		args = append(args, "-A")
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

func (a *App) dispatchRemoteWithOptions(ctx context.Context, host string, interactive bool, forwardAgent bool, remoteWorkArgs []string) error {
	return a.dispatchRemoteWithOptionsTo(ctx, host, interactive, forwardAgent, remoteWorkArgs, a.out)
}

func (a *App) dispatchRemoteWithOptionsTo(ctx context.Context, host string, interactive bool, forwardAgent bool, remoteWorkArgs []string, stdout io.Writer) error {
	cleanHost, err := validateRemoteHost(host)
	if err != nil {
		return err
	}
	protocolArgs := prependClientProtocolArgs(remoteWorkArgs)
	allocateTTY := interactive && isTerminalReader(a.stdin)
	a.verbosef("remote dispatch to %s: %s", cleanHost, formatRemoteWorkCommand(protocolArgs))

	stderrCapture := &cappedBuffer{limit: remoteStderrCaptureLimit}
	stderrWriter := io.Writer(stderrCapture)
	if a.errOut != nil {
		stderrWriter = io.MultiWriter(a.errOut, stderrCapture)
	}

	var runErr error
	if a.remoteRunner != nil {
		runErr = a.remoteRunner(ctx, cleanHost, allocateTTY, protocolArgs, a.stdin, stdout, stderrWriter)
	} else {
		sshArgs, buildErr := buildSSHCommandArgsWithOptions(cleanHost, allocateTTY, forwardAgent, protocolArgs)
		if buildErr != nil {
			return buildErr
		}
		runErr = runProcess(ctx, "ssh", sshArgs, processOptions{
			Stdin:  a.stdin,
			Stdout: stdout,
			Stderr: stderrWriter,
		})
	}
	return translateRemoteProtocolError(cleanHost, runErr, stderrCapture.String())
}

// dispatchRemoteJSONWithOptions dispatches a --json command over SSH and rewrites
// any top-level "host": "local" fields in the returned JSON object or array to
// hostLabel so callers see the resolved remote host instead of "local".
func (a *App) dispatchRemoteJSONWithOptions(ctx context.Context, sshTarget string, hostLabel string, forwardAgent bool, remoteWorkArgs []string) error {
	var buf bytes.Buffer
	if err := a.dispatchRemoteWithOptionsTo(ctx, sshTarget, false, forwardAgent, remoteWorkArgs, &buf); err != nil {
		return err
	}
	if buf.Len() == 0 {
		return nil
	}
	label := strings.TrimSpace(hostLabel)
	if label == "" {
		label = strings.TrimSpace(sshTarget)
	}
	rewritten := rewriteRemoteJSONHost(buf.Bytes(), label)
	_, err := a.out.Write(rewritten)
	return err
}

func rewriteRemoteJSONHost(raw []byte, hostLabel string) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || hostLabel == "" {
		return raw
	}
	switch trimmed[0] {
	case '{':
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return raw
		}
		if cur, ok := obj["host"].(string); ok && (cur == "" || cur == "local") {
			obj["host"] = hostLabel
			var out bytes.Buffer
			if err := json.NewEncoder(&out).Encode(obj); err == nil {
				return out.Bytes()
			}
		}
	case '[':
		var list []map[string]any
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return raw
		}
		changed := false
		for i := range list {
			if cur, ok := list[i]["host"].(string); ok && (cur == "" || cur == "local") {
				list[i]["host"] = hostLabel
				changed = true
			}
		}
		if changed {
			var out bytes.Buffer
			if err := json.NewEncoder(&out).Encode(list); err == nil {
				return out.Bytes()
			}
		}
	}
	return raw
}
