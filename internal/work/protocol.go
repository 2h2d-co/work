package work

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

const (
	currentClientProtocol    = 2
	clientProtocolFlag       = "--client-protocol"
	remoteStderrCaptureLimit = 16 * 1024
)

func decodeErrorEnvelopeBytes(raw []byte) (ErrorEnvelope, bool) {
	var env ErrorEnvelope
	if json.Unmarshal(raw, &env) != nil {
		return ErrorEnvelope{}, false
	}
	if strings.TrimSpace(env.Error.Code) == "" || env.Error.ExitCode <= 0 || strings.TrimSpace(env.Error.Message) == "" {
		return ErrorEnvelope{}, false
	}
	return env, true
}

func prependClientProtocolArgs(args []string) []string {
	if len(args) >= 2 && args[0] == clientProtocolFlag {
		out := make([]string, len(args))
		copy(out, args)
		return out
	}
	out := make([]string, 0, len(args)+2)
	out = append(out, clientProtocolFlag, strconv.Itoa(currentClientProtocol))
	out = append(out, args...)
	return out
}

func validateClientProtocol(version int) error {
	if version < 0 {
		return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("invalid %s %d: must be >= 0", clientProtocolFlag, version), nil)
	}
	if version == 0 || version == currentClientProtocol {
		return nil
	}
	if version < currentClientProtocol {
		return newCLIError(
			ExitRuntimeUnavailable,
			ErrCodeProtocolMismatch,
			fmt.Sprintf(
				"client protocol v%d is older than required protocol v%d on this host; upgrade the local work client to match this host",
				version,
				currentClientProtocol,
			),
			nil,
		)
	}
	return newCLIError(
		ExitRuntimeUnavailable,
		ErrCodeProtocolMismatch,
		fmt.Sprintf(
			"client protocol v%d is newer than supported protocol v%d on this host; upgrade work on this host to match the client version",
			version,
			currentClientProtocol,
		),
		nil,
	)
}

func translateRemoteProtocolError(host string, err error, stderrOutput string) error {
	if err == nil {
		return nil
	}
	combined := stderrOutput
	if errText := err.Error(); errText != "" {
		if combined == "" {
			combined = errText
		} else {
			combined = combined + "\n" + errText
		}
	}
	if strings.Contains(combined, "unknown flag: "+clientProtocolFlag) {
		return newCLIError(
			ExitRuntimeUnavailable,
			ErrCodeTransportError,
			fmt.Sprintf(
				"remote work on %s does not support client protocol v%d (older work version installed); upgrade work on %s to match local version",
				host,
				currentClientProtocol,
				host,
			),
			err,
		)
	}
	if mismatch := extractRemoteProtocolMismatchLine(combined); mismatch != "" {
		return newCLIError(
			ExitRuntimeUnavailable,
			ErrCodeProtocolMismatch,
			fmt.Sprintf("remote work on %s rejected client protocol v%d: %s", host, currentClientProtocol, mismatch),
			err,
		)
	}
	return err
}

func extractRemoteProtocolMismatchLine(output string) string {
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "{") {
			var env ErrorEnvelope
			if json.Unmarshal([]byte(line), &env) == nil && strings.TrimSpace(env.Error.Message) != "" {
				line = strings.TrimSpace(env.Error.Message)
			}
		}
		line = strings.TrimPrefix(line, "Error:")
		line = strings.TrimSpace(line)
		if strings.Contains(line, "client protocol v") &&
			(strings.Contains(line, "supported protocol v") || strings.Contains(line, "required protocol v")) {
			return line
		}
	}
	return ""
}

// cappedBuffer retains the trailing limit bytes written to it so final
// diagnostics and structured error envelopes are never dropped after verbose
// build, dependency, or hook output.
type cappedBuffer struct {
	mu    sync.Mutex
	limit int
	buf   []byte
	start int
	full  bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 || len(p) == 0 {
		return len(p), nil
	}
	if len(p) >= b.limit {
		if len(b.buf) != b.limit {
			b.buf = make([]byte, b.limit)
		}
		copy(b.buf, p[len(p)-b.limit:])
		b.start = 0
		b.full = true
		return len(p), nil
	}
	if !b.full && len(b.buf)+len(p) <= b.limit {
		b.buf = append(b.buf, p...)
		if len(b.buf) == b.limit {
			b.full = true
			b.start = 0
		}
		return len(p), nil
	}
	if !b.full {
		oldLen := len(b.buf)
		if cap(b.buf) < b.limit {
			grown := make([]byte, b.limit)
			copy(grown, b.buf)
			b.buf = grown
		} else {
			b.buf = b.buf[:b.limit]
		}
		first := copy(b.buf[oldLen:], p)
		rem := p[first:]
		copy(b.buf, rem)
		b.start = len(rem)
		b.full = true
		return len(p), nil
	}
	first := copy(b.buf[b.start:], p)
	if first < len(p) {
		rem := p[first:]
		copy(b.buf, rem)
		b.start = len(rem)
	} else {
		b.start = (b.start + len(p)) % b.limit
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.full || b.start == 0 {
		return string(b.buf)
	}
	out := make([]byte, len(b.buf))
	n := copy(out, b.buf[b.start:])
	copy(out[n:], b.buf[:b.start])
	return string(out)
}
