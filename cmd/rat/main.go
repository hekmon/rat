package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hekmon/rat/cmd/ratd/tools"
	"github.com/hekmon/rat/connect"
	"github.com/hekmon/rat/internal/flags"
	"github.com/hekmon/rat/internal/version"
	"github.com/hekmon/rat/mtls"

	"github.com/urfave/cli/v3"
)

// transfersFlag is the flag offering the file transfers, rat's own: they copy files between the
// machine of the harness and one machine, so they are not offered with a file naming several
// servers, where a transfer would have to name the server it copies to.
const transfersFlag = "transfers-dir"

func main() {
	if err := command(os.Stdin, os.Stdout, os.Stderr).Run(context.Background(), os.Args); err != nil {
		fmt.Fprintln(os.Stderr, "rat:", err)
		os.Exit(1)
	}
}

// command returns the command line of rat, relaying stdin to ratd and its answers to stdout, and
// logging to logs. A new one at each call: a command keeps the state of its last run.
func command(stdin io.Reader, stdout, logs io.Writer) *cli.Command {
	return &cli.Command{
		Name:    "rat",
		Usage:   "relay a harness's stdio MCP messages to one ratd, or to the ratd of several servers, over mutual TLS",
		Version: version.String(),
		Flags: append(flags.Flags(), &cli.StringFlag{
			Name:     transfersFlag,
			OnlyOnce: true,
			Usage: "the directory to copy files from and to, offering upload_file and download_file " +
				"(not offered without it)",
		}, &cli.StringFlag{
			Name:     "log-level",
			OnlyOnce: true,
			Usage:    "the minimum level of the logs: debug, info, warn or error",
			Value:    "info",
		}),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			var level slog.Level
			if err := level.UnmarshalText([]byte(cmd.String("log-level"))); err != nil {
				return fmt.Errorf("invalid log level: %w", err)
			}
			// which flags were given chooses the mode, the file naming servers or the two naming one:
			// no target is the file mode, whatever the path, which an empty --servers also names (the
			// reader of the file refuses it, as it refuses any path no file is at)
			target, file, err := flags.Given(cmd)
			if err != nil {
				return err
			}
			if target == nil && cmd.IsSet(transfersFlag) {
				return fmt.Errorf("%w: --%s copies files to and from one machine, not with --%s", flags.ErrCombination,
					transfersFlag, flags.ServersFlag)
			}
			logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: level}))
			ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
			defer stop()
			if target == nil {
				return runServers(ctx, logger, file, stdin, stdout)
			}
			return run(ctx, logger, *target, cmd.String(transfersFlag), stdin, stdout)
		},
	}
}

// run relays the messages of stdin to the ratd of target, writing its answers to stdout, until
// stdin ends or ctx is done, offering the file transfers between transfersDir and ratd unless it
// is empty. It loads and checks the client directory and the transfers directory first, failing
// while the harness still shows it: ratd itself is only reached by the first message, so that a
// ratd briefly down does not fail the startup of the harness. Once stopping, it cuts the transfers
// under way, waiting for them to remove their temporary files.
func run(ctx context.Context, logger *slog.Logger, target flags.Target, transfersDir string, stdin io.Reader,
	stdout io.Writer) error {
	// reloaded when renewed: a rat may run for weeks, past the expiry of the certificate it started with
	watcher, err := mtls.Watch(target.Bundle)
	if err != nil {
		return fmt.Errorf("bundle: %w", err)
	}
	side := watcher.Side()
	if side.Role != mtls.Client {
		return fmt.Errorf("bundle: %w: %s is the directory of the server, not of a client", mtls.ErrRole, target.Bundle)
	}
	// the warnings end with run, not with the process: tests run it many times
	warnings, stopWarnings := context.WithCancel(ctx)
	defer stopWarnings()
	warnExpiry(warnings, logger, watcher)
	watcher.OnCRL(logCRL(logger))
	watcher.OnWatch(logWatch(logger))
	client, err := connect.HTTPClient(watcher)
	if err != nil {
		return err
	}
	schemas, err := tools.Schemas()
	if err != nil {
		return err
	}
	crl := side.CRLURL()
	if crl == "" {
		crl = "none"
	}
	// told when starting, and with each request failing at it: a proxy refusing ratd only says why
	proxy, err := connect.Proxy(target.Server)
	if err != nil {
		return fmt.Errorf("invalid proxy in the environment: %w", err)
	}
	proxyText := "none"
	if proxy != nil {
		// its password, if any, never told
		proxyText = proxy.Redacted()
	}
	r := newRelay(logger, client, target, schemas, stdout)
	r.proxy = proxy
	transfersText := "none"
	if transfersDir != "" {
		r.transfers, err = newTransfers(logger, client, target.Server, transfersDir, func(err error) string {
			return r.failureText(context.Background(), err, 0)
		})
		if err != nil {
			return fmt.Errorf("transfers directory: %w", err)
		}
		defer r.transfers.close()
		transfersText = r.transfers.dir
	}
	logger.Info("relaying", "version", version.String(), "server", target.Server, "tenant", side.Tenant, "session", side.Name,
		"bundle_expiry", side.NotAfter(), "crl", crl, "proxy", proxyText, "transfers", transfersText)
	reason := r.run(ctx, stdin)
	logger.Info("stopped", "reason", reason)
	return nil
}

// expiryCheckInterval is how often rat tells again that its certificate expires soon, as ratd does
// of its own. A variable for tests.
var expiryCheckInterval = 24 * time.Hour

// warnExpiry warns if the certificate in use of source expires soon (mtls.Side.ExpiresSoon): now,
// before rat relays, then every expiryCheckInterval until ctx is done. A rat runs for weeks, and
// warned only when starting, it would tell nothing of a certificate going unrenewed until every
// request fails. The certificate in use: a renewal ends the warnings.
func warnExpiry(ctx context.Context, logger *slog.Logger, source mtls.Source) {
	warn := func() {
		if side, now := source.Side(), time.Now(); side.ExpiresSoon(now) {
			logger.Warn(side.ExpiryWarning(now), "expiry", side.NotAfter(), "days_left", int(side.NotAfter().Sub(now).Hours()/24))
		}
	}
	warn()
	go func() {
		ticker := time.NewTicker(expiryCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				warn()
			}
		}
	}()
}

// logCRL returns the events logging what happens to the CRL of the CA, fetched at the first
// request and refreshed as rat relays: a CRL newer than the one held, and a fetch failing or
// refused, a warning, with the CRL kept.
func logCRL(logger *slog.Logger) mtls.CRLEvents {
	return mtls.CRLEvents{
		Fetched: func(crl *mtls.CRL) {
			logger.Info("CRL fetched", "address", crl.Address, "revoked", crl.Len(), "this_update", crl.ThisUpdate,
				"next_update", crl.NextUpdate)
		},
		Failed: func(err error, held *mtls.CRL) {
			if held == nil {
				logger.Warn("CRL fetch failed, no valid CRL held: requests are refused", "error", err)
				return
			}
			logger.Warn("CRL fetch failed, the CRL held kept", "error", err, "stale_at", held.NextUpdate)
		},
	}
}

// logWatch returns the events logging what happens to the files of the client directory: a
// renewal, a warning when it changes the key, and files refused, the side in use kept (a new CA
// takes a restart of the harness).
func logWatch(logger *slog.Logger) mtls.WatchEvents {
	return mtls.WatchEvents{
		Reloaded: func(side *mtls.Side, newKey bool) {
			attrs := []any{"serial", side.Certificate.Leaf.SerialNumber, "expiry", side.NotAfter()}
			if newKey {
				logger.Warn("client certificate renewed with a new key", attrs...)
				return
			}
			logger.Info("client certificate renewed", attrs...)
		},
		Refused: func(err error) {
			if err == nil {
				logger.Info("bundle files restored: the side in use is theirs again")
				return
			}
			logger.Warn("bundle files changed and refused, the side in use kept", "error", err)
		},
	}
}
