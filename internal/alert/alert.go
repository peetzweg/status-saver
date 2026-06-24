// Package alert holds the shared webhook-alerting helper used by both the
// runtime daemon (on logout / ban / sustained outage) and the one-shot
// `status-saver test-alert` subcommand. Centralising the envelope + POST
// here means there's a single place that decides payload shape and HTTP
// behaviour, so the test-alert command exercises exactly the code path a
// real alert takes.
package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// postTimeout caps a single webhook POST. Short on purpose: an alert is
// best-effort and must never hang daemon shutdown or the test-alert command.
const postTimeout = 5 * time.Second

// Format selects the wire encoding of the alert body.
type Format string

const (
	// FormatJSON encodes the Envelope as a JSON object. This is the default.
	FormatJSON Format = "json"
	// FormatText encodes a human-readable single line, preserving the
	// pre-existing plain-text payload behaviour for legacy receivers.
	FormatText Format = "text"
)

// ParseFormat validates a configured format string. Empty defaults to JSON.
func ParseFormat(s string) (Format, error) {
	switch s {
	case "", string(FormatJSON):
		return FormatJSON, nil
	case string(FormatText):
		return FormatText, nil
	default:
		return "", fmt.Errorf("invalid alert_webhook_format %q (want %q or %q)", s, FormatJSON, FormatText)
	}
}

// Envelope is the shared shape for every alert. Kind identifies the event
// (test / logged_out / temp_ban / connect_failure / keepalive_timeout); the
// optional fields are populated per-kind. Field names are stable: receivers
// (ntfy.sh, Slack inbound, custom) key off them.
type Envelope struct {
	Kind   string `json:"kind"`
	JID    string `json:"jid"`
	At     string `json:"at"`
	Reason string `json:"reason,omitempty"`
	// Duration is a human-readable span (e.g. the temp-ban expiry or how long
	// keepalive has been failing). Omitted when not relevant.
	Duration string `json:"duration,omitempty"`
}

// body renders the envelope in the requested format, returning the bytes and
// the matching Content-Type.
func (e Envelope) body(f Format) ([]byte, string, error) {
	if f == FormatText {
		return []byte(e.text()), "text/plain", nil
	}
	b, err := json.Marshal(e)
	if err != nil {
		return nil, "", fmt.Errorf("marshal alert envelope: %w", err)
	}
	return b, "application/json", nil
}

// text renders a one-line human-readable summary.
func (e Envelope) text() string {
	msg := fmt.Sprintf("status-saver: %s for %s at %s", e.Kind, e.JID, e.At)
	if e.Reason != "" {
		msg += fmt.Sprintf(" (reason: %s)", e.Reason)
	}
	if e.Duration != "" {
		msg += fmt.Sprintf(" (duration: %s)", e.Duration)
	}
	return msg
}

// Send POSTs the envelope to webhook in the given format and returns the HTTP
// status code. A nil error with a non-2xx status is possible — callers that
// care (test-alert) must check the code; fire-and-forget callers can ignore
// it. webhook must be non-empty; callers gate on configuration themselves.
func Send(ctx context.Context, webhook string, f Format, env Envelope) (int, error) {
	payload, contentType, err := env.body(f)
	if err != nil {
		return 0, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, postTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, webhook, bytes.NewReader(payload))
	if err != nil {
		return 0, fmt.Errorf("build alert request: %w", err)
	}
	req.Header.Set("Content-Type", contentType)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("post alert webhook: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, nil
}

// Is2xx reports whether code is a 2xx success.
func Is2xx(code int) bool {
	return code >= 200 && code < 300
}

// Now is the RFC3339 timestamp helper used to stamp envelopes. A package-level
// var so tests can pin it.
var Now = func() string { return time.Now().Format(time.RFC3339) }
