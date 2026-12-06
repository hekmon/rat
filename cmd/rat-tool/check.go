package main

import (
	"bufio"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hekmon/rat/connect"
	"github.com/hekmon/rat/internal/flags"
	"github.com/hekmon/rat/internal/servers"
	"github.com/hekmon/rat/internal/version"
	"github.com/hekmon/rat/mtls"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/urfave/cli/v3"
)

const (
	// dialTimeout bounds reaching the address of ratd, and the TLS step.
	dialTimeout = 10 * time.Second
	// mcpTimeout bounds the MCP steps, as rat bounds a request.
	mcpTimeout = 30 * time.Second
	// textWidth is the width the instructions and descriptions are wrapped to.
	textWidth = 100
)

// checkCommand returns the command checking a running ratd, or every ratd a servers file names.
func checkCommand() *cli.Command {
	return &cli.Command{
		Name:  "check",
		Usage: "check a running ratd from a client directory, as a harness reaches it, or every ratd a servers file names",
		Description: "Takes the flags of rat naming ratd and the client directory (--server, --bundle): copy them " +
			"from the command line of a harness to check it. Checks step by step, stopping at the first failure: " +
			"the files of the client directory, the network, TLS, MCP, the tools. It calls no tool, leaving nothing " +
			"behind on the server. With --servers instead, checks every server of the file, in name order, each " +
			"as alone, and fails if any failed.",
		Flags:  flags.CheckFlags(),
		Action: checkRatd,
	}
}

// checker is a check of a ratd in progress: what its steps found, for the next ones.
type checker struct {
	out    io.Writer
	target flags.Target
	// tellVersion has the MCP step warn when ratd tells a version other than this rat-tool's
	tellVersion bool
	// side is the client directory, loaded by the files step
	side *mtls.Side
	// reached is what the request of the network step got, which the TLS step tells
	reached reached
	// session is the MCP session opened by the MCP step
	session *mcp.ClientSession
}

// checkRatd checks the ratd the flags of cmd name, or every server of the file --servers names,
// and fails naming the step, or each server failing with its step: scripts rely on the exit code.
// Flags that do not go together are refused before anything is read or reached.
func checkRatd(ctx context.Context, cmd *cli.Command) error {
	target, file, err := flags.ForCheck(cmd)
	if err != nil {
		return err
	}
	out := cmd.Root().Writer
	if target != nil {
		if step := (&checker{out: out, target: *target}).run(ctx); step != "" {
			return fmt.Errorf("check failed: %s", step)
		}
		return nil
	}
	return checkServers(ctx, out, file)
}

// checkServers checks every server of the servers file, in name order, one after another: each
// block of output is the line "Server NAME", then what the check of that server alone prints, the
// blocks separated by an empty line. A server failing does not stop the others, so that the admin
// sees every problem in one run, and the error names each failing server with its step. A wrong
// file is refused whole, before any server is reached.
//
// The version ratd tells is compared with this rat-tool's here only: a rat of several servers
// lists the tools of its own release whatever each ratd runs, and the check of a single server
// keeps printing what it printed.
func checkServers(ctx context.Context, out io.Writer, file string) error {
	list, err := servers.Read(file)
	if err != nil {
		return err
	}
	var failed []string
	for i, server := range list {
		if i > 0 {
			fmt.Fprintln(out)
		}
		fmt.Fprintf(out, "Server %s\n", shown(server.Name))
		c := &checker{out: out, target: flags.Target{Server: server.Address, Bundle: server.Bundle}, tellVersion: true}
		if step := c.run(ctx); step != "" {
			failed = append(failed, fmt.Sprintf("%s (%s)", server.Name, step))
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("%d of %d servers failed their check: %s", len(failed), len(list), strings.Join(failed, ", "))
	}
	return nil
}

// run checks the ratd of the target step by step, stopping at the first failure, and returns the
// name of the step failing, or "" when every step passes and the closing line is printed. The MCP
// session it opened is closed when it returns.
func (c *checker) run(ctx context.Context) string {
	defer func() {
		if c.session != nil {
			_ = c.session.Close()
		}
	}()
	for _, step := range []struct {
		name  string
		check func(context.Context) bool
	}{
		{"Files", c.files},
		{"Network", c.network},
		{"TLS", c.tls},
		{"MCP", c.mcp},
		{"Tools", c.tools},
	} {
		if !step.check(ctx) {
			return step.name
		}
	}
	fmt.Fprintf(c.out, "ratd at %s serves this client.\n", shown(c.target.Server))
	return ""
}

// ok prints a check passed, fail a check failed. The caller passes each argument a format writes
// with %s or %v through shown; what a format writes with %q is quoted already, and goes as it is.
func (c *checker) ok(format string, args ...any) {
	fmt.Fprintf(c.out, "  ok    "+format+"\n", args...)
}

func (c *checker) fail(format string, args ...any) bool {
	fmt.Fprintf(c.out, "  FAIL  "+format+"\n", args...)
	return false
}

// files checks the client directory as rat does at startup (bundle inspect), a client's.
func (c *checker) files(context.Context) bool {
	fmt.Fprintf(c.out, "Files: %s\n", shown(c.target.Bundle))
	if c.side = inspectSide(c.out, c.target.Bundle); c.side == nil {
		return false
	}
	if c.side.Role != mtls.Client {
		return c.fail("role: the directory of the server, not of a client")
	}
	return true
}

// reached is what a request to ratd got: an answer, the first line of its body, or why there is
// none.
type reached struct {
	resp *http.Response
	line string
	err  error
}

// network checks ratd answers, as rat reaches it: through the proxy of the environment, if any
// (connect.Proxy), on the connection of a request of the TLS configuration rat presents. One
// request does both steps, the network then TLS, on a single connection: one closed without a
// handshake would show in the logs of ratd as a refused one. The request is answered once its
// handshake succeeded, for the TLS step to tell. Rather than a connection of its own: the steps
// would pass where rat goes through a proxy failing, which only the MCP step would go through.
func (c *checker) network(ctx context.Context) bool {
	fmt.Fprintln(c.out, "Network")
	proxy, err := connect.Proxy(c.target.Server)
	if err != nil {
		return c.fail("invalid proxy in the environment: %v", shown(err.Error()))
	}
	through := ""
	if proxy != nil {
		// its password, if any, never told
		through = " through the proxy " + shown(proxy.Redacted())
	}
	config, err := mtls.ClientConfig(c.side)
	if err != nil {
		return c.fail("%v", shown(err.Error()))
	}
	config.NextProtos = []string{"http/1.1"}
	// The transport of rat (connect.HTTPClient), but for its checks around requests, before the
	// connection: the TLS configuration checks the CRL during the handshake, for the TLS step.
	defaultTransport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return c.fail("the default HTTP transport was replaced")
	}
	transport := defaultTransport.Clone()
	transport.TLSClientConfig, transport.Proxy, transport.DisableKeepAlives = config, http.ProxyFromEnvironment, true
	defer transport.CloseIdleConnections()
	// the network and TLS steps, each bounded as when done apart
	ctx, cancel := context.WithTimeout(ctx, 2*dialTimeout)
	defer cancel()
	start := time.Now()
	var handshake time.Time
	trace := &httptrace.ClientTrace{TLSHandshakeStart: func() { handshake = time.Now() }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet,
		connect.Endpoint(c.target.Server), nil)
	if err != nil {
		return c.fail("%v", shown(err.Error()))
	}
	resp, err := (&http.Client{Transport: transport}).Do(req)
	// the error of the request, not the URL it was for
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	if handshake.IsZero() {
		if err == nil {
			err = errors.New("no TLS handshake")
		}
		// a proxy refusing ratd only says "Forbidden"
		return c.fail("%s does not answer%s: %s", shown(c.target.Server), shown(through), shown(innermost(err)))
	}
	c.reached = reached{resp: resp, err: err}
	if resp != nil {
		c.reached.line, _ = bufio.NewReader(resp.Body).ReadString('\n')
		_ = resp.Body.Close()
	}
	if proxy != nil {
		c.ok("%s answers%s (%d ms)", shown(c.target.Server), shown(through), handshake.Sub(start).Milliseconds())
	} else {
		c.ok("%s answers (TCP, %d ms)", shown(c.target.Server), handshake.Sub(start).Milliseconds())
	}
	return true
}

// tls tells whether ratd and this client accept each other, from the request of the network step.
// In TLS 1.3, a client completes its handshake before the server has checked its certificate: a
// refusal only shows on the first read, of the answer of the request.
func (c *checker) tls(context.Context) bool {
	fmt.Fprintln(c.out, "TLS")
	r := c.reached
	if r.err != nil {
		return c.fail("%s", shown(handshakeFailure(r.err)))
	}
	// ratd checks clients on every request: it refuses a client revoked or expired, or every client
	// while it has no valid CRL, with an answer telling why, not with an alert
	if r.resp.StatusCode == http.StatusForbidden || r.resp.StatusCode == http.StatusServiceUnavailable {
		return c.fail("ratd refused this client: HTTP %d: %s", r.resp.StatusCode, shown(strings.TrimSpace(r.line)))
	}
	c.ok("ratd serves tenant %s, and accepts this client as session %s", shown(mtls.PeerName(*r.resp.TLS)), shown(c.side.Name))
	return true
}

// clientRefusals explain the TLS alerts of ratd refusing a client, as package mtls guards them.
var clientRefusals = map[string]string{
	"tls: unknown certificate authority": "its certificate is from another bundle of the tenant",
	"tls: certificate required":          "it is from another tenant",
	"tls: bad certificate":               "its certificate is not a client certificate only",
	"tls: expired certificate":           "its certificate expired",
}

// handshakeFailure tells why ratd and this client did not accept each other: ratd refusing the
// client (a TLS alert, explained), this client refusing the server (package mtls tells why), or
// the handshake failing otherwise. The error is written as shown writes it, after rat-tool's own
// words: a name in a certificate, or what the server of a CRL answered, may be in it.
func handshakeFailure(err error) string {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "remote error" {
		alert := opErr.Err.Error()
		if why, ok := clientRefusals[alert]; ok {
			return fmt.Sprintf("ratd refused this client: %s (%v)", why, shown(opErr.Error()))
		}
		return fmt.Sprintf("ratd refused this client (%v)", shown(opErr.Error()))
	}
	// the CRL of the CA revoking the server or this client, or not to be had: the error tells which
	if errors.Is(err, mtls.ErrRevoked) || errors.Is(err, mtls.ErrCRL) {
		return fmt.Sprintf("this client checked the CRL of its CA: %v", shown(err.Error()))
	}
	var unknownAuthority x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	if errors.Is(err, mtls.ErrNotSignedByCA) || errors.Is(err, mtls.ErrValidity) || errors.Is(err, mtls.ErrRole) ||
		errors.As(err, &unknownAuthority) || errors.As(err, &invalid) {
		return fmt.Sprintf("this client refused the server: %v", shown(err.Error()))
	}
	return fmt.Sprintf("TLS handshake failed: %v", shown(err.Error()))
}

// mcp checks ratd answers as an MCP server, with the Go SDK a harness author would use, and shows
// what it tells clients: its information, the protocol version, the instructions (with the
// bracketed paste warning, when ratd has one), and, when asked to (tellVersion), a warning when
// its version is not this rat-tool's. A peer answering without its information fails the step:
// the SDK accepts such an answer, and a check must fail, not end the program.
func (c *checker) mcp(ctx context.Context) bool {
	fmt.Fprintln(c.out, "MCP")
	transport, err := connect.Transport(c.side, c.target.Server)
	if err != nil {
		return c.fail("%v", shown(err.Error()))
	}
	ctx, cancel := context.WithTimeout(ctx, mcpTimeout)
	defer cancel()
	client := mcp.NewClient(&mcp.Implementation{Name: "rat-tool", Version: version.Module()}, nil)
	if c.session, err = client.Connect(ctx, transport, nil); err != nil {
		return c.fail("%v", shown(err.Error()))
	}
	result := c.session.InitializeResult()
	if result == nil || result.ServerInfo == nil {
		return c.fail("the server answered without its information (name, version)")
	}
	info := result.ServerInfo
	// the title goes to %q as received: quoted once, never twice
	c.ok("%s %s, %q, protocol %s", shown(info.Name), shown(info.Version), info.Title, shown(result.ProtocolVersion))
	fmt.Fprintln(c.out, "  instructions:")
	fmt.Fprint(c.out, wrap(result.Instructions, "    ", "    "))
	if mine := version.Module(); c.tellVersion && info.Version != mine {
		fmt.Fprintf(c.out, "  WARNING: ratd is version %q, this rat-tool %q\n", info.Version, mine)
	}
	return true
}

// tools checks ratd lists its tools, and shows them. It calls none: listing windows, for instance,
// would create the session.
func (c *checker) tools(ctx context.Context) bool {
	fmt.Fprintln(c.out, "Tools")
	ctx, cancel := context.WithTimeout(ctx, mcpTimeout)
	defer cancel()
	result, err := c.session.ListTools(ctx, nil)
	if err != nil {
		return c.fail("%v", shown(err.Error()))
	}
	if len(result.Tools) == 1 {
		c.ok("1 tool")
	} else {
		c.ok("%d tools", len(result.Tools))
	}
	for _, tool := range result.Tools {
		fmt.Fprint(c.out, wrap(tool.Name+": "+tool.Description, "    ", "      "))
	}
	return true
}

// wrap returns text wrapped to textWidth, its first line indented by first, the others by rest,
// each word written as shown writes it, and counted as written.
//
// Word by word rather than the text whole: instructions and descriptions are paragraphs meant to
// be read, which quoting whole for one odd character would hide. Splitting on spaces already turns
// every line end, tab and space between words into one space: only what stays inside a word is
// left for shown. In the line of a tool, its name and description joined, the colon after the
// name ends the last word of the name, and is quoted with it.
func wrap(text, first, rest string) string {
	var out strings.Builder
	line := first
	for _, word := range strings.Fields(text) {
		word = shown(word)
		if len(line)+1+len(word) > textWidth && strings.TrimSpace(line) != "" {
			out.WriteString(line + "\n")
			line = rest
		}
		if strings.TrimSpace(line) != "" {
			line += " "
		}
		line += word
	}
	return out.String() + line + "\n"
}

// innermost returns the message of the innermost error of err: the reason the system gave.
func innermost(err error) string {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err.Error()
		}
		err = next
	}
}

// shown returns value as the output writes it: as is when it is clean (valid UTF-8, every rune
// one strconv.IsPrint accepts, the space included), quoted as strconv.Quote quotes it otherwise.
// Every text rat-tool writes inside a line of its own and did not write itself goes through it,
// whether a peer sent it (a name, a version, the message of an error, the body of an answer), a
// proxy or the server of a CRL, a certificate carries it, or the admin typed it (an address, a
// path): telling those sources apart would be a classification to keep right, and a path copied
// from elsewhere is not always the admin's own. Unquoted, a line end in such a text writes lines
// that read as rat-tool's (a step passing, the line of another server), and an escape sequence
// reaches the terminal.
//
// Quoted rather than refused: the step a value belongs to passes or fails as it would without it,
// and a value of a step failing can only be shown, so one rule covers both. Quoted rather than
// stripped: the value stays exact, to be looked for where it came from. Clean is stricter than
// free of control characters: a bidirectional or zero-width mark, or a no-break space, misleads a
// human reading the output as much. A clean value is never quoted, so that what the check of a
// ratd writes stays as scripts and people read it.
//
// An error is shown as its whole text, the words of the package that composed it included:
// quoting only what came from outside would take changing every package composing such a text.
// What shown returns is clean, so a text composed of values it returned, passed through it
// again, is written as is.
func shown(value string) string {
	if utf8.ValidString(value) && !strings.ContainsFunc(value, func(r rune) bool { return !strconv.IsPrint(r) }) {
		return value
	}
	return strconv.Quote(value)
}
