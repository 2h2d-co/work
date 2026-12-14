package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// maxSSHControlDirLen leaves room for "/" + 40-char %C + "." + 16-char OpenSSH
// mux suffix + NUL within macOS's 104-byte sockaddr_un.sun_path limit.
const maxSSHControlDirLen = 45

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

func ensureSSHControlDir() (string, error) {
	name := fmt.Sprintf("work-ssh-%d", os.Getuid())
	dir := filepath.Join(os.TempDir(), name)
	if len(dir) > maxSSHControlDirLen || strings.ContainsAny(dir, " \t\r\n\"") {
		dir = filepath.Join(string(filepath.Separator)+"tmp", name)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create ssh control directory %s: %w", dir, err)
	}
	if err := ensurePrivateDir(dir, "ssh control directory"); err != nil {
		return "", err
	}
	return dir, nil
}

func buildSSHCommandArgsWithOptions(host string, allocateTTY bool, forwardAgent bool, remoteWorkArgs []string) ([]string, error) {
	cleanHost, err := validateRemoteHost(host)
	if err != nil {
		return nil, err
	}
	controlDir, err := ensureSSHControlDir()
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, 12)
	args = append(args,
		"-o", "ControlMaster=auto",
		"-o", "ControlPersist=60s",
		"-o", "ControlPath="+filepath.Join(controlDir, "%C"),
	)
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
	return a.dispatchRemoteWithOptionsIO(ctx, host, interactive, forwardAgent, remoteWorkArgs, a.stdin, a.out)
}

func (a *App) dispatchRemoteWithOptionsTo(ctx context.Context, host string, interactive bool, forwardAgent bool, remoteWorkArgs []string, stdout io.Writer) error {
	return a.dispatchRemoteWithOptionsIO(ctx, host, interactive, forwardAgent, remoteWorkArgs, a.stdin, stdout)
}

func isRemoteExecCommand(remoteWorkArgs []string) bool {
	for i := 0; i < len(remoteWorkArgs); i++ {
		arg := remoteWorkArgs[i]
		if arg == "--" {
			return false
		}
		if arg == clientProtocolFlag {
			i++
			continue
		}
		if strings.HasPrefix(arg, clientProtocolFlag+"=") {
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		return arg == "exec"
	}
	return false
}

func shouldBufferRemoteStderr(remoteWorkArgs []string) bool {
	if isRemoteExecCommand(remoteWorkArgs) {
		return false
	}
	hasJSON := false
	hasProgressJSON := false
	for i := 0; i < len(remoteWorkArgs); i++ {
		arg := remoteWorkArgs[i]
		if arg == "--" {
			break
		}
		switch {
		case arg == "--json":
			hasJSON = true
		case strings.HasPrefix(arg, "--json="):
			val := strings.TrimSpace(strings.TrimPrefix(arg, "--json="))
			hasJSON = strings.EqualFold(val, "true") || val == "1"
		case arg == "--progress" && i+1 < len(remoteWorkArgs):
			i++
			if strings.EqualFold(strings.TrimSpace(remoteWorkArgs[i]), progressModeJSON) {
				hasProgressJSON = true
			}
		case strings.HasPrefix(arg, "--progress="):
			val := strings.TrimSpace(strings.TrimPrefix(arg, "--progress="))
			if strings.EqualFold(val, progressModeJSON) {
				hasProgressJSON = true
			}
		}
	}
	return hasJSON && !hasProgressJSON
}

func isSSHTransportExit255(err error) bool {
	var exitErr ExitError
	return errors.As(err, &exitErr) && exitErr.Code == 255
}

func formatRemoteTransportError(host string, stderrText string) string {
	trimmed := strings.TrimSpace(stderrText)
	if trimmed == "" {
		return fmt.Sprintf("remote transport to %s failed", host)
	}
	return fmt.Sprintf("remote transport to %s failed: %s", host, trimmed)
}

func (a *App) dispatchRemoteWithOptionsIO(ctx context.Context, host string, interactive bool, forwardAgent bool, remoteWorkArgs []string, stdin io.Reader, stdout io.Writer) error {
	cleanHost, err := validateRemoteHost(host)
	if err != nil {
		return err
	}
	protocolArgs := prependClientProtocolArgs(remoteWorkArgs)
	allocateTTY := interactive && isTerminalReader(stdin)
	a.verbosef("remote dispatch to %s: %s", cleanHost, formatRemoteWorkCommand(protocolArgs))

	isExec := isRemoteExecCommand(remoteWorkArgs)
	bufferStderrOnly := shouldBufferRemoteStderr(remoteWorkArgs)

	stderrCapture := &cappedBuffer{limit: remoteStderrCaptureLimit}
	stderrWriter := io.Writer(stderrCapture)
	if a.errOut != nil && !bufferStderrOnly {
		stderrWriter = io.MultiWriter(a.errOut, stderrCapture)
	}

	var runErr error
	if a.remoteRunner != nil {
		runErr = a.remoteRunner(ctx, cleanHost, allocateTTY, protocolArgs, stdin, stdout, stderrWriter)
	} else {
		sshArgs, buildErr := buildSSHCommandArgsWithOptions(cleanHost, allocateTTY, forwardAgent, protocolArgs)
		if buildErr != nil {
			return buildErr
		}
		runErr = runProcess(ctx, "ssh", sshArgs, processOptions{
			Stdin:  stdin,
			Stdout: stdout,
			Stderr: stderrWriter,
		})
	}
	if runErr == nil {
		return nil
	}
	stderrText := stderrCapture.String()
	translated := translateRemoteProtocolError(cleanHost, runErr, stderrText)
	if translated == nil {
		return nil
	}
	if env, ok := parseRemoteErrorEnvelope(stderrText); ok {
		var cliErr error
		if _, isCLI := extractCLIError(translated); isCLI {
			cliErr = translated
		} else {
			exitCode := env.Error.ExitCode
			var exitErr ExitError
			if errors.As(translated, &exitErr) && exitErr.Code > 0 {
				exitCode = exitErr.Code
			}
			cliErr = newCLIError(exitCode, env.Error.Code, env.Error.Message, translated)
		}
		if a.errOut != nil {
			if bufferStderrOnly {
				_ = WriteCLIError(a.errOut, cliErr, true)
			}
			return ReportedError{Err: cliErr}
		}
		return cliErr
	}
	if _, isCLI := extractCLIError(translated); !isCLI {
		if !isExec && isSSHTransportExit255(translated) {
			return newCLIError(
				ExitRuntimeUnavailable,
				ErrCodeTransportError,
				formatRemoteTransportError(cleanHost, stderrText),
				translated,
			)
		}
		if bufferStderrOnly {
			if trimmed := strings.TrimSpace(stderrText); trimmed != "" {
				return newCLIError(
					ExitCodeForError(translated),
					ErrorCodeForError(translated),
					trimmed,
					translated,
				)
			}
		}
	}
	return translated
}

func parseRemoteErrorEnvelope(stderrOutput string) (ErrorEnvelope, bool) {
	trimmed := strings.TrimSpace(stderrOutput)
	if trimmed == "" {
		return ErrorEnvelope{}, false
	}
	tryDecode := func(raw string) (ErrorEnvelope, bool) {
		var env ErrorEnvelope
		if json.Unmarshal([]byte(raw), &env) != nil {
			return ErrorEnvelope{}, false
		}
		if strings.TrimSpace(env.Error.Code) == "" || env.Error.ExitCode <= 0 || strings.TrimSpace(env.Error.Message) == "" {
			return ErrorEnvelope{}, false
		}
		return env, true
	}
	if env, ok := tryDecode(trimmed); ok {
		return env, true
	}
	for _, rawLine := range strings.Split(trimmed, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		if env, ok := tryDecode(line); ok {
			return env, true
		}
	}
	return ErrorEnvelope{}, false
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
