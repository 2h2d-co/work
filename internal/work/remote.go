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
	"sync"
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
	return buildSSHCommandArgsWithEnv(host, allocateTTY, forwardAgent, remoteWorkArgs, "")
}

func buildSSHCommandArgsWithEnv(host string, allocateTTY bool, forwardAgent bool, remoteWorkArgs []string, remoteErrorNonce string) ([]string, error) {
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
	args = append(args, "--", cleanHost, formatRemoteWorkCommandWithEnv(remoteWorkArgs, remoteErrorNonce))
	return args, nil
}

func formatRemoteWorkCommand(remoteWorkArgs []string) string {
	return formatRemoteWorkCommandWithEnv(remoteWorkArgs, "")
}

func formatRemoteWorkCommandWithEnv(remoteWorkArgs []string, remoteErrorNonce string) string {
	cleanNonce := strings.TrimSpace(remoteErrorNonce)
	extra := 1
	if cleanNonce != "" {
		extra = 3
	}
	parts := make([]string, 0, len(remoteWorkArgs)+extra)
	if cleanNonce != "" {
		parts = append(parts, "env", shellQuote(remoteErrorNonceEnv+"="+cleanNonce))
	}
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

func remoteJSONAndProgressFlags(remoteWorkArgs []string) (hasJSON bool, hasProgressJSON bool, hasTrailingCmd bool) {
	for i := 0; i < len(remoteWorkArgs); i++ {
		arg := remoteWorkArgs[i]
		if arg == "--" {
			hasTrailingCmd = i+1 < len(remoteWorkArgs)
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
	return hasJSON, hasProgressJSON, hasTrailingCmd
}

func shouldBufferRemoteStderr(remoteWorkArgs []string) bool {
	if isRemoteExecCommand(remoteWorkArgs) {
		return false
	}
	hasJSON, hasProgressJSON, hasTrailingCmd := remoteJSONAndProgressFlags(remoteWorkArgs)
	return hasJSON && !hasProgressJSON && !hasTrailingCmd
}

func shouldFilterRemoteNDJSONStderr(remoteWorkArgs []string) bool {
	if isRemoteExecCommand(remoteWorkArgs) {
		return false
	}
	hasJSON, hasProgressJSON, hasTrailingCmd := remoteJSONAndProgressFlags(remoteWorkArgs)
	return hasJSON && hasProgressJSON && !hasTrailingCmd
}

func hasRemoteJSONErrorsFlag(remoteWorkArgs []string) bool {
	for _, arg := range remoteWorkArgs {
		if arg == "--" {
			break
		}
		if arg == "--remote-json-errors" {
			return true
		}
		if strings.HasPrefix(arg, "--remote-json-errors=") {
			val := strings.TrimSpace(strings.TrimPrefix(arg, "--remote-json-errors="))
			return strings.EqualFold(val, "true") || val == "1"
		}
	}
	return false
}

func isSSHTransportExit255(err error) bool {
	var exitErr ExitError
	return errors.As(err, &exitErr) && exitErr.Code == 255
}

func isSSHTransportError(stderrText string) bool {
	trimmed := strings.TrimSpace(stderrText)
	if trimmed == "" {
		return false
	}
	for _, rawLine := range strings.Split(trimmed, "\n") {
		line := strings.ToLower(strings.TrimSpace(rawLine))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "ssh:") ||
			strings.HasPrefix(line, "ssh_") ||
			strings.HasPrefix(line, "kex_exchange_identification:") ||
			strings.HasPrefix(line, "banner exchange:") ||
			strings.HasPrefix(line, "client_loop: send disconnect:") ||
			strings.HasPrefix(line, "packet_write_wait:") ||
			strings.HasPrefix(line, "mux_client_") ||
			strings.HasPrefix(line, "muxserver_") ||
			strings.HasPrefix(line, "connection closed by ") ||
			strings.HasPrefix(line, "shared connection to ") {
			return true
		}
		for _, needle := range []string{
			"host key verification failed",
			"remote host identification has changed",
			"permission denied (",
			"too many authentication failures",
			"could not resolve hostname",
			"bad owner or permissions on ",
			"corrupted mac on input",
			"no matching key exchange method",
			"no matching host key type",
			"no matching cipher",
		} {
			if strings.Contains(line, needle) {
				return true
			}
		}
	}
	return false
}

type remoteFramedErrorFilterWriter struct {
	mu          sync.Mutex
	dst         io.Writer
	prefix      []byte
	lineBuf     []byte
	passThrough bool
	hasEnvelope bool
	envelope    ErrorEnvelope
}

func newRemoteFramedErrorFilterWriter(dst io.Writer, nonce string) *remoteFramedErrorFilterWriter {
	return &remoteFramedErrorFilterWriter{
		dst:    dst,
		prefix: []byte(remoteErrorFramePrefix + nonce + ":"),
	}
}

func (w *remoteFramedErrorFilterWriter) couldMatchPrefix(buf []byte) bool {
	if len(buf) <= len(w.prefix) {
		return bytes.HasPrefix(w.prefix, buf)
	}
	return bytes.HasPrefix(buf, w.prefix)
}

func (w *remoteFramedErrorFilterWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	written := len(p)
	for len(p) > 0 {
		if w.passThrough {
			idx := bytes.IndexByte(p, '\n')
			if idx < 0 {
				if w.dst != nil {
					_, _ = w.dst.Write(p)
				}
				return written, nil
			}
			if w.dst != nil {
				_, _ = w.dst.Write(p[:idx+1])
			}
			w.passThrough = false
			p = p[idx+1:]
			continue
		}

		idx := bytes.IndexByte(p, '\n')
		if idx >= 0 {
			w.lineBuf = append(w.lineBuf, p[:idx+1]...)
			w.consumeBufferedLine()
			p = p[idx+1:]
			continue
		}

		w.lineBuf = append(w.lineBuf, p...)
		if !w.couldMatchPrefix(w.lineBuf) || len(w.lineBuf) > remoteStderrCaptureLimit {
			if w.dst != nil && len(w.lineBuf) > 0 {
				_, _ = w.dst.Write(w.lineBuf)
			}
			w.lineBuf = w.lineBuf[:0]
			w.passThrough = true
		}
		return written, nil
	}
	return written, nil
}

func (w *remoteFramedErrorFilterWriter) consumeBufferedLine() {
	if len(w.lineBuf) == 0 {
		return
	}
	trimmed := bytes.TrimRight(w.lineBuf, "\r\n")
	if bytes.HasPrefix(trimmed, w.prefix) {
		payload := bytes.TrimSpace(trimmed[len(w.prefix):])
		if env, ok := decodeErrorEnvelopeBytes(payload); ok {
			w.envelope = env
			w.hasEnvelope = true
			w.lineBuf = w.lineBuf[:0]
			return
		}
	}
	if w.dst != nil {
		_, _ = w.dst.Write(w.lineBuf)
	}
	w.lineBuf = w.lineBuf[:0]
}

func (w *remoteFramedErrorFilterWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.consumeBufferedLine()
	w.passThrough = false
}

func (w *remoteFramedErrorFilterWriter) Envelope() (ErrorEnvelope, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.envelope, w.hasEnvelope
}

const maxNDJSONFilterLineBytes = 64 * 1024

type ndjsonFilterWriter struct {
	mu       sync.Mutex
	dst      io.Writer
	lineBuf  []byte
	dropping bool
}

func (w *ndjsonFilterWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	written := len(p)
	for len(p) > 0 {
		idx := bytes.IndexByte(p, '\n')
		if w.dropping {
			if idx < 0 {
				return written, nil
			}
			w.dropping = false
			p = p[idx+1:]
			continue
		}
		if idx < 0 {
			if len(w.lineBuf)+len(p) > maxNDJSONFilterLineBytes {
				w.lineBuf = w.lineBuf[:0]
				w.dropping = true
				return written, nil
			}
			w.lineBuf = append(w.lineBuf, p...)
			return written, nil
		}
		if len(w.lineBuf)+idx+1 > maxNDJSONFilterLineBytes {
			w.lineBuf = w.lineBuf[:0]
			p = p[idx+1:]
			continue
		}
		w.lineBuf = append(w.lineBuf, p[:idx+1]...)
		w.emitLineIfJSON(true)
		p = p[idx+1:]
	}
	return written, nil
}

func (w *ndjsonFilterWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.dropping {
		w.emitLineIfJSON(false)
	}
	w.dropping = false
}

func (w *ndjsonFilterWriter) emitLineIfJSON(hasNewline bool) {
	if len(w.lineBuf) == 0 {
		return
	}
	trimmed := bytes.TrimSpace(w.lineBuf)
	if len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed) && w.dst != nil {
		if hasNewline {
			_, _ = w.dst.Write(w.lineBuf)
		} else {
			_, _ = w.dst.Write(append(trimmed, '\n'))
		}
	}
	w.lineBuf = w.lineBuf[:0]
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
	filterNDJSON := shouldFilterRemoteNDJSONStderr(remoteWorkArgs)
	useFramedErrors := hasRemoteJSONErrorsFlag(remoteWorkArgs)

	remoteCtx := ctx
	var remoteErrorNonce string
	if useFramedErrors {
		var nonceErr error
		remoteErrorNonce, nonceErr = newRemoteErrorNonce()
		if nonceErr != nil {
			return nonceErr
		}
		remoteCtx = withRemoteErrorNonce(ctx, remoteErrorNonce)
	}

	stderrCapture := &cappedBuffer{limit: remoteStderrCaptureLimit}
	var framedFilter *remoteFramedErrorFilterWriter
	var ndjsonFilter *ndjsonFilterWriter
	stderrWriter := io.Writer(stderrCapture)
	switch {
	case useFramedErrors:
		framedFilter = newRemoteFramedErrorFilterWriter(a.errOut, remoteErrorNonce)
		stderrWriter = io.MultiWriter(framedFilter, stderrCapture)
	case filterNDJSON && a.errOut != nil:
		ndjsonFilter = &ndjsonFilterWriter{dst: a.errOut}
		stderrWriter = io.MultiWriter(ndjsonFilter, stderrCapture)
	case a.errOut != nil && !bufferStderrOnly:
		stderrWriter = io.MultiWriter(a.errOut, stderrCapture)
	}

	var runErr error
	if a.remoteRunner != nil {
		runErr = a.remoteRunner(remoteCtx, cleanHost, allocateTTY, protocolArgs, stdin, stdout, stderrWriter)
	} else {
		sshArgs, buildErr := buildSSHCommandArgsWithEnv(cleanHost, allocateTTY, forwardAgent, protocolArgs, remoteErrorNonce)
		if buildErr != nil {
			return buildErr
		}
		runErr = runProcess(remoteCtx, "ssh", sshArgs, processOptions{
			Stdin:  stdin,
			Stdout: stdout,
			Stderr: stderrWriter,
		})
	}
	if framedFilter != nil {
		framedFilter.Flush()
	}
	if ndjsonFilter != nil {
		ndjsonFilter.Flush()
	}
	if runErr == nil {
		return nil
	}
	stderrText := stderrCapture.String()
	translated := translateRemoteProtocolError(cleanHost, runErr, stderrText)
	if translated == nil {
		return nil
	}
	if useFramedErrors {
		if env, ok := framedFilter.Envelope(); ok {
			if _, isCLI := extractCLIError(translated); isCLI {
				return translated
			}
			exitCode := env.Error.ExitCode
			var exitErr ExitError
			if errors.As(translated, &exitErr) && exitErr.Code > 0 {
				exitCode = exitErr.Code
			}
			return newCLIError(exitCode, env.Error.Code, env.Error.Message, translated)
		}
	} else if env, ok := parseRemoteErrorEnvelope(stderrText); ok {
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
		if (!isExec || isSSHTransportError(stderrText)) && isSSHTransportExit255(translated) {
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
	if env, ok := decodeErrorEnvelopeBytes([]byte(trimmed)); ok {
		return env, true
	}
	lines := strings.Split(trimmed, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "{") {
			continue
		}
		if env, ok := decodeErrorEnvelopeBytes([]byte(line)); ok {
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
