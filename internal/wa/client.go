package wa

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types/events"

	_ "github.com/mattn/go-sqlite3"

	"github.com/ppoloczek/status-saver/internal/alert"
)

// DefaultKeepAliveAlertThreshold is how long keepalive pings must be
// continuously failing before we treat it as a real outage worth alerting on
// (rather than a transient hiccup that resolves on the next ping). The first
// KeepAliveTimeout starts the clock; the alert fires once the gap since that
// first failure exceeds this threshold, and the clock resets on
// KeepAliveRestored.
const DefaultKeepAliveAlertThreshold = 10 * time.Minute

// Client wraps a whatsmeow.Client together with its session container and a
// LoggedOut channel that is closed when the server forcibly ends the session
// (user removed the device from their phone, ban, etc.). Callers treat a
// closed LoggedOut channel as a signal to exit and re-pair.
type Client struct {
	WA        *whatsmeow.Client
	Container *sqlstore.Container
	Log       zerolog.Logger

	LoggedOut chan struct{}
	once      sync.Once

	extraMu sync.RWMutex
	extra   func(evt interface{})

	// alertSink receives runtime alert envelopes (temp ban, logged-out connect
	// failure, sustained keepalive timeout). Set by the daemon; nil disables
	// runtime alerting. Guarded by alertMu.
	alertMu   sync.RWMutex
	alertSink func(alert.Envelope)

	// kaThreshold is how long keepalive must be sustained-failing before we
	// alert; overridable for tests via SetKeepAliveAlertThreshold.
	kaThreshold time.Duration
	// keepalive timeout tracking. kaFirstSeen is the time of the first
	// unresolved KeepAliveTimeout; kaFired guards one-shot alerting until
	// recovery. Guarded by kaMu. now is injectable for tests.
	kaMu        sync.Mutex
	kaFirstSeen time.Time
	kaFired     bool
	now         func() time.Time
}

// Open prepares the session store and creates (but does not connect) the
// whatsmeow client. If the store has no paired device, the returned client's
// WA.Store.ID is nil — the pairing binary detects this and runs QR flow.
func Open(ctx context.Context, sessionDB string, log zerolog.Logger) (*Client, error) {
	dbLog := NewWaLog(log, "wa-db")
	dsn := "file:" + sessionDB + "?_foreign_keys=on&_journal=WAL&_busy_timeout=5000"
	container, err := sqlstore.New(ctx, "sqlite3", dsn, dbLog)
	if err != nil {
		return nil, fmt.Errorf("open sqlstore %s: %w", sessionDB, err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		return nil, fmt.Errorf("get first device: %w", err)
	}
	waClient := whatsmeow.NewClient(device, NewWaLog(log, "wa"))

	c := &Client{
		WA:          waClient,
		Container:   container,
		Log:         log,
		LoggedOut:   make(chan struct{}),
		kaThreshold: DefaultKeepAliveAlertThreshold,
		now:         time.Now,
	}
	waClient.AddEventHandler(c.dispatch)
	return c, nil
}

// IsPaired reports whether the device store already contains a session.
func (c *Client) IsPaired() bool {
	return c.WA.Store.ID != nil
}

// Close disconnects the client and closes the underlying session container.
func (c *Client) Close() {
	if c.WA != nil && c.WA.IsConnected() {
		c.WA.Disconnect()
	}
	if c.Container != nil {
		_ = c.Container.Close()
	}
}

// SetMessageHandler registers a function that receives every raw event from
// whatsmeow (after we've processed connection lifecycle events in dispatch).
// Intended to be called once on startup by the daemon. Safe to call
// concurrently with dispatch thanks to the RWMutex, though in practice it's
// only called before Connect().
func (c *Client) SetMessageHandler(h func(evt interface{})) {
	c.extraMu.Lock()
	defer c.extraMu.Unlock()
	c.extra = h
}

// SetAlertSink registers the callback that receives runtime alert envelopes.
// Called once on startup by the daemon; nil disables runtime alerting.
func (c *Client) SetAlertSink(sink func(alert.Envelope)) {
	c.alertMu.Lock()
	defer c.alertMu.Unlock()
	c.alertSink = sink
}

// SetKeepAliveAlertThreshold overrides the sustained-keepalive-timeout
// threshold. Intended for tests; production uses DefaultKeepAliveAlertThreshold.
func (c *Client) SetKeepAliveAlertThreshold(d time.Duration) {
	c.kaMu.Lock()
	defer c.kaMu.Unlock()
	c.kaThreshold = d
}

// emitAlert delivers an envelope to the registered sink, stamping it with the
// paired JID and current time. No-op when no sink is set.
func (c *Client) emitAlert(kind, reason, duration string) {
	c.alertMu.RLock()
	sink := c.alertSink
	c.alertMu.RUnlock()
	if sink == nil {
		return
	}
	jid := "unpaired"
	if c.WA != nil && c.WA.Store != nil && c.WA.Store.ID != nil {
		jid = c.WA.Store.ID.String()
	}
	sink(alert.Envelope{
		Kind:     kind,
		JID:      jid,
		At:       c.now().Format(time.RFC3339),
		Reason:   reason,
		Duration: duration,
	})
}

// onKeepAliveTimeout implements the sustained-outage threshold. It records the
// first unresolved timeout and fires a single alert once the gap exceeds the
// threshold; subsequent timeouts before recovery don't re-fire. Returns
// (fire, threshold): fire is true when an alert should be emitted, and
// threshold is the configured window (returned so the caller can log it
// without re-locking).
func (c *Client) onKeepAliveTimeout() (bool, time.Duration) {
	c.kaMu.Lock()
	defer c.kaMu.Unlock()
	now := c.now()
	if c.kaFirstSeen.IsZero() {
		c.kaFirstSeen = now
		return false, c.kaThreshold
	}
	if c.kaFired {
		return false, c.kaThreshold
	}
	if now.Sub(c.kaFirstSeen) > c.kaThreshold {
		c.kaFired = true
		return true, c.kaThreshold
	}
	return false, c.kaThreshold
}

// onKeepAliveRestored resets the sustained-timeout tracker so a future outage
// can alert again.
func (c *Client) onKeepAliveRestored() {
	c.kaMu.Lock()
	defer c.kaMu.Unlock()
	c.kaFirstSeen = time.Time{}
	c.kaFired = false
}

func (c *Client) dispatch(evt interface{}) {
	switch v := evt.(type) {
	case *events.Connected:
		c.Log.Info().Msg("whatsapp connected")
	case *events.Disconnected:
		c.Log.Warn().Msg("whatsapp disconnected (will auto-reconnect)")
	case *events.LoggedOut:
		c.Log.Error().Str("reason", v.Reason.String()).Msg("whatsapp logged out — session invalid")
		c.once.Do(func() { close(c.LoggedOut) })
	case *events.KeepAliveTimeout:
		c.Log.Warn().Int("error_count", v.ErrorCount).Msg("keepalive timeout")
		if fire, threshold := c.onKeepAliveTimeout(); fire {
			c.Log.Error().Dur("threshold", threshold).Msg("keepalive timeout sustained past threshold — alerting")
			c.emitAlert("keepalive_timeout", "keepalive pings failing", threshold.String())
		}
	case *events.KeepAliveRestored:
		c.Log.Info().Msg("keepalive restored")
		c.onKeepAliveRestored()
	case *events.TemporaryBan:
		c.Log.Error().Str("ban", v.String()).Msg("temporary ban from server")
		c.emitAlert("temp_ban", v.Code.String(), v.Expire.String())
	case *events.ConnectFailure:
		c.Log.Error().Str("reason", v.Reason.String()).Str("message", v.Message).Msg("connect failure")
		if v.Reason.IsLoggedOut() {
			c.emitAlert("connect_failure", v.Reason.String(), "")
		}
	case *events.OfflineSyncPreview:
		c.Log.Info().
			Int("total", v.Total).
			Int("messages", v.Messages).
			Int("notifications", v.Notifications).
			Int("receipts", v.Receipts).
			Msg("server will replay events missed during downtime")
	case *events.OfflineSyncCompleted:
		c.Log.Info().Int("count", v.Count).Msg("offline sync finished")
	}
	c.extraMu.RLock()
	h := c.extra
	c.extraMu.RUnlock()
	if h != nil {
		h(evt)
	}
}
