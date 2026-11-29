package agents

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hanzoai/cloud/sdk/infer"
	"github.com/hanzoai/cloud/sdk/text"
	"github.com/zap-proto/zip"
)

// Wait bounds for POST /v1/agent/sessions/:id/wait (wait_agent_session).
// Kept under 60s so each wait completes cleanly inside edge proxy read timeouts
// (e.g. Cloudflare's 100s HTTP 524 ceiling) without forcing agents to burn
// tight immediate polling loops.
var (
	waitSessionDefault      = 50 * time.Second
	waitSessionMax          = 55 * time.Second
	waitSessionPollInterval = 500 * time.Millisecond
)

// waitSessionIn waits for a session to reach a terminal status or a bounded timeout.
type waitSessionIn struct {
	// ID is the session to wait on, from the path (also accepts sessionId, session_id, or session in JSON).
	ID string `json:"id"`
	// TimeoutSeconds bounds how long to wait before returning the session's current
	// state. Defaults to 50 and is capped at 55 so each wait stays inside edge proxy
	// timeouts; call again when timedOut is true.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// sessionWaitOut is the result of waiting on a session until it ends or the wait window elapses.
type sessionWaitOut struct {
	// ID is the session that was waited on.
	ID string `json:"id"`
	// Status is the session's status when the wait returned: queued, running, paused, done, error, or stopped.
	Status string `json:"status"`
	// Terminal is true when the session reached a terminal status (done, error, or stopped).
	Terminal bool `json:"terminal"`
	// TimedOut is true when the wait window elapsed while the session was still active.
	TimedOut bool `json:"timedOut"`
	// Summary is a concise human-readable summary of the session's terminal outcome or current activity.
	Summary string `json:"summary,omitempty"`
	// Message is the latest assistant message, answer, or plan produced by the session, when available.
	Message string `json:"message,omitempty"`
	// Error explains why the session failed, when it ended in error.
	Error string `json:"error,omitempty"`
	// Branch is the git branch the session wrote, when applicable.
	Branch string `json:"branch,omitempty"`
	// PR is the pull request URL opened by the session, when applicable.
	PR string `json:"pr,omitempty"`
	// Events is the total number of events recorded on the session.
	Events int `json:"events"`
	// UpdatedAt is the session's last-activity timestamp, RFC 3339 in UTC.
	UpdatedAt string `json:"updatedAt"`
}

// WaitSession waits for a session to reach a terminal status (done, error, or
// stopped) or until timeoutSeconds elapses (default 50s, max 55s), then returns
// the session's status, final summary, latest assistant message, and any error.
// Use this after create_agent_coding instead of tight polling loops.
//
// Example: {"id": "sess_1", "timeoutSeconds": 50}
func (o sessionOps) wait(ctx context.Context, in *waitSessionIn) (*sessionWaitOut, error) {
	s := o.s
	sto, org, err := tenantStore(ctx, &s.State)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(in.ID)
	s.State.orphaned(ctx, sto, org, id)
	x, err := visible(ctx, sto, org, id)
	if err != nil {
		return nil, err
	}
	if isTerminalWaitStatus(x.Status) {
		return buildWaitOut(ctx, sto, org, x, false), nil
	}

	budget := waitSessionDefault
	if in.TimeoutSeconds > 0 {
		budget = time.Duration(in.TimeoutSeconds) * time.Second
	}
	if budget > waitSessionMax {
		budget = waitSessionMax
	}
	if budget <= 0 {
		budget = time.Second
	}

	timer := time.NewTimer(budget)
	defer timer.Stop()

	var updates <-chan streamUpdate
	if s != nil && s.State.bus != nil {
		ch, unsub := s.State.bus.subscribe(org)
		defer unsub()
		updates = ch
	}
	ticker := time.NewTicker(waitSessionPollInterval)
	defer ticker.Stop()

	for {
		// Re-check immediately after subscribing so a transition published
		// between the initial read and bus.subscribe is never missed.
		s.State.orphaned(ctx, sto, org, id)
		cur, err := visible(ctx, sto, org, id)
		if err != nil {
			return nil, err
		}
		x = cur
		if isTerminalWaitStatus(x.Status) {
			return buildWaitOut(ctx, sto, org, x, false), nil
		}

		select {
		case <-ctx.Done():
			if ctx.Err() != nil {
				return nil, zip.Errorf(http.StatusRequestTimeout, "wait canceled: %v", context.Cause(ctx))
			}
		case <-timer.C:
			s.State.orphaned(ctx, sto, org, id)
			if cur, err := visible(ctx, sto, org, id); err == nil {
				x = cur
			}
			return buildWaitOut(ctx, sto, org, x, !isTerminalWaitStatus(x.Status)), nil
		case _, ok := <-updates:
			if !ok {
				updates = nil // bus dropped subscriber; ticker continues polling
			}
		case <-ticker.C:
		}
	}
}

func isTerminalWaitStatus(status string) bool {
	return isTerminalStatus(status) || status == "failed" || status == "canceled"
}

func buildWaitOut(ctx context.Context, sto *Store, org string, x Session, timedOut bool) *sessionWaitOut {
	evCount, _ := sto.CountEvents(ctx, org, x.ID)
	evs, _ := sto.TailEvents(ctx, org, x.ID, 100)

	var (
		summary  string
		lastLine string
		message  string
		errText  string
		branch   = x.Branch
		pr       = x.PR
	)

	for _, e := range evs {
		t := narrate(e)
		if t.end != "" {
			summary = t.end
		}
		if t.line != "" {
			lastLine = t.line
		}
		switch e.Kind {
		case KindMessage:
			var m struct {
				Role string `json:"role"`
				Text string `json:"text"`
			}
			if json.Unmarshal([]byte(e.Payload), &m) == nil && m.Role != infer.RoleUser && strings.TrimSpace(m.Text) != "" {
				message = strings.TrimSpace(m.Text)
			}
		case KindEvent:
			if msg := assistantEventText(e.Payload); msg != "" {
				message = msg
			}
		case KindStatus:
			var st struct {
				Status  string `json:"status"`
				Answer  string `json:"answer"`
				Plan    string `json:"plan"`
				Summary string `json:"summary"`
				Error   string `json:"error"`
				Branch  string `json:"branch"`
				URL     string `json:"url"`
			}
			if json.Unmarshal([]byte(e.Payload), &st) == nil {
				if ans := strings.TrimSpace(cmp.Or(st.Answer, st.Plan)); ans != "" {
					message = ans
				}
				if st.Summary != "" {
					summary = strings.TrimSpace(st.Summary)
				}
				if st.Error != "" {
					errText = strings.TrimSpace(st.Error)
				}
				if branch == "" && st.Branch != "" {
					branch = strings.TrimSpace(st.Branch)
				}
				if pr == "" && st.URL != "" {
					pr = strings.TrimSpace(st.URL)
				}
			}
		case KindLog:
			var lg struct {
				Error string `json:"error"`
			}
			if json.Unmarshal([]byte(e.Payload), &lg) == nil && strings.TrimSpace(lg.Error) != "" {
				errText = strings.TrimSpace(lg.Error)
			}
		}
	}

	terminal := isTerminalWaitStatus(x.Status)
	if x.Status == StatusError || x.Status == "failed" {
		errText = cmp.Or(strings.TrimSpace(x.Error), errText, strings.TrimSpace(sto.endedWhy(ctx, org, x.ID)))
	} else {
		errText = ""
	}
	if summary == "" {
		switch {
		case !terminal:
			summary = cmp.Or(strings.TrimSpace(x.ProgressActivity), lastLine, "Session is still "+x.Status+".")
		case x.Status == StatusError || x.Status == "failed":
			if errText != "" {
				summary = "Session failed: " + reason(errText)
			} else {
				summary = "Session failed."
			}
		case x.Status == StatusStopped || x.Status == "canceled":
			summary = "Session stopped."
		case message != "":
			summary = preview(message, 240)
		default:
			summary = "Session finished."
		}
	}

	return &sessionWaitOut{
		ID:        x.ID,
		Status:    x.Status,
		Terminal:  terminal,
		TimedOut:  timedOut,
		Summary:   summary,
		Message:   message,
		Error:     errText,
		Branch:    branch,
		PR:        pr,
		Events:    evCount,
		UpdatedAt: text.Unix(x.UpdatedAt),
	}
}

// assistantEventText extracts assistant text from harness JSONL events
// (e.g. codex/dev item.completed agent_message payloads).
func assistantEventText(payload string) string {
	var ev struct {
		Type string `json:"type"`
		Item struct {
			Type string `json:"type"`
			Role string `json:"role"`
			Text string `json:"text"`
		} `json:"item"`
		Text string `json:"text"`
	}
	if json.Unmarshal([]byte(payload), &ev) != nil {
		return ""
	}
	if ev.Type == "item.completed" && (ev.Item.Type == "agent_message" || ev.Item.Type == "message" || ev.Item.Role == "assistant") {
		return strings.TrimSpace(ev.Item.Text)
	}
	if ev.Type == "assistant" || ev.Type == "agent_message" {
		return strings.TrimSpace(ev.Text)
	}
	return ""
}

// ---- flexible JSON unmarshalers for session parameters ----
//
// Models calling MCP tools routinely pass `sessionId`, `session_id`, or `session`
// (matching create_agent_coding's `{"sessionId": "..."}` response and coding ops'
// `session` field) instead of `id`, and alternate between numeric and string forms
// for `after` / `limit` / `timeoutSeconds`. Accepting those aliases on JSON decode
// keeps MCP ergonomic while REST path parameters still override on bindURL.

var sessionIDKeys = []string{"id", "sessionId", "session_id", "session"}

func pickJSONString(raw map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		v, ok := raw[k]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(v, &s) == nil && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func parseFlexInt64(v json.RawMessage) (int64, bool, error) {
	v = bytes.TrimSpace(v)
	if len(v) == 0 || bytes.Equal(v, []byte("null")) {
		return 0, false, nil
	}
	var n int64
	if err := json.Unmarshal(v, &n); err == nil {
		return n, true, nil
	}
	var s string
	if err := json.Unmarshal(v, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return 0, false, nil
		}
		parsed, perr := strconv.ParseInt(s, 10, 64)
		if perr != nil {
			return 0, false, fmt.Errorf("expected integer, got %q", s)
		}
		return parsed, true, nil
	}
	return 0, false, fmt.Errorf("expected integer")
}

func parseFlexInt(v json.RawMessage) (int, bool, error) {
	n, ok, err := parseFlexInt64(v)
	if err != nil || !ok {
		return 0, ok, err
	}
	return int(n), true, nil
}

func parseFlexString(v json.RawMessage) (string, bool, error) {
	v = bytes.TrimSpace(v)
	if len(v) == 0 || bytes.Equal(v, []byte("null")) {
		return "", false, nil
	}
	var s string
	if err := json.Unmarshal(v, &s); err == nil {
		return s, true, nil
	}
	var n json.Number
	if err := json.Unmarshal(v, &n); err == nil {
		return n.String(), true, nil
	}
	return "", false, fmt.Errorf("expected string or integer")
}

func (in *eventPage) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if id := pickJSONString(raw, sessionIDKeys...); id != "" {
		in.ID = id
	}
	if v, ok := raw["after"]; ok {
		n, set, err := parseFlexInt64(v)
		if err != nil {
			return fmt.Errorf("after: %w", err)
		}
		if set {
			in.After = n
		}
	}
	if v, ok := raw["limit"]; ok {
		n, set, err := parseFlexInt(v)
		if err != nil {
			return fmt.Errorf("limit: %w", err)
		}
		if set {
			in.Limit = n
		}
	}
	return nil
}

func (in *sessionDetailIn) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if id := pickJSONString(raw, sessionIDKeys...); id != "" {
		in.ID = id
	}
	if v, ok := raw["after"]; ok {
		s, set, err := parseFlexString(v)
		if err != nil {
			return fmt.Errorf("after: %w", err)
		}
		if set {
			in.After = s
		}
	}
	if v, ok := raw["limit"]; ok {
		n, set, err := parseFlexInt(v)
		if err != nil {
			return fmt.Errorf("limit: %w", err)
		}
		if set {
			in.Limit = n
		}
	}
	return nil
}

func (in *sessionRef) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if id := pickJSONString(raw, sessionIDKeys...); id != "" {
		in.ID = id
	}
	return nil
}

func (in *waitSessionIn) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if id := pickJSONString(raw, sessionIDKeys...); id != "" {
		in.ID = id
	}
	for _, k := range []string{"timeoutSeconds", "timeout_seconds", "timeout"} {
		if v, ok := raw[k]; ok {
			n, set, err := parseFlexInt(v)
			if err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
			if set {
				in.TimeoutSeconds = n
				break
			}
		}
	}
	return nil
}

func (in *controlDrainIn) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if id := pickJSONString(raw, sessionIDKeys...); id != "" {
		in.ID = id
	}
	if v, ok := raw["after"]; ok {
		n, set, err := parseFlexInt64(v)
		if err != nil {
			return fmt.Errorf("after: %w", err)
		}
		if set {
			in.After = n
		}
	}
	return nil
}

func (in *controlIn) UnmarshalJSON(b []byte) error {
	type alias controlIn
	var a alias
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	*in = controlIn(a)
	if strings.TrimSpace(in.ID) == "" {
		var raw map[string]json.RawMessage
		if json.Unmarshal(b, &raw) == nil {
			in.ID = pickJSONString(raw, sessionIDKeys...)
		}
	}
	return nil
}

func (in *eventIn) UnmarshalJSON(b []byte) error {
	type alias eventIn
	var a alias
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	*in = eventIn(a)
	if strings.TrimSpace(in.ID) == "" {
		var raw map[string]json.RawMessage
		if json.Unmarshal(b, &raw) == nil {
			in.ID = pickJSONString(raw, sessionIDKeys...)
		}
	}
	return nil
}
