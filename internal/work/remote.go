package work

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// maxSSHControlDirLen leaves room for "/" + 40-char %C + "." + 16-char OpenSSH
// mux suffix + NUL within macOS's 104-byte sockaddr_un.sun_path limit.
const maxSSHControlDirLen = 45

type sshControlCheckFunc func(ctx context.Context, host string) bool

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

func sshControlMuxArgs() ([]string, error) {
	controlDir, err := ensureSSHControlDir()
	if err != nil {
		return nil, err
	}
	return []string{
		"-o", "LogLevel=ERROR",
		"-o", "ControlMaster=auto",
		"-o", "ControlPersist=60s",
		"-o", "ControlPath=" + filepath.Join(controlDir, "%C"),
	}, nil
}

func buildSSHCommandArgs(host string, allocateTTY bool, remoteWorkArgs []string) ([]string, error) {
	return buildSSHCommandArgsWithOptions(host, allocateTTY, false, remoteWorkArgs)
}

func buildSSHCommandArgsWithOptions(host string, allocateTTY bool, forwardAgent bool, remoteWorkArgs []string) ([]string, error) {
	cleanHost, err := validateRemoteHost(host)
	if err != nil {
		return nil, err
	}
	muxArgs, err := sshControlMuxArgs()
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, len(muxArgs)+6)
	args = append(args, muxArgs...)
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

func isSSHTransportExit255(err error) bool {
	var exitErr ExitError
	return errors.As(err, &exitErr) && exitErr.Code == 255
}

func (a *App) isSSHControlMasterAlive(ctx context.Context, host string) bool {
	if a.sshControlCheck != nil {
		return a.sshControlCheck(ctx, host)
	}
	if a.remoteRunner != nil {
		return false
	}
	controlDir, err := ensureSSHControlDir()
	if err != nil {
		return false
	}
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, _, err = runProcessCapture(
		checkCtx,
		"ssh",
		"",
		"-o", "LogLevel=ERROR",
		"-o", "ControlPath="+filepath.Join(controlDir, "%C"),
		"-O", "check",
		"--", host,
	)
	return err == nil
}

func formatRemoteTransportError(host string, stderrText string) string {
	trimmed := strings.TrimSpace(stderrText)
	if trimmed == "" {
		return fmt.Sprintf("remote transport to %s failed", host)
	}
	return fmt.Sprintf("remote transport to %s failed: %s", host, trimmed)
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
		if strings.HasPrefix(arg, clientProtocolFlag+"=") || strings.HasPrefix(arg, "-") {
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
	hasTrailingCmd := false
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
	return hasJSON && !hasProgressJSON && !hasTrailingCmd
}

func (a *App) dispatchRemoteWithOptions(ctx context.Context, host string, interactive bool, forwardAgent bool, remoteWorkArgs []string) error {
	return a.dispatchRemoteWithOptionsIO(ctx, host, interactive, forwardAgent, remoteWorkArgs, a.stdin, a.out)
}

func (a *App) dispatchRemoteWithOptionsTo(ctx context.Context, host string, interactive bool, forwardAgent bool, remoteWorkArgs []string, stdout io.Writer) error {
	return a.dispatchRemoteWithOptionsIO(ctx, host, interactive, forwardAgent, remoteWorkArgs, a.stdin, stdout)
}

func (a *App) dispatchRemoteWithOptionsIO(ctx context.Context, host string, interactive bool, forwardAgent bool, remoteWorkArgs []string, stdin io.Reader, stdout io.Writer) error {
	cleanHost, err := validateRemoteHost(host)
	if err != nil {
		return err
	}
	protocolArgs := prependClientProtocolArgs(remoteWorkArgs)
	allocateTTY := interactive && isTerminalReader(stdin)
	a.verbosef("remote dispatch to %s: %s", cleanHost, formatRemoteWorkCommand(redactRemoteArgsForLog(protocolArgs)))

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
	if !isRemoteExecCommand(remoteWorkArgs) {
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
	}
	if _, isCLI := extractCLIError(translated); !isCLI {
		if isSSHTransportExit255(translated) && !a.isSSHControlMasterAlive(ctx, cleanHost) {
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
	runErr := a.dispatchRemoteWithOptionsTo(ctx, sshTarget, false, forwardAgent, remoteWorkArgs, &buf)
	if buf.Len() > 0 {
		label := strings.TrimSpace(hostLabel)
		if label == "" {
			label = strings.TrimSpace(sshTarget)
		}
		if runErr == nil || json.Valid(bytes.TrimSpace(buf.Bytes())) {
			if _, writeErr := a.out.Write(rewriteRemoteJSONHost(buf.Bytes(), label)); writeErr != nil && runErr == nil {
				return writeErr
			}
		}
	}
	return runErr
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

// wrapRemoteForwarding installs unified root-level --host SSH dispatch on every
// runnable command in the command tree so individual commands never duplicate
// remote flag serialization or dispatch boilerplate.
func (a *App) wrapRemoteForwarding(root *cobra.Command) {
	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		for _, child := range cmd.Commands() {
			walk(child)
		}
		if cmd == root || cmd.RunE == nil {
			return
		}
		origRunE := cmd.RunE
		cmd.RunE = func(c *cobra.Command, posArgs []string) error {
			handled, err := a.maybeForwardCommandRemote(c, posArgs)
			if handled {
				return err
			}
			return origRunE(c, posArgs)
		}
	}
	walk(root)
}

type remoteOnAliasOverrides struct {
	applied       bool
	name          string
	workspacePath string
	workspaceRoot bool
	repos         []string
	runtimeFlag   string
}

func flagBoolValue(cmd *cobra.Command, name string) bool {
	f := cmd.Flags().Lookup(name)
	return f != nil && f.Value.String() == "true"
}

func flagStringValue(cmd *cobra.Command, name string) string {
	f := cmd.Flags().Lookup(name)
	if f == nil {
		return ""
	}
	return f.Value.String()
}

func flagIntValue(cmd *cobra.Command, name string) int {
	val, err := cmd.Flags().GetInt(name)
	if err != nil {
		return 0
	}
	return val
}

func (a *App) maybeForwardCommandRemote(cmd *cobra.Command, posArgs []string) (bool, error) {
	fields := strings.Fields(cmd.CommandPath())
	if len(fields) < 2 {
		return false, nil
	}
	subPath := fields[1:]
	topCmd := subPath[0]

	if topCmd == "init" || topCmd == "completion" || topCmd == "man" || topCmd == "help" {
		if isRemoteHost(a.host) {
			return true, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("--host is not supported for `work %s`", strings.Join(subPath, " ")), nil)
		}
		return false, nil
	}

	if flagBoolValue(cmd, "all-hosts") {
		if cmd.Flags().Changed("host") || strings.TrimSpace(a.host) != "" {
			return true, newCLIError(ExitUsage, ErrCodeInvalidArgument, "--all-hosts cannot be combined with --host", nil)
		}
		return false, nil
	}

	optionalCfg := a.loadOptionalConfig()
	var sshTarget string
	var forwardAgent bool
	var hostRuntime string
	var onOverrides remoteOnAliasOverrides

	if topCmd == "on" && len(posArgs) >= 1 {
		reposFlag, _ := cmd.Flags().GetStringSlice("repos")
		rName, rWS, rWSRoot, rRepos, rRuntime, rHost, fwd := resolveOnAliases(
			optionalCfg,
			posArgs[0],
			flagStringValue(cmd, "workspace"),
			flagBoolValue(cmd, "workspace-root"),
			reposFlag,
			flagStringValue(cmd, "runtime"),
			a.host,
		)
		if !isRemoteHost(rHost) {
			return false, nil
		}
		sshTarget = rHost
		forwardAgent = fwd
		onOverrides = remoteOnAliasOverrides{
			applied:       true,
			name:          rName,
			workspacePath: rWS,
			workspaceRoot: rWSRoot,
			repos:         rRepos,
			runtimeFlag:   rRuntime,
		}
	} else {
		if !isRemoteHost(a.host) {
			return false, nil
		}
		sshTarget, forwardAgent, hostRuntime = optionalCfg.ResolveHostAlias(a.host)
	}

	if topCmd == "exec" {
		statusFD := flagIntValue(cmd, "status-fd")
		if statusFD < 0 {
			return true, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid --status-fd %d: must be >= 0", statusFD), nil)
		}
		if err := validateAndPrepareStatusFD(statusFD); err != nil {
			return true, err
		}
		if len(posArgs) < 2 {
			err := newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("requires at least 2 arg(s), only received %d", len(posArgs)), nil)
			if statusFD > 0 {
				_ = writeExecStatusFD(statusFD, false, err)
			}
			return true, err
		}
		if cmd.Flags().Changed("lease") && strings.TrimSpace(flagStringValue(cmd, "lease")) == "" {
			err := newCLIError(ExitUsage, ErrCodeInvalidArgument, "--lease owner must not be empty", nil)
			if statusFD > 0 {
				_ = writeExecStatusFD(statusFD, false, err)
			}
			return true, err
		}
		remoteArgs, buildErr := buildForwardedCommandArgs(cmd, posArgs, subPath, hostRuntime, onOverrides)
		if buildErr != nil {
			if statusFD > 0 {
				_ = writeExecStatusFD(statusFD, false, buildErr)
			}
			return true, buildErr
		}
		interactive := isRemoteCommandInteractive(cmd, topCmd)

		dispatchCtx, stopSignals := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stopSignals()

		hasLease := strings.TrimSpace(flagStringValue(cmd, "lease")) != ""
		killOnExit := flagBoolValue(cmd, "kill-on-exit")
		effectiveKillOnExit := killOnExit || (hasLease && !cmd.Flags().Changed("kill-on-exit"))
		usesUserStdin := interactive || flagBoolValue(cmd, "stdin")
		execStdin := a.stdin
		if (hasLease || effectiveKillOnExit) && !usesUserStdin {
			remoteArgs = insertFlagBeforeDash(remoteArgs, "--cancel-on-stdin-eof")
			keepaliveR, keepaliveW, pipeErr := os.Pipe()
			if pipeErr == nil {
				doneKeepalive := make(chan struct{})
				go func() {
					select {
					case <-dispatchCtx.Done():
						_ = keepaliveW.Close()
					case <-doneKeepalive:
					}
				}()
				defer func() {
					close(doneKeepalive)
					_ = keepaliveW.Close()
					_ = keepaliveR.Close()
				}()
				execStdin = keepaliveR
			}
		}

		if statusFD > 0 {
			return true, a.dispatchRemoteExecWithStatusFD(dispatchCtx, sshTarget, interactive, forwardAgent, remoteArgs, statusFD, execStdin)
		}
		return true, a.dispatchRemoteWithOptionsIO(dispatchCtx, sshTarget, interactive, forwardAgent, remoteArgs, execStdin, a.out)
	}

	remoteArgs, buildErr := buildForwardedCommandArgs(cmd, posArgs, subPath, hostRuntime, onOverrides)
	if buildErr != nil {
		return true, buildErr
	}
	interactive := isRemoteCommandInteractive(cmd, topCmd)

	jsonMode := flagBoolValue(cmd, "json")
	if jsonMode && (topCmd != "events" || !flagBoolValue(cmd, "follow")) {
		return true, a.dispatchRemoteJSONWithOptions(cmd.Context(), sshTarget, sshTarget, forwardAgent, remoteArgs)
	}
	return true, a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, interactive, forwardAgent, remoteArgs)
}

func isRemoteCommandInteractive(cmd *cobra.Command, topCmd string) bool {
	switch topCmd {
	case "resume":
		return true
	case "on":
		return !flagBoolValue(cmd, "detach") && !flagBoolValue(cmd, "plan") && !flagBoolValue(cmd, "json")
	case "fork":
		return !flagBoolValue(cmd, "detach") && !flagBoolValue(cmd, "json")
	case "exec":
		return flagBoolValue(cmd, "tty")
	default:
		return false
	}
}

func redactRemoteArgsForLog(args []string) []string {
	out := make([]string, len(args))
	copy(out, args)
	for i := 0; i < len(out); i++ {
		if out[i] == "--" {
			break
		}
		if (out[i] == "--env" || out[i] == "-e") && i+1 < len(out) {
			if eq := strings.IndexByte(out[i+1], '='); eq > 0 {
				out[i+1] = out[i+1][:eq+1] + "<redacted>"
			}
			i++
			continue
		}
		if strings.HasPrefix(out[i], "--env=") {
			val := strings.TrimPrefix(out[i], "--env=")
			if eq := strings.IndexByte(val, '='); eq > 0 {
				out[i] = "--env=" + val[:eq+1] + "<redacted>"
			}
		}
	}
	return out
}

func buildForwardedCommandArgs(
	cmd *cobra.Command,
	posArgs []string,
	subPath []string,
	hostRuntime string,
	onOverrides remoteOnAliasOverrides,
) ([]string, error) {
	dash := cmd.ArgsLenAtDash()
	var beforeDash, afterDash []string
	hasDash := dash >= 0
	if hasDash {
		beforeDash = slices.Clone(posArgs[:dash])
		afterDash = slices.Clone(posArgs[dash:])
	} else if len(subPath) == 1 && subPath[0] == "exec" && len(posArgs) >= 2 {
		beforeDash = slices.Clone(posArgs[:1])
		afterDash = slices.Clone(posArgs[1:])
		hasDash = true
	} else {
		beforeDash = slices.Clone(posArgs)
	}
	if onOverrides.applied && len(beforeDash) >= 1 {
		beforeDash[0] = onOverrides.name
	}

	remoteArgs := make([]string, 0, len(subPath)+len(posArgs)+8)
	remoteArgs = append(remoteArgs, subPath...)
	remoteArgs = append(remoteArgs, beforeDash...)

	var visitErr error
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if visitErr != nil {
			return
		}
		switch f.Name {
		case "host", "config", "client-protocol", "status-fd", "remote-status-file", "cancel-on-stdin-eof", "verbose", "debug":
			return
		}
		if onOverrides.applied {
			switch f.Name {
			case "workspace", "workspace-root", "repos", "runtime":
				return
			}
		}
		if sv, ok := f.Value.(pflag.SliceValue); ok {
			values := sv.GetSlice()
			if len(subPath) == 1 && subPath[0] == "exec" && f.Name == "env" {
				resolved, err := resolveExecEnvFlags(values)
				if err != nil {
					visitErr = err
					return
				}
				values = resolved
			}
			for _, v := range values {
				remoteArgs = append(remoteArgs, "--"+f.Name, v)
			}
			return
		}
		if f.Value.Type() == "bool" {
			if f.Value.String() == "true" {
				remoteArgs = append(remoteArgs, "--"+f.Name)
			} else {
				remoteArgs = append(remoteArgs, "--"+f.Name+"=false")
			}
			return
		}
		remoteArgs = append(remoteArgs, "--"+f.Name, f.Value.String())
	})
	if visitErr != nil {
		return nil, visitErr
	}

	if onOverrides.applied {
		if strings.TrimSpace(onOverrides.workspacePath) != "" {
			remoteArgs = append(remoteArgs, "--workspace", onOverrides.workspacePath)
		}
		if onOverrides.workspaceRoot {
			remoteArgs = append(remoteArgs, "--workspace-root")
		}
		if len(onOverrides.repos) > 0 {
			remoteArgs = append(remoteArgs, "--repos", strings.Join(onOverrides.repos, ","))
		}
		if strings.TrimSpace(onOverrides.runtimeFlag) != "" {
			remoteArgs = append(remoteArgs, "--runtime", onOverrides.runtimeFlag)
		}
	} else if hostRuntime != "" && cmd.Flags().Lookup("runtime") != nil && !cmd.Flags().Changed("runtime") {
		remoteArgs = append(remoteArgs, "--runtime", hostRuntime)
	}

	if hasDash {
		remoteArgs = append(remoteArgs, "--")
		remoteArgs = append(remoteArgs, afterDash...)
	}
	return remoteArgs, nil
}

func insertFlagBeforeDash(args []string, flagArgs ...string) []string {
	idx := slices.Index(args, "--")
	if idx < 0 {
		out := make([]string, 0, len(args)+len(flagArgs))
		out = append(out, args...)
		out = append(out, flagArgs...)
		return out
	}
	out := make([]string, 0, len(args)+len(flagArgs))
	out = append(out, args[:idx]...)
	out = append(out, flagArgs...)
	out = append(out, args[idx:]...)
	return out
}

func (a *App) dispatchRemoteExecWithStatusFD(
	ctx context.Context,
	host string,
	interactive bool,
	forwardAgent bool,
	remoteArgs []string,
	statusFD int,
	stdin io.Reader,
) error {
	cleanHost, err := validateRemoteHost(host)
	if err != nil {
		_ = writeExecStatusFD(statusFD, false, err)
		return err
	}

	var statusFile string
	var readAndClean func() ([]byte, error)
	if a.remoteRunner != nil {
		tmpDir, mkErr := os.MkdirTemp("", "work-status-*")
		if mkErr != nil {
			_ = writeExecStatusFD(statusFD, false, mkErr)
			return mkErr
		}
		statusFile = filepath.Join(tmpDir, "status.json")
		readAndClean = func() ([]byte, error) {
			defer func() { _ = os.RemoveAll(tmpDir) }()
			return os.ReadFile(filepath.Clean(statusFile))
		}
	} else {
		muxArgs, muxErr := sshControlMuxArgs()
		if muxErr != nil {
			_ = writeExecStatusFD(statusFD, false, muxErr)
			return muxErr
		}
		mkArgs := append(slices.Clone(muxArgs), "--", cleanHost, `mktemp -d "${TMPDIR:-/tmp}/work-status.XXXXXX"`)
		stdout, stderr, mkErr := runProcessCapture(ctx, "ssh", "", mkArgs...)
		if mkErr != nil {
			transportErr := newCLIError(ExitRuntimeUnavailable, ErrCodeTransportError, formatRemoteTransportError(cleanHost, stderr), mkErr)
			_ = writeExecStatusFD(statusFD, false, transportErr)
			return transportErr
		}
		remoteDir := strings.TrimSpace(stdout)
		statusFile = path.Join(remoteDir, "status.json")
		readAndClean = func() ([]byte, error) {
			fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			cmdStr := fmt.Sprintf("cat %s 2>/dev/null; rm -rf %s", shellQuote(statusFile), shellQuote(remoteDir))
			fetchArgs := append(slices.Clone(muxArgs), "--", cleanHost, cmdStr)
			out, _, fetchErr := runProcessCapture(fetchCtx, "ssh", "", fetchArgs...)
			return []byte(out), fetchErr
		}
	}

	argsWithStatus := insertFlagBeforeDash(remoteArgs, "--remote-status-file", statusFile)
	dispatchErr := a.dispatchRemoteWithOptionsIO(ctx, cleanHost, interactive, forwardAgent, argsWithStatus, stdin, a.out)

	raw, readErr := readAndClean()
	var msg execStatusMessage
	if readErr == nil && json.Unmarshal(bytes.TrimSpace(raw), &msg) == nil && (msg.Kind == "command" || msg.Kind == "work_error") {
		if writeErr := writeRawExecStatusFD(statusFD, msg); writeErr != nil {
			if msg.Kind == "command" && (msg.CommandExitCode == nil || *msg.CommandExitCode == 0) {
				return newCLIError(ExitInternal, ErrCodeInternal, fmt.Sprintf("write --status-fd %d: %v", statusFD, writeErr), writeErr)
			}
		}
		if msg.Kind == "command" {
			if msg.CommandExitCode == nil || *msg.CommandExitCode == 0 {
				return nil
			}
			// A valid status file from remote work is authoritative even when
			// SSH exited 255 because the container command itself exited 255.
			return ExitError{
				Code: *msg.CommandExitCode,
				Err:  fmt.Errorf("remote command exited with status %d", *msg.CommandExitCode),
			}
		}
		workCode := msg.WorkExitCode
		if workCode <= 0 {
			workCode = ExitInternal
		}
		return newCLIError(workCode, msg.ErrorCode, msg.Message, dispatchErr)
	}

	// Status file unavailable (e.g. SSH transport drop or legacy remote work):
	// never emit work_exit_code=0 or exit 0.
	fallbackErr := dispatchErr
	if fallbackErr == nil {
		fallbackErr = newCLIError(
			ExitRuntimeUnavailable,
			ErrCodeTransportError,
			fmt.Sprintf("remote exec on %s did not return a readable status file", cleanHost),
			readErr,
		)
	}
	_ = writeExecStatusFD(statusFD, false, fallbackErr)
	return fallbackErr
}
