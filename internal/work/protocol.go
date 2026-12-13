package work

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

const (
	currentClientProtocol    = 1
	clientProtocolFlag       = "--client-protocol"
	remoteStderrCaptureLimit = 16 * 1024
)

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
	if version == 0 || version <= currentClientProtocol {
		return nil
	}
	return newCLIError(
		ExitRuntimeUnavailable,
		ErrCodeTransportError,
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
			ErrCodeTransportError,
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
		if strings.Contains(line, "client protocol v") && strings.Contains(line, "supported protocol v") {
			return line
		}
	}
	return ""
}

type cappedBuffer struct {
	mu    sync.Mutex
	limit int
	buf   bytes.Buffer
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		return len(p), nil
	}
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		if len(p) <= remaining {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:remaining])
		}
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
