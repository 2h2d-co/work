package work

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
)

// Typed CLI process exit codes (0–7).
const (
	ExitSuccess            = 0
	ExitInternal           = 1
	ExitUsage              = 2
	ExitNotFound           = 3
	ExitConflict           = 4
	ExitRuntimeUnavailable = 5
	ExitPrepFailed         = 6
	ExitPolicyRefused      = 7
)

// Stable machine-readable CLI error codes for structured error envelopes.
const (
	ErrCodeInternal           = "internal_error"
	ErrCodeInvalidArgument    = "invalid_argument"
	ErrCodeConfigError        = "config_error"
	ErrCodeNotFound           = "not_found"
	ErrCodeConflict           = "conflict"
	ErrCodeRuntimeUnavailable = "runtime_unavailable"
	ErrCodeTransportError     = "transport_error"
	ErrCodeProtocolMismatch   = "protocol_mismatch"
	ErrCodePrepFailed         = "prep_failed"
	ErrCodePolicyRefused      = "policy_refused"
	ErrCodeUntrustedConfig    = "untrusted_config"
	ErrCodeDirtyWorktree      = "dirty_worktree"
	ErrCodeRestartRequired    = "restart_required"
)

// ExitError wraps an error with the process exit code work should use.
type ExitError struct {
	Code int
	Err  error
}

func (e ExitError) Error() string {
	if e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e ExitError) Unwrap() error {
	return e.Err
}

// CLIError represents a categorized CLI error carrying a machine-readable code
// and a typed process exit code (1–7).
type CLIError struct {
	Code     string
	ExitCode int
	Message  string
	Err      error
}

// Error returns the human-readable error message for CLIError.
func (e CLIError) Error() string {
	if strings.TrimSpace(e.Message) != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Code
}

// Unwrap returns the underlying cause wrapped by CLIError.
func (e CLIError) Unwrap() error {
	return e.Err
}

// ReportedError wraps an error whose user-facing output (such as a remote
// --json ErrorEnvelope already streamed to stderr) has already been written, so
// top-level CLI error reporting preserves its exit code without duplicating it.
type ReportedError struct {
	Err error
}

// Error returns the wrapped error message.
func (e ReportedError) Error() string {
	if e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

// Unwrap returns the wrapped error.
func (e ReportedError) Unwrap() error {
	return e.Err
}

// IsAlreadyReportedError reports whether err wraps a ReportedError.
func IsAlreadyReportedError(err error) bool {
	if err == nil {
		return false
	}
	var reported ReportedError
	return errors.As(err, &reported)
}

// ErrorEnvelope is the structured JSON error object emitted to stderr when
// --json was requested on a failing command.
type ErrorEnvelope struct {
	Error ErrorEnvelopeDetail `json:"error"`
}

// ErrorEnvelopeDetail contains the structured fields of a CLI error response.
type ErrorEnvelopeDetail struct {
	Code     string `json:"code"`
	ExitCode int    `json:"exit_code"`
	Message  string `json:"message"`
}

func newCLIError(exitCode int, code string, message string, err error) error {
	if exitCode <= 0 {
		exitCode = ExitInternal
	}
	if strings.TrimSpace(code) == "" {
		code = defaultErrorCodeForExitCode(exitCode)
	}
	return CLIError{
		Code:     code,
		ExitCode: exitCode,
		Message:  message,
		Err:      err,
	}
}

// wrapCLIError wraps err in a CLIError with exitCode and code unless err is nil
// or already carries a CLIError classification.
func wrapCLIError(exitCode int, code string, err error) error {
	if err == nil {
		return nil
	}
	if _, ok := extractCLIError(err); ok {
		return err
	}
	return newCLIError(exitCode, code, err.Error(), err)
}

func extractCLIError(err error) (CLIError, bool) {
	if err == nil {
		return CLIError{}, false
	}
	var ptr *CLIError
	if errors.As(err, &ptr) && ptr != nil {
		return *ptr, true
	}
	var val CLIError
	if errors.As(err, &val) {
		return val, true
	}
	return CLIError{}, false
}

func defaultErrorCodeForExitCode(exitCode int) string {
	switch exitCode {
	case ExitUsage:
		return ErrCodeInvalidArgument
	case ExitNotFound:
		return ErrCodeNotFound
	case ExitConflict:
		return ErrCodeConflict
	case ExitRuntimeUnavailable:
		return ErrCodeRuntimeUnavailable
	case ExitPrepFailed:
		return ErrCodePrepFailed
	case ExitPolicyRefused:
		return ErrCodePolicyRefused
	default:
		return ErrCodeInternal
	}
}

func classifyFallbackError(err error) (int, string) {
	if err == nil {
		return ExitSuccess, ""
	}
	if errors.Is(err, errSessionNotFound) || errors.Is(err, errSnapshotNotFound) {
		return ExitNotFound, ErrCodeNotFound
	}
	if errors.Is(err, errSessionAmbiguous) || errors.Is(err, errSnapshotAmbiguous) {
		return ExitConflict, ErrCodeConflict
	}

	msg := err.Error()
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "untrusted work.toml") {
		return ExitPolicyRefused, ErrCodeUntrustedConfig
	}
	if isCobraUsageError(msg) {
		return ExitUsage, ErrCodeInvalidArgument
	}
	if strings.Contains(lower, "no container runtime available") ||
		strings.Contains(lower, "docker daemon unavailable") ||
		strings.Contains(lower, "docker not found on path") ||
		strings.Contains(lower, "apple container system unavailable") ||
		strings.Contains(lower, "container cli not found on path") ||
		strings.Contains(lower, "apple container runtime is only supported on macos") {
		return ExitRuntimeUnavailable, ErrCodeRuntimeUnavailable
	}
	if errors.Is(err, exec.ErrNotFound) && strings.Contains(lower, "ssh") {
		return ExitRuntimeUnavailable, ErrCodeTransportError
	}
	return ExitInternal, ErrCodeInternal
}

func isCobraUsageError(msg string) bool {
	prefixes := []string{
		"unknown flag:",
		"unknown shorthand flag:",
		"unknown command ",
		"flag needs an argument:",
		"invalid argument ",
		"accepts ",
		"requires at least ",
		"requires at most ",
		"expected exactly ",
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(msg, prefix) {
			return true
		}
	}
	return false
}

// ExitCodeForError returns the process exit code for err:
//   - 0 when err is nil
//   - CLIError.ExitCode when err wraps a CLIError (1–7)
//   - ExitError.Code when err wraps a child-process ExitError
//   - a classified typed exit code for known sentinel or usage errors
//   - 1 otherwise
func ExitCodeForError(err error) int {
	if err == nil {
		return ExitSuccess
	}
	if cliErr, ok := extractCLIError(err); ok {
		if cliErr.ExitCode > 0 {
			return cliErr.ExitCode
		}
		return ExitInternal
	}
	var exitErr ExitError
	if errors.As(err, &exitErr) && exitErr.Code > 0 {
		return exitErr.Code
	}
	code, _ := classifyFallbackError(err)
	return code
}

// ErrorCodeForError returns the stable machine-readable error code for err.
func ErrorCodeForError(err error) string {
	if err == nil {
		return ""
	}
	if cliErr, ok := extractCLIError(err); ok {
		if strings.TrimSpace(cliErr.Code) != "" {
			return strings.TrimSpace(cliErr.Code)
		}
		return defaultErrorCodeForExitCode(cliErr.ExitCode)
	}
	var exitErr ExitError
	if errors.As(err, &exitErr) && exitErr.Code > 0 {
		return defaultErrorCodeForExitCode(exitErr.Code)
	}
	_, code := classifyFallbackError(err)
	return code
}

// WriteCLIError writes err to w as a structured JSON error envelope when
// jsonMode is true, or as a plain "Error: ..." line otherwise, and returns
// ExitCodeForError(err).
func WriteCLIError(w io.Writer, err error, jsonMode bool) int {
	if err == nil {
		return ExitSuccess
	}
	exitCode := ExitCodeForError(err)
	if w == nil || IsAlreadyReportedError(err) {
		return exitCode
	}
	if jsonMode {
		payload, marshalErr := json.Marshal(ErrorEnvelope{
			Error: ErrorEnvelopeDetail{
				Code:     ErrorCodeForError(err),
				ExitCode: exitCode,
				Message:  err.Error(),
			},
		})
		if marshalErr == nil {
			_, _ = w.Write(append(payload, '\n'))
			return exitCode
		}
	}
	_, _ = fmt.Fprintln(w, "Error:", err.Error())
	return exitCode
}
