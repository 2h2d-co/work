package work

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

const (
	progressModeNone = "none"
	progressModeJSON = "json"
)

const (
	progressPhaseImageCheck      = "image.check"
	progressPhaseImageBuild      = "image.build"
	progressPhaseWorkspaceCreate = "workspace.create"
	progressPhaseDepsHost        = "deps.host"
	progressPhaseDepsContainer   = "deps.container"
	progressPhaseContainerStart  = "container.start"
	progressPhaseHooks           = "hooks"
	progressPhaseReady           = "ready"
)

const (
	progressStatusStarted = "started"
	progressStatusOK      = "ok"
	progressStatusSkipped = "skipped"
	progressStatusError   = "error"
)

// progressEvent is a single NDJSON progress event emitted to stderr under
// --progress=json while keeping stdout untouched for command output.
type progressEvent struct {
	TS     string `json:"ts"`
	Phase  string `json:"phase"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type progressEmitter struct {
	enabled bool
	w       io.Writer
	mu      sync.Mutex
}

func validateProgressMode(raw string) (string, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	switch trimmed {
	case "", progressModeNone:
		return progressModeNone, nil
	case progressModeJSON:
		return progressModeJSON, nil
	default:
		return "", newCLIError(
			ExitUsage,
			ErrCodeInvalidArgument,
			fmt.Sprintf("unsupported --progress mode %q; expected none or json", raw),
			nil,
		)
	}
}

func newProgressEmitter(mode string, w io.Writer) *progressEmitter {
	return &progressEmitter{
		enabled: mode == progressModeJSON && w != nil,
		w:       w,
	}
}

func (p *progressEmitter) Enabled() bool {
	return p != nil && p.enabled
}

func (p *progressEmitter) Emit(phase string, status string, detail string) {
	if p == nil || !p.enabled {
		return
	}
	ev := progressEvent{
		TS:     time.Now().UTC().Format(time.RFC3339Nano),
		Phase:  phase,
		Status: status,
		Detail: strings.TrimSpace(detail),
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_, _ = p.w.Write(append(payload, '\n'))
}
