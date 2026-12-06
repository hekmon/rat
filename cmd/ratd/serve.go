package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hekmon/rat/cmd/ratd/tools"
	"github.com/hekmon/rat/connect"
	"github.com/hekmon/rat/internal/version"
	"github.com/hekmon/rat/mtls"
	"github.com/hekmon/rat/tmux"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// readHeaderTimeout bounds reading the headers of a request, and the TLS handshake with it
	// (net/http bounds the handshake by the smallest of its timeouts). There is no timeout on the
	// body nor on the response: a 4 MiB request on a slow link must not be cut.
	readHeaderTimeout = 10 * time.Second
	// idleTimeout closes the connections of clients gone quiet.
	idleTimeout = 2 * time.Minute
	// shutdownGrace is how long the calls in flight have to end once ratd stops.
	shutdownGrace = 10 * time.Second
	// handshakeLogInterval is how often a refused TLS handshake is logged at most: a public port
	// gets scanned.
	handshakeLogInterval = 10 * time.Second
)

// instructions are sent to each client when it initializes (or discovers the server, from
// protocol 2026-07-28 on), host being the machine ratd runs on: an agent with a local shell too
// must know where commands run. The second verb tells how to check a command (see checkingText).
const instructionsFormat = `rat gives you persistent terminals on %s: commands run there, not where you run. ` +
	`It is asynchronous by design: sending a command returns at once, without waiting for it to finish. ` +
	`Start long running commands (builds, tests, deployments), carry on with other work, and come back to ` +
	`check them: %s Run several commands in parallel in several windows, each long running command in the ` +
	`foreground of a window of its own (create_window): a single list_windows then tells which still run, and ` +
	`reading a window shows its progress, with no need for a script to check jobs or their logs. A command run ` +
	`in the background (&, nohup) looks finished at once: rat follows the foreground command of a window. Each ` +
	`terminal is a window running bash, found by name: windows persist across your restarts and context ` +
	`compactions, so call list_windows first, and close the windows you are done with (close_window). A window ` +
	`named main exists when you start. write_file and read_file copy a whole file to or from the machine through ` +
	`your context, rather than the terminal: for text you write or need to read. ` + tools.InstructionsCopyHint +
	` For the exact output of a long command, run it as command 2>&1 | tee ` +
	`/tmp/name.log: the screen still shows it, and read_file reads the file whole or a range at a time, rather ` +
	`than reading the window over and over. If the terminals restart after a failure, every window disappears ` +
	`and you find a fresh main.`

// checkingText tells agents how to check a command they sent, from what holds in the terminals: an
// agent must not look for what ratd does not tell.
func checkingText(terminals tmux.TerminalsCheck) string {
	switch {
	case terminals.Statuses:
		return fmt.Sprintf(`wait_window waits until a command finished, %d seconds at most per call, and tells how it `+
			`exited; list_windows shows the foreground command of each window, and how its last command exited once `+
			`bash is back at its prompt; read_window shows the screen.`, tools.MaxWaitSeconds)
	case terminals.Prompts:
		return fmt.Sprintf(`wait_window waits until a command finished, %d seconds at most per call; list_windows `+
			`shows the foreground command of each window (bash means the terminal waits for input, unless it runs a `+
			`bash script or builtin); read_window shows the screen.`, tools.MaxWaitSeconds)
	default:
		return `rat can not tell when a command finishes on this machine (wait_window tells why): list_windows ` +
			`shows the foreground command (bash means the terminal waits for input, unless it runs a bash script or ` +
			`builtin), read_window shows the screen.`
	}
}

// daemon is ratd serving a tenant: what every request needs, fixed at startup. Terminals are not
// held here: tmux is their only source of truth.
type daemon struct {
	logger *slog.Logger
	// sdkLogger is the logger of the MCP SDK (see newDaemon)
	sdkLogger *slog.Logger
	// side is the server directory of the bundle, which names the tenant, as loaded at startup;
	// source gives the side in use, renewed while ratd runs (see mtls.Watcher)
	side   *mtls.Side
	source mtls.Source
	// controller runs the tmux server of the tenant, where each client works in its session
	controller *tmux.Controller
	// host is the name of the machine, told to agents
	host string
	// user is the name of the user ratd runs as, and the terminals with it, told to agents denied a
	// permission
	user string
	// terminals is what holds in the terminals, as checked at startup (see checkTerminals): agents
	// are only told what holds
	terminals tmux.TerminalsCheck
	// instructions are sent to every client
	instructions string
	// readBudget bounds what a read sends back, in bytes: once in the context of a model, it can
	// not be taken back
	readBudget int
	// definitions are the definitions of the tools, by name, built once for the facts of the
	// machine (see tools.Definitions): the schema cache keys their input schemas by pointer
	definitions map[string]*mcp.Tool
	// schemas spares resolving the schemas of the tools again for each request, which builds its
	// own MCP server
	schemas *mcp.SchemaCache
	// stopping is closed once ratd stops (see serve): calls waiting return then, rather than hold
	// the door open. Nil until serving, as in tests calling the tools without HTTP.
	stopping <-chan struct{}
	// inPlace serializes the writes in place into a file (see fileLocks)
	inPlace fileLocks
	// portals are the portals open, which a close finds by their path (see portal)
	portals portals
	// links are the connections serving a transfer, which the stop cuts (see serve)
	links links
	// status is what systemd shows of ratd to a human operator
	status *status
	// notifier tells systemd the state of ratd, when started by it (see takeNotifySocket)
	notifier notifier
}

// newDaemon returns ratd serving the tenant of side, the server directory of its bundle, with the
// terminals of controller, telling agents only what holds in them (terminals, see checkTerminals),
// its reads bounded by readBudget bytes.
func newDaemon(logger *slog.Logger, source mtls.Source, controller *tmux.Controller, terminals tmux.TerminalsCheck,
	readBudget int) (*daemon, error) {
	host, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("failed to read the host name: %w", err)
	}
	definitions, err := tools.Definitions(tools.Facts{BracketedPaste: terminals.BracketedPaste,
		Prompts: terminals.Prompts, Statuses: terminals.Statuses, Pipelines: terminals.Pipelines,
		ReadBudget: sizeText(readBudget), ScreenColumns: tmux.ScreenColumns, ScreenRows: tmux.ScreenRows})
	if err != nil {
		return nil, err
	}
	byName := make(map[string]*mcp.Tool, len(definitions))
	for _, definition := range definitions {
		byName[definition.Name] = definition
	}
	username := strconv.Itoa(os.Getuid())
	if u, err := user.Current(); err == nil {
		username = u.Username
	}
	instructions := fmt.Sprintf(instructionsFormat, host, checkingText(terminals))
	if !terminals.BracketedPaste {
		instructions += " " + tools.PasteWarning
	}
	// The SDK logs every stateless request at info level (a session connecting, then
	// disconnecting): only its warnings and errors are kept, unless ratd logs at debug level.
	sdkLogger := logger
	if !logger.Enabled(context.Background(), slog.LevelDebug) {
		sdkLogger = slog.New(minLevel{Handler: logger.Handler(), min: slog.LevelWarn})
	}
	return &daemon{logger: logger, sdkLogger: sdkLogger, side: source.Side(), source: source, controller: controller,
		host: host, user: username,
		terminals: terminals, instructions: instructions, readBudget: readBudget, definitions: byName,
		schemas: mcp.NewSchemaCache(), status: newStatus(logger)}, nil
}

// minLevel passes on the records of its handler from a minimum level only.
type minLevel struct {
	slog.Handler
	min slog.Level
}

func (h minLevel) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.min && h.Handler.Enabled(ctx, level)
}

func (h minLevel) WithAttrs(attrs []slog.Attr) slog.Handler {
	return minLevel{Handler: h.Handler.WithAttrs(attrs), min: h.min}
}

func (h minLevel) WithGroup(name string) slog.Handler {
	return minLevel{Handler: h.Handler.WithGroup(name), min: h.min}
}

// serve serves the MCP endpoint and the file transfers of rat on listener, over mutual TLS, until
// ctx is done. It then closes the door: no connection is accepted anymore, and the calls in
// flight get shutdownGrace to end before being cut. A call waiting (wait_window) returns as soon
// as ctx is done, and the connections serving a transfer are cut then (see links): http.Server
// cancels no call when shutting down, it waits for them. It returns early if serving fails.
// Started by systemd with Type=notify, it tells it ratd is ready once serving, its status while
// serving (see status), and stopping once ctx is done.
func (d *daemon) serve(ctx context.Context, listener net.Listener) error {
	d.stopping = ctx.Done()
	tlsConfig, err := mtls.ServerConfig(d.source)
	if err != nil {
		return err
	}
	// HTTP/1.1 only: MCP requests are short JSON exchanges, which HTTP/2 would not speed up, and a
	// file transfer gets a connection of its own rather than sharing one with calls
	tlsConfig.NextProtos = []string{"http/1.1"}
	mux := http.NewServeMux()
	mux.Handle(connect.Path, mcp.NewStreamableHTTPHandler(d.getServer, &mcp.StreamableHTTPOptions{
		// Each request names its session by its client certificate, and tmux is the only state:
		// nothing is kept per connection (no Mcp-Session-Id).
		Stateless: true,
		// A single JSON answer per request rather than an event stream: calls are short, and
		// no long lived connection is left for a proxy to cut.
		JSONResponse: true,
		// The protection against DNS rebinding refuses a request reaching a loopback address
		// with another host name than localhost: a client through an ssh tunnel under an alias,
		// or on the machine itself under its name (Debian maps it to 127.0.1.1). It protects
		// nothing here: a browser tricked into calling ratd can not present a client
		// certificate, and is refused by the TLS handshake before any request exists.
		DisableLocalhostProtection: true,
		// A call abandoned by its client (protocol 2026-07-28 and later) is canceled.
		PropagateRequestCancellation: true,
		Logger:                       d.sdkLogger,
	}))
	d.addTransfers(mux)
	server := &http.Server{
		Handler:           d.checkClients(mux),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		// net/http would otherwise print its errors, refused handshakes mostly, through the log
		// package, outside ratd's logs
		ErrorLog: log.New(&errorLog{logger: d.logger}, "", 0),
		// for the stop to find the connections serving a transfer
		ConnContext: withConn,
		ConnState:   d.links.state,
	}
	served := make(chan error, 1)
	go func() {
		// Through a TLS listener: http.Server.TLSConfig alone is ignored by Serve, which would
		// then serve plain HTTP.
		served <- server.Serve(tls.NewListener(listener, tlsConfig))
	}()
	// The listener accepts already: with Type=notify, systemctl start returns now, or reports the
	// failure of any step of the startup before.
	if err = d.notifier.notify("READY=1"); err != nil {
		d.logger.Warn("failed to tell systemd ratd is ready", "error", err)
	}
	go d.status.run(ctx, d.side.Tenant, listener.Addr().String())
	select {
	case err = <-served:
		return fmt.Errorf("failed to serve: %w", err)
	case <-ctx.Done():
	}
	// Whatever stops ratd (a signal, the terminals dying too often), systemd shows it stopping
	// while the door closes and the terminals stop.
	if err = d.notifier.notify("STOPPING=1"); err != nil {
		d.logger.Warn("failed to tell systemd ratd is stopping", "error", err)
	}
	d.status.stop("closing the door")
	// right before the shutdown, which closes the listener: a transfer accepted meanwhile is cut as
	// it registers
	d.links.cut()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err = server.Shutdown(shutdownCtx); err != nil {
		d.logger.Warn("calls in flight cut", "grace", shutdownGrace, "error", err)
		_ = server.Close()
	}
	return nil
}

// checkClients serves with next the requests of clients whose certificate names a plain name, is
// still valid, and not revoked by the CRL of the CA (mtls.Side.CheckPeer), answering 403 the
// others, and 503 every request while ratd can have no valid CRL, as one leaving while ratd
// fetches its CRL again, which nobody reads, the body telling why. On every
// request, rather than during the handshake alone: a connection kept alive outlives its
// handshake, by hours for a client calling more often than the idle timeout, and Go refuses a
// handshake with "bad certificate" whatever the reason. Without a CRL named by its certificate,
// revocation is not checked.
func (d *daemon) checkClients(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.TLS != nil && len(req.TLS.PeerCertificates) > 0 {
			if err := d.source.Side().CheckPeer(req.Context(), req.TLS.PeerCertificates[0]); err != nil {
				// the client misnamed, revoked or expired is refused, every client while ratd has no
				// valid CRL
				status := http.StatusForbidden
				if errors.Is(err, mtls.ErrCRL) {
					status = http.StatusServiceUnavailable
				}
				d.logger.Warn("request refused", "session", mtls.PeerName(*req.TLS), "remote", req.RemoteAddr, "error", err)
				http.Error(w, err.Error(), status)
				return
			}
		}
		next.ServeHTTP(w, req)
	})
}

// getServer returns the MCP server of the request, for the session its client certificate names,
// or nil, answered 400, without one. The certificate was checked during the handshake, by the TLS
// configuration of the bundle, and its name by checkClients: it follows the naming rule.
func (d *daemon) getServer(req *http.Request) *mcp.Server {
	if req.TLS == nil {
		return nil
	}
	session := mtls.PeerName(*req.TLS)
	if session == "" {
		return nil
	}
	return d.newServer(session, req.RemoteAddr)
}

// newServer returns the MCP server of session, one per request: stateless, and cheap enough
// (about 0.25 ms with the schemas cached, see BenchmarkNewServer, next to tool calls taking
// milliseconds of tmux). The tools are the same whatever the terminals record (see checkTerminals):
// where they record no prompt, wait_window tells why it can not wait. remote is the address of the
// client, logged with each of its requests and calls.
func (d *daemon) newServer(session, remote string) *mcp.Server {
	// The address is the peer of the connection, never a header naming the client
	// (X-Forwarded-For): mutual TLS ends at ratd, no proxy can be trusted to set it (see Logs in
	// the README).
	logger := d.logger.With("session", session, "remote", remote)
	server := mcp.NewServer(&mcp.Implementation{
		Name:    "ratd",
		Title:   fmt.Sprintf("rat %s on %s", d.side.Tenant, d.host),
		Version: version.Module(),
	}, &mcp.ServerOptions{
		Instructions: d.instructions,
		SchemaCache:  d.schemas,
		Logger:       d.sdkLogger,
	})
	server.AddReceivingMiddleware(logRequests(logger), seeRequests(d.status, session))
	d.addWindowTools(server, session, logger)
	d.addInputTools(server, session, logger)
	d.addScreenTools(server, session, logger)
	d.addWaitTool(server, session, logger)
	d.addFileTools(server, logger)
	return server
}

// logRequests logs each MCP request at debug level with logger, which names the client (see
// newServer), whatever the protocol version (initialize, or server/discover from 2026-07-28 on,
// then the calls).
func logRequests(logger *slog.Logger) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			start := time.Now()
			result, err := next(ctx, method, req)
			attrs := []any{"method", method, "duration", time.Since(start)}
			if err != nil {
				attrs = append(attrs, "error", err)
			}
			logger.Debug("request", attrs...)
			return result, err
		}
	}
}

// seeRequests records each MCP request of session in status, whatever the method: a client
// initializing or listing the tools is there as well.
func seeRequests(status *status, session string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			status.see(session, time.Now())
			return next(ctx, method, req)
		}
	}
}

// errorLog receives what net/http logs (http.Server.ErrorLog), and logs it through slog. Refused
// TLS handshakes, which a scanned public port produces in bulk, are logged at most once per
// handshakeLogInterval, with the count of the others: the first refusal of a misconfigured
// client is always logged, unless a scan hides it.
type errorLog struct {
	logger *slog.Logger
	// mu guards the fields below
	mu            sync.Mutex
	lastHandshake time.Time
	suppressed    int
}

// handshakePrefix starts the lines net/http logs for a refused TLS handshake, followed by the
// address of the client and the reason.
const handshakePrefix = "http: TLS handshake error from "

func (l *errorLog) Write(p []byte) (int, error) {
	message := strings.TrimSpace(string(p))
	refused, isHandshake := strings.CutPrefix(message, handshakePrefix)
	if !isHandshake {
		l.logger.Error("http server", "error", message)
		return len(p), nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if now.Sub(l.lastHandshake) < handshakeLogInterval {
		l.suppressed++
		return len(p), nil
	}
	// IPv6 addresses are between brackets: the first ": " ends the address
	remote, reason, _ := strings.Cut(refused, ": ")
	l.logger.Warn("TLS handshake refused", "remote", remote, "reason", reason, "suppressed", l.suppressed)
	l.lastHandshake, l.suppressed = now, 0
	return len(p), nil
}
