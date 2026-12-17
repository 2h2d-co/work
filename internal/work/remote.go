package work

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

const (
	sshTransportExitCode = 255
	argv64VersionV2      = 2
)

type argv64PayloadV2 struct {
	Version int      `json:"v"`
	Bytes   []string `json:"b"`
}

func validateRemoteHost(host string) (string, error) {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return "", errors.New("remote host must not be empty")
	}
	if strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("invalid remote host %q: must not start with '-'", host)
	}
	for _, r := range trimmed {
		if r == '\x00' || r < 0x20 || r == 0x7f || r == ' ' || r == '\t' {
			return "", fmt.Errorf("invalid remote host %q: contains whitespace or control characters", host)
		}
	}
	return trimmed, nil
}

// flagTakesSeparateValue reports whether arg (without an inline `=`) is a
// known work CLI flag that consumes the following argv element as its value,
// so extractHostFlag will not misinterpret that value as --host or --config.
func flagTakesSeparateValue(subcmd string, arg string) bool {
	switch arg {
	case "--runtime", "--repo", "--branch", "--base", "--image", "--profile",
		"--port", "-p", "--mount-path", "--env", "-e", "--workdir", "-w",
		"--name", "--archived-older-than", "--tag", "-t", "--file",
		"--mise-config", "--mise-exclude", "--base-image", "--shell",
		"--canonical-root", "--home", "--cache-root":
		return true
	case "-f":
		return subcmd == "image"
	default:
		return false
	}
}

// extractHostFlag strips --host <val> / --host=<val> and --config <path> /
// --config=<path> from raw CLI argv before `--` so the remaining arguments can
// be forwarded verbatim to a remote host while resolving host aliases from the
// local config. Empty --host or --config values fail closed with ExitUsage.
func extractHostFlag(args []string) (host string, hasHost bool, configPath string, hasConfig bool, rest []string, err error) {
	rest = make([]string, 0, len(args))
	expectHostVal := false
	expectConfigVal := false
	skipNext := false
	subcmd := ""

	for i, arg := range args {
		if expectHostVal {
			if strings.TrimSpace(arg) == "" {
				return "", true, configPath, hasConfig, nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "remote host must not be empty", nil)
			}
			host = arg
			hasHost = true
			expectHostVal = false
			continue
		}
		if expectConfigVal {
			if strings.TrimSpace(arg) == "" {
				return host, hasHost, "", true, nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "flag --config must not be empty", nil)
			}
			configPath = arg
			hasConfig = true
			expectConfigVal = false
			continue
		}
		if skipNext {
			rest = append(rest, arg)
			skipNext = false
			continue
		}
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		if arg == "--host" {
			expectHostVal = true
			hasHost = true
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--host="); ok {
			hasHost = true
			if strings.TrimSpace(val) == "" {
				return "", true, configPath, hasConfig, nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "remote host must not be empty", nil)
			}
			host = val
			continue
		}
		if arg == "--config" {
			expectConfigVal = true
			hasConfig = true
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--config="); ok {
			hasConfig = true
			if strings.TrimSpace(val) == "" {
				return host, hasHost, "", true, nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "flag --config must not be empty", nil)
			}
			configPath = val
			continue
		}
		if flagTakesSeparateValue(subcmd, arg) {
			rest = append(rest, arg)
			skipNext = true
			continue
		}
		if subcmd == "" && !strings.HasPrefix(arg, "-") {
			subcmd = arg
		}
		rest = append(rest, arg)
	}
	if expectHostVal {
		return "", true, configPath, hasConfig, nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "flag needs an argument: --host", nil)
	}
	if expectConfigVal {
		return host, hasHost, "", true, nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "flag needs an argument: --config", nil)
	}
	return host, hasHost, configPath, hasConfig, rest, nil
}

// decodeArgv64IfPresent expands `work --argv64 <base64-payload>` into the
// original verbatim argv slice. Base64 uses only [A-Za-z0-9+/=], requiring zero
// shell quoting on any remote login shell (bash, zsh, fish, tcsh, nu).
// Both v2 (`{"v":2,"b":["<base64>",...]}` preserving arbitrary non-UTF-8 bytes)
// and legacy v1 (`["arg1",...]`) JSON payloads are accepted.
func decodeArgv64IfPresent(args []string) ([]string, error) {
	if len(args) == 0 {
		return args, nil
	}
	var encoded string
	switch {
	case args[0] == "--argv64":
		if len(args) != 2 {
			return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "--argv64 expects exactly one base64 argument", nil)
		}
		encoded = args[1]
	case strings.HasPrefix(args[0], "--argv64="):
		if len(args) != 1 {
			return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "--argv64 accepts no additional arguments", nil)
		}
		encoded = strings.TrimPrefix(args[0], "--argv64=")
	default:
		return args, nil
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("decode --argv64: %v", err), err)
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.HasPrefix(trimmed, []byte("[")) {
		var decoded []string
		if err := json.Unmarshal(trimmed, &decoded); err != nil {
			return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("parse --argv64 JSON: %v", err), err)
		}
		return decoded, nil
	}
	if bytes.HasPrefix(trimmed, []byte("{")) {
		var payload argv64PayloadV2
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&payload); err != nil {
			return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("parse --argv64 JSON: %v", err), err)
		}
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "parse --argv64 JSON: unexpected trailing data", err)
		}
		if payload.Version != argv64VersionV2 {
			return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("unsupported --argv64 payload version %d", payload.Version), nil)
		}
		if payload.Bytes == nil {
			return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "invalid --argv64 payload: missing bytes array", nil)
		}
		decoded := make([]string, len(payload.Bytes))
		for i, b64Arg := range payload.Bytes {
			rawArg, decErr := base64.StdEncoding.DecodeString(b64Arg)
			if decErr != nil {
				return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("decode --argv64 arg %d: %v", i, decErr), decErr)
			}
			decoded[i] = string(rawArg)
		}
		return decoded, nil
	}
	return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "parse --argv64 JSON: expected array or object", nil)
}

func encodeArgv64(args []string) (string, error) {
	encodedArgs := make([]string, len(args))
	for i, arg := range args {
		encodedArgs[i] = base64.StdEncoding.EncodeToString([]byte(arg))
	}
	raw, err := json.Marshal(argv64PayloadV2{
		Version: argv64VersionV2,
		Bytes:   encodedArgs,
	})
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

func shouldAllocateRemoteTTY(stdin io.Reader, stdout io.Writer, forwardedArgs []string) bool {
	return isTerminalReader(stdin) && isTerminalWriter(stdout) && !CommandRequestedJSON(nil, forwardedArgs)
}

func (a *App) runRemoteArgv(ctx context.Context, hostRaw string, configPath string, hasConfig bool, forwardedArgs []string) error {
	if _, err := validateRemoteHost(hostRaw); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	target := hostRaw
	forwardAgent := false

	var cfg *Config
	var hasCfg bool
	if hasConfig {
		loaded, err := LoadConfig(configPath)
		if err != nil {
			return wrapCLIError(ExitUsage, ErrCodeConfigError, err)
		}
		if !loaded.Exists {
			return newCLIError(ExitUsage, ErrCodeConfigError, fmt.Sprintf("work config not found at %s", loaded.Path), nil)
		}
		cfg = loaded
		hasCfg = true
	} else {
		loaded, ok, err := loadOptionalConfig(a.configPath)
		if err != nil {
			return err
		}
		cfg = loaded
		hasCfg = ok
	}
	if hasCfg {
		target, forwardAgent = cfg.ResolveHostAlias(hostRaw)
	}
	validatedTarget, err := validateRemoteHost(target)
	if err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}

	encoded, err := encodeArgv64(forwardedArgs)
	if err != nil {
		return err
	}
	jsonMode := CommandRequestedJSON(nil, forwardedArgs)
	allocateTTY := shouldAllocateRemoteTTY(a.stdin, a.out, forwardedArgs)

	if a.remoteRunner != nil {
		return a.remoteRunner(ctx, validatedTarget, allocateTTY, forwardedArgs, a.stdin, a.out, a.errOut)
	}

	sshArgs := make([]string, 0, 8)
	if allocateTTY {
		sshArgs = append(sshArgs, "-t")
	}
	if forwardAgent {
		sshArgs = append(sshArgs, "-A")
	}
	sshArgs = append(sshArgs, "--", validatedTarget, "work", "--argv64", encoded)

	var stderrBuf bytes.Buffer
	stderrWriter := a.errOut
	if jsonMode {
		stderrWriter = &stderrBuf
	}

	err = runProcess(ctx, "ssh", sshArgs, processOptions{
		Stdin:  a.stdin,
		Stdout: a.out,
		Stderr: stderrWriter,
	})
	if err == nil {
		if jsonMode && stderrBuf.Len() > 0 && a.errOut != nil {
			_, _ = a.errOut.Write(stderrBuf.Bytes())
		}
		return nil
	}
	if errors.Is(err, exec.ErrNotFound) {
		return newCLIError(ExitRuntimeUnavailable, ErrCodeTransportError, fmt.Sprintf("ssh not found on PATH: %v", err), err)
	}
	var exitErr ExitError
	if errors.As(err, &exitErr) {
		if exitErr.Code == sshTransportExitCode {
			detail := strings.TrimSpace(stderrBuf.String())
			msg := fmt.Sprintf("ssh transport failed for %s: %v", validatedTarget, exitErr)
			if detail != "" {
				msg = fmt.Sprintf("ssh transport failed for %s: %s", validatedTarget, detail)
			}
			return newCLIError(ExitRuntimeUnavailable, ErrCodeTransportError, msg, err)
		}
		if jsonMode && stderrBuf.Len() > 0 && a.errOut != nil {
			_, _ = a.errOut.Write(stderrBuf.Bytes())
		}
		return ReportedError{Err: err}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return newCLIError(ExitRuntimeUnavailable, ErrCodeTransportError, fmt.Sprintf("ssh transport failed for %s: %v", validatedTarget, err), err)
}
