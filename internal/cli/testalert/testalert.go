// Package testalert implements the `status-saver test-alert` subcommand — a
// one-shot sanity check that POSTs a synthetic alert to the configured
// alert_webhook and prints the HTTP status code. It exists so operators can
// verify the webhook wiring without having to actually get logged out (which
// is precisely when the alert needs to work).
package testalert

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/rs/zerolog"

	"github.com/ppoloczek/status-saver/internal/alert"
	"github.com/ppoloczek/status-saver/internal/config"
	"github.com/ppoloczek/status-saver/internal/logging"
	"github.com/ppoloczek/status-saver/internal/wa"
)

// Run is the entry point for `status-saver test-alert`. Returns an exit code:
// 0 on a 2xx webhook response, 1 on a non-2xx response or POST error, and 2
// on configuration / setup errors (missing config, no webhook configured).
func Run(args []string) int {
	fs := flag.NewFlagSet("test-alert", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: status-saver test-alert [flags]")
		fmt.Fprintln(fs.Output())
		fmt.Fprintln(fs.Output(), "POST a synthetic alert to the configured alert_webhook and print")
		fmt.Fprintln(fs.Output(), "the HTTP status code. Exits 0 on a 2xx response, non-zero otherwise.")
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
	if cfg.AlertWebhook == "" {
		fmt.Fprintln(os.Stderr, "test-alert: alert_webhook is not set in the config — nothing to test")
		return 2
	}
	format, err := alert.ParseFormat(cfg.AlertWebhookFormat)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config:", err)
		return 2
	}

	log := logging.New(cfg.LogLevel)

	// Best-effort: include the real paired JID if a session exists, so the
	// synthetic payload looks like the alerts the daemon would actually send.
	jid := pairedJID(cfg, log)

	env := alert.Envelope{
		Kind: "test",
		JID:  jid,
		At:   alert.Now(),
	}

	code, err := alert.Send(context.Background(), cfg.AlertWebhook, format, env)
	if err != nil {
		fmt.Fprintln(os.Stderr, "test-alert:", err)
		return 1
	}
	fmt.Printf("test-alert: webhook responded HTTP %d\n", code)
	if !alert.Is2xx(code) {
		return 1
	}
	return 0
}

// pairedJID opens the session store read-only-ish to recover the paired JID.
// Returns "unpaired" if no session exists or the store can't be opened — a
// test alert is still useful without a real JID.
func pairedJID(cfg *config.Config, log zerolog.Logger) string {
	ctx := context.Background()
	c, err := wa.Open(ctx, cfg.SessionDB, log)
	if err != nil {
		return "unpaired"
	}
	defer c.Close()
	if !c.IsPaired() {
		return "unpaired"
	}
	return c.WA.Store.ID.String()
}
