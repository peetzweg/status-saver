// Package daemon implements the `status-saver run` subcommand — the
// long-running archiver daemon.
package daemon

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	"github.com/ppoloczek/status-saver/internal/alert"
	"github.com/ppoloczek/status-saver/internal/config"
	"github.com/ppoloczek/status-saver/internal/logging"
	"github.com/ppoloczek/status-saver/internal/metrics"
	"github.com/ppoloczek/status-saver/internal/storage"
	"github.com/ppoloczek/status-saver/internal/wa"
)

// recentStatusRequestCount is how many status posts we ask the phone to
// replay on daemon startup. 50 is the value recommended in whatsmeow's
// BuildHistorySyncRequest doc comment.
const recentStatusRequestCount = 50

// shutdownDrainTimeout caps how long we wait for in-flight status-archival
// handlers to finish after receiving a termination signal. Big enough that
// a typical image/video download can complete; short enough that a stuck
// handler doesn't block systemd's stop timeout.
const shutdownDrainTimeout = 30 * time.Second

// Run is the entry point for `status-saver run`. Returns an exit code.
// A permanent WhatsApp logout returns 1 (systemd uses RestartPreventExitStatus=1
// to avoid restart loops); configuration / startup failures return 2.
func Run(args []string) int {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: status-saver run [flags]")
		fmt.Fprintln(fs.Output())
		fmt.Fprintln(fs.Output(), "Long-running archiver daemon. Listens for status@broadcast")
		fmt.Fprintln(fs.Output(), "messages and writes them to disk.")
		fmt.Fprintln(fs.Output())
		fs.PrintDefaults()
	}
	configPath := fs.String("config", "/etc/status-saver/config.yaml", "path to YAML config")
	_ = fs.Parse(args)

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 2
	}
	if err := cfg.EnsureDirs(); err != nil {
		fmt.Fprintln(os.Stderr, "ensure dirs:", err)
		return 2
	}
	log := logging.New(cfg.LogLevel)

	// Config already validated the format string; this can't fail here.
	alertFormat, _ := alert.ParseFormat(cfg.AlertWebhookFormat)

	rootCtx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	idx, err := storage.OpenIndex(cfg.IndexDB)
	if err != nil {
		log.Error().Err(err).Msg("open index db")
		return 2
	}
	defer func() { _ = idx.Close() }()

	c, err := wa.Open(rootCtx, cfg.SessionDB, log)
	if err != nil {
		log.Error().Err(err).Msg("open whatsmeow client")
		return 2
	}
	defer c.Close()

	if !c.IsPaired() {
		log.Error().Msg("no paired session found — run `status-saver pair` first")
		return 2
	}

	rec := metrics.New()
	statusHandler := wa.NewStatusHandler(c.WA, cfg.DataDir, idx, log, rec)
	historyHandler := wa.NewHistorySyncHandler(c.WA, statusHandler, log)

	// Optional HTTP server for /health + /metrics. Disabled when
	// metrics_addr is empty.
	metricsSrv := startMetricsServer(cfg.MetricsAddr, rec, c.WA.IsConnected, log)
	if metricsSrv != nil {
		defer func() {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutCancel()
			_ = metricsSrv.Shutdown(shutCtx)
		}()
	}

	// Runtime alerting: temp ban, logged-out connect failure, and sustained
	// keepalive timeout fire from inside the whatsmeow event dispatch. These
	// are best-effort fire-and-forget POSTs that must never block dispatch,
	// so each runs in its own goroutine. LoggedOut keeps its own post-exit
	// path below (it's tied to the daemon's exit code).
	if cfg.AlertWebhook != "" {
		c.SetAlertSink(func(env alert.Envelope) {
			go func() {
				code, err := alert.Send(context.Background(), cfg.AlertWebhook, alertFormat, env)
				if err != nil {
					log.Warn().Err(err).Str("kind", env.Kind).Msg("runtime alert webhook failed")
					return
				}
				log.Info().Str("kind", env.Kind).Int("status", code).Msg("runtime alert sent")
			}()
		})
	}

	// Track in-flight handler invocations so shutdown can wait for them to
	// finish (graceful drain) instead of yanking the rug mid-download.
	var handlerWg sync.WaitGroup
	c.SetMessageHandler(func(evt interface{}) {
		handlerWg.Add(1)
		defer handlerWg.Done()
		statusHandler.Handle(rootCtx, evt)
		historyHandler.Handle(rootCtx, evt)
	})

	if err := c.WA.Connect(); err != nil {
		log.Error().Err(err).Msg("connect to whatsapp")
		return 2
	}
	log.Info().Str("jid", c.WA.Store.ID.String()).Msg("daemon started — awaiting status broadcasts")

	// Fire a best-effort status-backfill request at the phone 5s after connect.
	// Reliability is poor: it only works when the phone is online AND decides
	// to respond, which defeats headless server deployment. Kept because when
	// it does fire, it's free. See whatsmeow/discussions/1033 for the wider
	// context on why no reliable server-driven backfill exists yet.
	go func() {
		select {
		case <-time.After(5 * time.Second):
		case <-rootCtx.Done():
			return
		}
		if err := c.RequestRecentStatuses(rootCtx, recentStatusRequestCount); err != nil {
			log.Warn().Err(err).Msg("best-effort status backfill request failed — continuing with live capture only")
		}
	}()

	loggedOut := false
	select {
	case <-rootCtx.Done():
		log.Info().Msg("shutdown signal received — disconnecting and draining handlers")
	case <-c.LoggedOut:
		log.Error().Msg("whatsapp session invalidated — exiting")
		loggedOut = true
	}

	// Disconnect first to stop new events arriving, then wait for any handler
	// currently mid-archive to finish. Atomic file writes mean a cut-off
	// handler still leaves the filesystem consistent, but we'd rather not
	// lose a post we've already downloaded.
	c.WA.Disconnect()
	drainHandlers(&handlerWg, log)

	if loggedOut {
		postLogoutAlert(cfg.AlertWebhook, alertFormat, c.WA.Store.ID.String(), log)
		return 1
	}
	return 0
}

// drainHandlers blocks until every tracked handler goroutine finishes, or
// shutdownDrainTimeout elapses — whichever comes first.
func drainHandlers(wg *sync.WaitGroup, log zerolog.Logger) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		log.Info().Msg("handlers drained cleanly")
	case <-time.After(shutdownDrainTimeout):
		log.Warn().
			Dur("timeout", shutdownDrainTimeout).
			Msg("handler drain timeout — a download was likely interrupted mid-flight (atomic writes keep disk consistent)")
	}
}

// startMetricsServer launches a background HTTP listener exposing the
// recorder's /health and /metrics endpoints. Returns the server so the
// caller can Shutdown it gracefully, or nil when addr is empty.
func startMetricsServer(addr string, rec *metrics.Recorder, connected func() bool, log zerolog.Logger) *http.Server {
	if addr == "" {
		return nil
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           rec.Handler(connected),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		log.Info().Str("addr", addr).Msg("metrics server listening")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Warn().Err(err).Msg("metrics server")
		}
	}()
	return srv
}

// postLogoutAlert fires a best-effort POST to the configured webhook when the
// session is logged out. Silent if webhook is empty. Uses the shared alert
// helper so the payload format (json/text) matches every other alert.
func postLogoutAlert(webhook string, format alert.Format, jid string, log zerolog.Logger) {
	if webhook == "" {
		return
	}
	env := alert.Envelope{
		Kind:   "logged_out",
		JID:    jid,
		At:     time.Now().Format(time.RFC3339),
		Reason: "whatsapp session invalidated",
	}
	code, err := alert.Send(context.Background(), webhook, format, env)
	if err != nil {
		log.Warn().Err(err).Msg("post logout alert webhook")
		return
	}
	log.Info().Int("status", code).Msg("logout alert sent")
}
