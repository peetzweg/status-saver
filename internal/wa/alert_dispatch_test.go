package wa

import (
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow/types/events"

	"github.com/ppoloczek/status-saver/internal/alert"
)

// newTestClient builds a Client wired for dispatch tests: a captured alert
// sink, an injectable clock, and a tight keepalive threshold. WA is left nil,
// so emitted envelopes carry JID "unpaired" — fine for asserting the mapping.
func newTestClient(threshold time.Duration, now func() time.Time) (*Client, *[]alert.Envelope) {
	var got []alert.Envelope
	c := &Client{
		Log:         zerolog.Nop(),
		LoggedOut:   make(chan struct{}),
		kaThreshold: threshold,
		now:         now,
	}
	c.SetAlertSink(func(env alert.Envelope) { got = append(got, env) })
	return c, &got
}

func TestDispatchTemporaryBan(t *testing.T) {
	c, got := newTestClient(DefaultKeepAliveAlertThreshold, func() time.Time { return time.Unix(0, 0) })
	c.dispatch(&events.TemporaryBan{
		Code:   events.TempBanSentToTooManyPeople,
		Expire: 24 * time.Hour,
	})
	if len(*got) != 1 {
		t.Fatalf("expected 1 alert, got %d", len(*got))
	}
	env := (*got)[0]
	if env.Kind != "temp_ban" {
		t.Errorf("Kind = %q, want temp_ban", env.Kind)
	}
	if env.Reason == "" {
		t.Error("Reason should carry the ban code description")
	}
	if env.Duration != "24h0m0s" {
		t.Errorf("Duration = %q, want 24h0m0s", env.Duration)
	}
}

func TestDispatchConnectFailureLoggedOutFires(t *testing.T) {
	c, got := newTestClient(DefaultKeepAliveAlertThreshold, func() time.Time { return time.Unix(0, 0) })
	c.dispatch(&events.ConnectFailure{Reason: events.ConnectFailureLoggedOut})
	if len(*got) != 1 {
		t.Fatalf("expected 1 alert for logged-out connect failure, got %d", len(*got))
	}
	if (*got)[0].Kind != "connect_failure" {
		t.Errorf("Kind = %q, want connect_failure", (*got)[0].Kind)
	}
}

func TestDispatchConnectFailureNotLoggedOutDoesNotFire(t *testing.T) {
	c, got := newTestClient(DefaultKeepAliveAlertThreshold, func() time.Time { return time.Unix(0, 0) })
	c.dispatch(&events.ConnectFailure{Reason: events.ConnectFailureServiceUnavailable})
	if len(*got) != 0 {
		t.Fatalf("non-logged-out connect failure must not alert, got %d", len(*got))
	}
}

func TestKeepAliveTimeoutSustainedThreshold(t *testing.T) {
	cur := time.Unix(0, 0)
	clock := func() time.Time { return cur }
	c, got := newTestClient(10*time.Minute, clock)

	// First timeout: starts the clock, no alert.
	c.dispatch(&events.KeepAliveTimeout{ErrorCount: 1})
	if len(*got) != 0 {
		t.Fatalf("first keepalive timeout must not alert, got %d", len(*got))
	}

	// Still within threshold: no alert.
	cur = cur.Add(5 * time.Minute)
	c.dispatch(&events.KeepAliveTimeout{ErrorCount: 2})
	if len(*got) != 0 {
		t.Fatalf("timeout within threshold must not alert, got %d", len(*got))
	}

	// Past threshold: fires exactly once.
	cur = cur.Add(6 * time.Minute) // 11m total
	c.dispatch(&events.KeepAliveTimeout{ErrorCount: 3})
	if len(*got) != 1 {
		t.Fatalf("sustained timeout should fire once, got %d", len(*got))
	}
	if (*got)[0].Kind != "keepalive_timeout" {
		t.Errorf("Kind = %q, want keepalive_timeout", (*got)[0].Kind)
	}

	// Further timeouts before recovery: still one (no re-fire).
	cur = cur.Add(20 * time.Minute)
	c.dispatch(&events.KeepAliveTimeout{ErrorCount: 4})
	if len(*got) != 1 {
		t.Fatalf("must not re-fire before recovery, got %d", len(*got))
	}
}

func TestKeepAliveRestoredResetsTracker(t *testing.T) {
	cur := time.Unix(0, 0)
	clock := func() time.Time { return cur }
	c, got := newTestClient(10*time.Minute, clock)

	c.dispatch(&events.KeepAliveTimeout{ErrorCount: 1})
	cur = cur.Add(11 * time.Minute)
	c.dispatch(&events.KeepAliveTimeout{ErrorCount: 2}) // fires
	if len(*got) != 1 {
		t.Fatalf("expected 1 alert before recovery, got %d", len(*got))
	}

	// Recovery resets the tracker.
	c.dispatch(&events.KeepAliveRestored{})

	// A new sustained outage should be able to alert again.
	c.dispatch(&events.KeepAliveTimeout{ErrorCount: 1})
	cur = cur.Add(11 * time.Minute)
	c.dispatch(&events.KeepAliveTimeout{ErrorCount: 2})
	if len(*got) != 2 {
		t.Fatalf("expected a second alert after recovery+new outage, got %d", len(*got))
	}
}

func TestNoSinkNoPanic(t *testing.T) {
	c := &Client{
		Log:         zerolog.Nop(),
		LoggedOut:   make(chan struct{}),
		kaThreshold: time.Minute,
		now:         time.Now,
	}
	// No sink set; dispatch must not panic.
	c.dispatch(&events.TemporaryBan{Code: events.TempBanSentToTooManyPeople, Expire: time.Hour})
}

func TestSetKeepAliveAlertThreshold(t *testing.T) {
	cur := time.Unix(0, 0)
	c, got := newTestClient(DefaultKeepAliveAlertThreshold, func() time.Time { return cur })
	c.SetKeepAliveAlertThreshold(time.Minute)

	c.dispatch(&events.KeepAliveTimeout{ErrorCount: 1})
	cur = cur.Add(2 * time.Minute)
	c.dispatch(&events.KeepAliveTimeout{ErrorCount: 2})
	if len(*got) != 1 {
		t.Fatalf("expected alert after overridden 1m threshold, got %d", len(*got))
	}
}
