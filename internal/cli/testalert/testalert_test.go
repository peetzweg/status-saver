package testalert

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ppoloczek/status-saver/internal/alert"
)

// writeConfig writes a minimal config pointing data/session/index dirs into a
// temp dir, with the given webhook URL and format. Session DB does not exist,
// so the synthetic payload carries JID "unpaired" — which is the documented
// behaviour for an unpaired host.
func writeConfig(t *testing.T, webhook, format string) string {
	t.Helper()
	dir := t.TempDir()
	body := "data_dir: " + filepath.Join(dir, "data") + "\n" +
		"session_db: " + filepath.Join(dir, "session.db") + "\n" +
		"index_db: " + filepath.Join(dir, "index.db") + "\n" +
		"alert_webhook: " + webhook + "\n"
	if format != "" {
		body += "alert_webhook_format: " + format + "\n"
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunSyntheticPayloadAnd2xxExit0(t *testing.T) {
	var gotBody []byte
	var gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// Pin the timestamp so we can assert the payload exactly.
	orig := alert.Now
	alert.Now = func() string { return "2026-04-24T12:00:00Z" }
	defer func() { alert.Now = orig }()

	cfg := writeConfig(t, srv.URL, "")
	if code := Run([]string{"--config", cfg}); code != 0 {
		t.Fatalf("exit code = %d, want 0 for 2xx", code)
	}

	if gotCT != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", gotCT)
	}
	var env alert.Envelope
	if err := json.Unmarshal(gotBody, &env); err != nil {
		t.Fatalf("payload not JSON: %v (%s)", err, gotBody)
	}
	if env.Kind != "test" {
		t.Errorf("kind = %q, want test", env.Kind)
	}
	if env.JID != "unpaired" {
		t.Errorf("jid = %q, want unpaired", env.JID)
	}
	if env.At != "2026-04-24T12:00:00Z" {
		t.Errorf("at = %q, want pinned timestamp", env.At)
	}
}

func TestRunNon2xxExitsNonZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfg := writeConfig(t, srv.URL, "")
	if code := Run([]string{"--config", cfg}); code == 0 {
		t.Fatal("expected non-zero exit for a 500 response")
	}
}

func TestRunMissingWebhookExits2(t *testing.T) {
	cfg := writeConfig(t, "", "")
	if code := Run([]string{"--config", cfg}); code != 2 {
		t.Fatalf("exit code = %d, want 2 when alert_webhook unset", code)
	}
}

func TestRunTextFormat(t *testing.T) {
	var gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg := writeConfig(t, srv.URL, "text")
	if code := Run([]string{"--config", cfg}); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if gotCT != "text/plain" {
		t.Errorf("Content-Type = %q, want text/plain", gotCT)
	}
}

func TestRunMissingConfigExits2(t *testing.T) {
	if code := Run([]string{"--config", "/nonexistent/nope.yaml"}); code != 2 {
		t.Fatalf("exit code = %d, want 2 for missing config", code)
	}
}
