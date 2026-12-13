package work

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

const (
	eventSessionCreated   = "session.created"
	eventSessionForked    = "session.forked"
	eventRepoAttached     = "repo.attached"
	eventSessionStopped   = "session.stopped"
	eventSessionResumed   = "session.resumed"
	eventSessionKilled    = "session.killed"
	eventSnapshotSaved    = "snapshot.saved"
	eventSnapshotRestored = "snapshot.restored"
	eventSessionRemoved   = "session.removed"

	eventFollowPollInterval = 200 * time.Millisecond
)

type sessionEvent struct {
	ID          int64          `json:"id"`
	SessionID   string         `json:"session_id"`
	SessionName string         `json:"session_name"`
	Type        string         `json:"type"`
	Payload     map[string]any `json:"payload"`
	CreatedAt   string         `json:"created_at"`
}

func ensureEventsSchemaInTx(tx *sql.Tx) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS session_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id TEXT NOT NULL,
	session_name TEXT NOT NULL,
	type TEXT NOT NULL,
	payload_json TEXT NOT NULL DEFAULT '{}',
	created_at TEXT NOT NULL
)`,
		`CREATE INDEX IF NOT EXISTS session_events_session_id_idx ON session_events(session_id, id)`,
		`CREATE INDEX IF NOT EXISTS session_events_id_idx ON session_events(id)`,
	}
	for _, stmt := range statements {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func (s *stateStore) appendEvent(
	ctx context.Context,
	sessionID string,
	sessionName string,
	eventType string,
	payload map[string]any,
) (int64, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("state store is not initialized")
	}
	trimmedID := strings.TrimSpace(sessionID)
	trimmedName := strings.TrimSpace(sessionName)
	trimmedType := strings.TrimSpace(eventType)
	if trimmedID == "" || trimmedType == "" {
		return 0, errors.New("event session_id and type are required")
	}

	payloadJSON := "{}"
	if len(payload) > 0 {
		raw, err := json.Marshal(payload)
		if err != nil {
			return 0, fmt.Errorf("encode event payload: %w", err)
		}
		payloadJSON = string(raw)
	}

	createdAt := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx, `INSERT INTO session_events(
	session_id, session_name, type, payload_json, created_at
) VALUES (?, ?, ?, ?, ?)`, trimmedID, trimmedName, trimmedType, payloadJSON, createdAt)
	if err != nil {
		return 0, fmt.Errorf("append %s event: %w", trimmedType, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read inserted event id: %w", err)
	}
	return id, nil
}

func (s *stateStore) listEvents(
	ctx context.Context,
	sessionFilter string,
	afterID int64,
	limit int,
) ([]sessionEvent, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("state store is not initialized")
	}

	var queryBuilder strings.Builder
	queryBuilder.WriteString(`SELECT id, session_id, session_name, type, payload_json, created_at FROM session_events WHERE id > ?`)
	args := []any{afterID}

	filter := strings.TrimSpace(sessionFilter)
	if filter != "" {
		queryBuilder.WriteString(` AND (session_id = ? OR session_name = ?)`)
		args = append(args, filter, filter)
	}
	queryBuilder.WriteString(` ORDER BY id ASC`)
	if limit > 0 {
		queryBuilder.WriteString(` LIMIT ?`)
		args = append(args, limit)
	}

	rows, err := s.db.QueryContext(ctx, queryBuilder.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("query session events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	events := make([]sessionEvent, 0)
	for rows.Next() {
		var ev sessionEvent
		var rawPayload string
		if scanErr := rows.Scan(&ev.ID, &ev.SessionID, &ev.SessionName, &ev.Type, &rawPayload, &ev.CreatedAt); scanErr != nil {
			return nil, fmt.Errorf("scan session event: %w", scanErr)
		}
		payload, decodeErr := unmarshalEventPayload(rawPayload)
		if decodeErr != nil {
			return nil, fmt.Errorf("decode payload_json for event %d: %w", ev.ID, decodeErr)
		}
		ev.Payload = payload
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate session events: %w", err)
	}
	return events, nil
}

func unmarshalEventPayload(raw string) (map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return map[string]any{}, nil
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return nil, err
	}
	if payload == nil {
		return map[string]any{}, nil
	}
	return payload, nil
}

type eventsRemoteArgsSpec struct {
	SessionRef string
	AfterID    int64
	Limit      int
	Follow     bool
	JSONOutput bool
}

func buildEventsRemoteArgs(spec eventsRemoteArgsSpec) []string {
	args := []string{"events"}
	if strings.TrimSpace(spec.SessionRef) != "" {
		args = append(args, strings.TrimSpace(spec.SessionRef))
	}
	if spec.AfterID > 0 {
		args = append(args, "--after", strconv.FormatInt(spec.AfterID, 10))
	}
	if spec.Limit > 0 {
		args = append(args, "--limit", strconv.Itoa(spec.Limit))
	}
	if spec.Follow {
		args = append(args, "--follow")
	}
	if spec.JSONOutput {
		args = append(args, "--json")
	}
	return args
}

func (a *App) newEventsCommand() *cobra.Command {
	var afterID int64
	var limit int
	var follow bool
	var host string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "events [SESSION]",
		Short: "Replay or stream resumable session lifecycle events",
		Long:  "Replay recorded session lifecycle events from SQLite state starting after a cursor ID, or continuously stream new events with --follow (NDJSON with --json).",
		Example: "  work events\n" +
			"  work events fix-auth --after 10 --json\n" +
			"  work events --follow --json",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if afterID < 0 {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("--after must be non-negative, got %d", afterID), nil)
			}
			if limit < 0 {
				return newCLIError(ExitUsage, ErrCodeInvalidArgument, fmt.Sprintf("--limit must be non-negative, got %d", limit), nil)
			}
			var sessionRef string
			if len(args) == 1 {
				sessionRef = strings.TrimSpace(args[0])
			}

			if isRemoteHost(host) {
				sshTarget, forwardAgent, _ := a.loadOptionalConfig().ResolveHostAlias(host)
				remoteArgs := buildEventsRemoteArgs(eventsRemoteArgsSpec{
					SessionRef: sessionRef,
					AfterID:    afterID,
					Limit:      limit,
					Follow:     follow,
					JSONOutput: jsonOutput,
				})
				if follow {
					return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, false, forwardAgent, remoteArgs)
				}
				if jsonOutput {
					return a.dispatchRemoteJSONWithOptions(cmd.Context(), sshTarget, sshTarget, forwardAgent, remoteArgs)
				}
				return a.dispatchRemoteWithOptions(cmd.Context(), sshTarget, false, forwardAgent, remoteArgs)
			}

			cfg, err := a.loadConfig()
			if err != nil {
				return err
			}
			store, err := a.openConfiguredStateStore(cfg)
			if err != nil {
				return err
			}
			defer func() { _ = store.close() }()

			sessionFilter := ""
			if sessionRef != "" {
				session, resolveErr := store.resolveSession(cmd.Context(), sessionRef)
				switch {
				case resolveErr == nil:
					sessionFilter = session.ID
				case errors.Is(resolveErr, errSessionNotFound):
					// Allow filtering removed or not-yet-created sessions by exact name or ID.
					sessionFilter = sessionRef
				default:
					return formatSessionLookupError(sessionRef, resolveErr)
				}
			}

			if follow {
				return a.followSessionEvents(cmd.Context(), store, sessionFilter, afterID, limit, jsonOutput)
			}
			return a.printSessionEventsOnce(cmd.Context(), store, sessionFilter, afterID, limit, jsonOutput)
		},
	}

	cmd.Flags().Int64Var(&afterID, "after", 0, "return only events with ID greater than this cursor")
	cmd.Flags().IntVar(&limit, "limit", 0, "maximum number of events to return (0 for unlimited)")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "stream new events continuously as they are recorded")
	cmd.Flags().StringVar(&host, "host", "", "run command on a remote SSH host or configured host alias")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "print JSON output (JSON array in one-shot mode, NDJSON with --follow)")
	return cmd
}

func (a *App) printSessionEventsOnce(
	ctx context.Context,
	store *stateStore,
	sessionFilter string,
	afterID int64,
	limit int,
	jsonOutput bool,
) error {
	events, err := store.listEvents(ctx, sessionFilter, afterID, limit)
	if err != nil {
		return err
	}
	if jsonOutput {
		return json.NewEncoder(a.out).Encode(events)
	}
	if len(events) == 0 {
		return nil
	}
	writer := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(writer, "ID\tCREATED\tSESSION\tTYPE\tPAYLOAD")
	for _, ev := range events {
		_, _ = fmt.Fprintf(writer, "%d\t%s\t%s\t%s\t%s\n",
			ev.ID, ev.CreatedAt, eventSessionLabel(ev), ev.Type, formatEventPayloadCompact(ev.Payload))
	}
	return writer.Flush()
}

func (a *App) followSessionEvents(
	ctx context.Context,
	store *stateStore,
	sessionFilter string,
	afterID int64,
	limit int,
	jsonOutput bool,
) error {
	cursor := afterID
	emitted := 0
	encoder := json.NewEncoder(a.out)

	emitBatch := func() (bool, error) {
		remaining := 0
		if limit > 0 {
			remaining = limit - emitted
			if remaining <= 0 {
				return true, nil
			}
		}
		events, err := store.listEvents(ctx, sessionFilter, cursor, remaining)
		if err != nil {
			return false, err
		}
		for _, ev := range events {
			if ev.ID > cursor {
				cursor = ev.ID
			}
			if jsonOutput {
				if encErr := encoder.Encode(ev); encErr != nil {
					return false, encErr
				}
			} else {
				if _, writeErr := fmt.Fprintf(a.out, "%d\t%s\t%s\t%s\t%s\n",
					ev.ID, ev.CreatedAt, eventSessionLabel(ev), ev.Type, formatEventPayloadCompact(ev.Payload)); writeErr != nil {
					return false, writeErr
				}
			}
			flushWriterIfSupported(a.out)
			emitted++
			if limit > 0 && emitted >= limit {
				return true, nil
			}
		}
		return false, nil
	}

	done, err := emitBatch()
	if err != nil {
		if isContextEndedErr(ctx.Err()) {
			return nil
		}
		return err
	}
	if done {
		return nil
	}

	ticker := time.NewTicker(eventFollowPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			if isContextEndedErr(ctx.Err()) {
				return nil
			}
			return ctx.Err()
		case <-ticker.C:
			done, err := emitBatch()
			if err != nil {
				if isContextEndedErr(ctx.Err()) {
					return nil
				}
				return err
			}
			if done {
				return nil
			}
		}
	}
}

func isContextEndedErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func eventSessionLabel(ev sessionEvent) string {
	if strings.TrimSpace(ev.SessionName) != "" {
		return ev.SessionName
	}
	return ev.SessionID
}

func formatEventPayloadCompact(payload map[string]any) string {
	if len(payload) == 0 {
		return "{}"
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

func flushWriterIfSupported(w io.Writer) {
	if f, ok := w.(interface{ Flush() error }); ok {
		_ = f.Flush()
		return
	}
	if f, ok := w.(interface{ Flush() }); ok {
		f.Flush()
	}
}
