package alert

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseFormat(t *testing.T) {
	cases := map[string]struct {
		want    Format
		wantErr bool
	}{
		"":     {FormatJSON, false},
		"json": {FormatJSON, false},
		"text": {FormatText, false},
		"xml":  {"", true},
	}
	for in, want := range cases {
		got, err := ParseFormat(in)
		if want.wantErr {
			if err == nil {
				t.Errorf("ParseFormat(%q) expected error, got nil", in)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseFormat(%q) unexpected error: %v", in, err)
		}
		if got != want.want {
			t.Errorf("ParseFormat(%q) = %q, want %q", in, got, want.want)
		}
	}
}

func TestIs2xx(t *testing.T) {
	for code, want := range map[int]bool{199: false, 200: true, 204: true, 299: true, 300: false, 500: false} {
		if Is2xx(code) != want {
			t.Errorf("Is2xx(%d) = %v, want %v", code, Is2xx(code), want)
		}
	}
}

func TestSendJSONPayloadShape(t *testing.T) {
	var (
		gotCT   string
		gotBody []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	env := Envelope{Kind: "temp_ban", JID: "123@s.whatsapp.net", At: "2026-04-24T10:00:00Z", Reason: "too many", Duration: "24h0m0s"}
	code, err := Send(context.Background(), srv.URL, FormatJSON, env)
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusOK {
		t.Errorf("code = %d, want 200", code)
	}
	if gotCT != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", gotCT)
	}
	var decoded Envelope
	if err := json.Unmarshal(gotBody, &decoded); err != nil {
		t.Fatalf("body not valid JSON: %v (%s)", err, gotBody)
	}
	if decoded != env {
		t.Errorf("decoded = %+v, want %+v", decoded, env)
	}
}

func TestSendJSONOmitsEmptyOptionalFields(t *testing.T) {
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	env := Envelope{Kind: "test", JID: "unpaired", At: "2026-04-24T10:00:00Z"}
	if _, err := Send(context.Background(), srv.URL, FormatJSON, env); err != nil {
		t.Fatal(err)
	}
	s := string(gotBody)
	if strings.Contains(s, "reason") || strings.Contains(s, "duration") {
		t.Errorf("empty optional fields should be omitted, got %s", s)
	}
}

func TestSendTextPayload(t *testing.T) {
	var (
		gotCT   string
		gotBody []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	env := Envelope{Kind: "logged_out", JID: "123@s.whatsapp.net", At: "2026-04-24T10:00:00Z", Reason: "removed"}
	if _, err := Send(context.Background(), srv.URL, FormatText, env); err != nil {
		t.Fatal(err)
	}
	if gotCT != "text/plain" {
		t.Errorf("Content-Type = %q, want text/plain", gotCT)
	}
	s := string(gotBody)
	for _, want := range []string{"logged_out", "123@s.whatsapp.net", "removed"} {
		if !strings.Contains(s, want) {
			t.Errorf("text body %q missing %q", s, want)
		}
	}
}

func TestSendReturnsNon2xxWithoutError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	code, err := Send(context.Background(), srv.URL, FormatJSON, Envelope{Kind: "test"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if code != http.StatusInternalServerError {
		t.Errorf("code = %d, want 500", code)
	}
	if Is2xx(code) {
		t.Error("Is2xx(500) should be false")
	}
}

func TestSendConnectionErrorReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // close immediately so the POST fails to connect

	if _, err := Send(context.Background(), url, FormatJSON, Envelope{Kind: "test"}); err == nil {
		t.Error("expected error posting to closed server, got nil")
	}
}
