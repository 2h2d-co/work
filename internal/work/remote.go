package work

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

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

// extractHostFlag strips --host <val> / --host=<val> from raw CLI argv before
// `--` so the remaining arguments can be forwarded verbatim to a remote host.
func extractHostFlag(args []string) (host string, forwarded []string, err error) {
	forwarded = make([]string, 0, len(args))
	expectHostVal := false
	for i, arg := range args {
		if expectHostVal {
			host = arg
			expectHostVal = false
			continue
		}
		if arg == "--" {
			forwarded = append(forwarded, args[i:]...)
			break
		}
		if arg == "--host" {
			expectHostVal = true
			continue
		}
		if val, ok := strings.CutPrefix(arg, "--host="); ok {
			host = val
			continue
		}
		forwarded = append(forwarded, arg)
	}
	if expectHostVal {
		return "", nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, "flag needs an argument: --host", nil)
	}
	return host, forwarded, nil
}

// decodeArgv64IfPresent expands `work --argv64 <base64-json-array>` into the
// original verbatim argv slice. Base64 uses only [A-Za-z0-9+/=], requiring zero
// shell quoting on any remote login shell (bash, zsh, fish, tcsh, nu).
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
	var decoded []string
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("parse --argv64 JSON: %v", err), err)
	}
	return decoded, nil
}

func encodeArgv64(args []string) (string, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

func (a *App) runRemoteArgv(ctx context.Context, hostRaw string, forwardedArgs []string) error {
	if _, err := validateRemoteHost(hostRaw); err != nil {
		return wrapCLIError(ExitUsage, ErrCodeInvalidArgument, err)
	}
	target := hostRaw
	forwardAgent := false
	cfg, hasCfg, err := loadOptionalConfig(a.configPath)
	if err != nil {
		return err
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
	allocateTTY := isTerminalReader(a.stdin) && !CommandRequestedJSON(nil, forwardedArgs)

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

	err = runProcess(ctx, "ssh", sshArgs, processOptions{
		Stdin:  a.stdin,
		Stdout: a.out,
		Stderr: a.errOut,
	})
	if err != nil {
		return ReportedError{Err: err}
	}
	return nil
}
