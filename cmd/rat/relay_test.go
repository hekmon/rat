package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hekmon/rat/internal/flags"
	"github.com/hekmon/rat/internal/testpki"
	"github.com/hekmon/rat/mtls"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// logBuffer collects logs written concurrently.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newBundle generates a bundle of tenant t, with client alice, and returns its directory.
func newBundle(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "bundle")
	if _, err := mtls.Generate(dir, "t", []string{"alice"}); err != nil {
		t.Fatal(err)
	}
	return dir
}

// recorder serves handler, keeping each request it receives.
type recorder struct {
	handler  http.Handler
	mu       sync.Mutex
	requests []recorded
}

// recorded is a request received by the fake ratd.
type recorded struct {
	header http.Header
	body   []byte
}

func (r *recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	r.requests = append(r.requests, recorded{header: req.Header.Clone(), body: body})
	r.mu.Unlock()
	req.Body = io.NopCloser(bytes.NewReader(body))
	r.handler.ServeHTTP(w, req)
}

// last returns the last request of method received.
func (r *recorder) last(method string) recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := len(r.requests) - 1; i >= 0; i-- {
		if bytes.Contains(r.requests[i].body, []byte(`"method":"`+method+`"`)) {
			return r.requests[i]
		}
	}
	return recorded{}
}

// fakeRatd serves handler over mutual TLS with the server directory of bundle, as ratd does, until
// the test ends, and returns its address. clientCA, when set, replaces the CA ratd checks clients
// with, for ratd to refuse them.
func fakeRatd(t *testing.T, bundle string, handler http.Handler, clientCA *x509.Certificate) string {
	t.Helper()
	side, err := mtls.Load(mtls.ServerDir(bundle))
	if err != nil {
		t.Fatal(err)
	}
	config, err := mtls.ServerConfig(side)
	if err != nil {
		t.Fatal(err)
	}
	if clientCA != nil {
		config.ClientCAs = x509.NewCertPool()
		config.ClientCAs.AddCert(clientCA)
	}
	config.NextProtos = []string{"http/1.1"}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = config
	server.StartTLS()
	t.Cleanup(server.Close)
	return server.Listener.Addr().String()
}

// mcpServer is an MCP server as ratd serves it, canceled being closed once its blocking tool sees
// its call canceled.
type mcpServer struct {
	handler  http.Handler
	canceled chan struct{}
}

// newMCPServer returns an MCP server as ratd serves it (stateless, JSON responses), with a tool
// echo returning its text argument, and a tool block returning once its call is canceled.
func newMCPServer() *mcpServer {
	s := &mcpServer{canceled: make(chan struct{})}
	var once sync.Once
	server := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1"}, nil)
	type echoInput struct {
		Text string `json:"text"`
	}
	mcp.AddTool(server, &mcp.Tool{Name: "echo"}, func(_ context.Context, _ *mcp.CallToolRequest, in echoInput) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: in.Text}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "block"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		<-ctx.Done()
		once.Do(func() { close(s.canceled) })
		return nil, nil, ctx.Err()
	})
	s.handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, DisableLocalhostProtection: true, PropagateRequestCancellation: true,
	})
	return s
}

// ratProcess is rat running for a test, fed and read through pipes.
type ratProcess struct {
	stdin  *io.PipeWriter
	stdout *bufio.Reader
	// stdoutReader is the end of the pipe rat writes to, for the harness of the SDK
	stdoutReader *io.PipeReader
	logs         *logBuffer
	done         chan error
}

// startRat runs rat with the client directory of alice in bundle, relaying to the ratd at addr,
// logging from level, until the test ends.
func startRat(t *testing.T, bundle, addr string, level slog.Level) *ratProcess {
	t.Helper()
	return startRatTransfers(t, bundle, addr, level, "")
}

// startRatTransfers is startRat offering the file transfers between transfersDir and ratd, unless
// it is empty.
func startRatTransfers(t *testing.T, bundle, addr string, level slog.Level, transfersDir string) *ratProcess {
	t.Helper()
	target := flags.Target{Server: addr, Bundle: mtls.ClientDir(bundle, "alice")}
	return startProcess(t, level, func(ctx context.Context, logger *slog.Logger, stdin io.Reader,
		stdout io.Writer) error {
		return run(ctx, logger, target, transfersDir, stdin, stdout)
	})
}

// startProcess runs serve, one of the two modes of rat, logging from level, fed and read through
// pipes, until the test ends.
func startProcess(t *testing.T, level slog.Level,
	serve func(context.Context, *slog.Logger, io.Reader, io.Writer) error) *ratProcess {
	t.Helper()
	stdinReader, stdinWriter := io.Pipe()
	stdoutReader, stdoutWriter := io.Pipe()
	p := &ratProcess{stdin: stdinWriter, stdout: bufio.NewReader(stdoutReader), stdoutReader: stdoutReader,
		logs: &logBuffer{}, done: make(chan error, 1)}
	logger := slog.New(slog.NewTextHandler(p.logs, &slog.HandlerOptions{Level: level}))
	go func() {
		p.done <- serve(context.Background(), logger, stdinReader, stdoutWriter)
		_ = stdoutWriter.Close()
	}()
	t.Cleanup(func() {
		_ = stdinWriter.Close()
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
			t.Error("rat did not stop at the end of its input")
		}
	})
	return p
}

// exchangeBound is how long a test waits for rat to take a line of its input, to write the next
// line of its output, or to answer the handshake. The pipes a test speaks to rat over end nothing
// on their own: a rat that stopped reads nothing of its input, and one that never answers writes
// nothing, so a test waiting on them without a bound hangs until the test binary's own timeout,
// where the run says only that something never came, minutes later and with no expectation named.
// It is the bound returnsSoon gives a transfer, and it is far above the slowest answer a test waits
// for here: a call a test bounds by lowering requestTimeout, and a call a real ratd serves.
const exchangeBound = 10 * time.Second

// exchange writes line to rat, and returns the next line it writes.
func (p *ratProcess) exchange(t *testing.T, line string) string {
	t.Helper()
	p.write(t, line)
	return p.answer(t, line)
}

// write writes line to rat, failing the test when rat has not read it within exchangeBound.
func (p *ratProcess) write(t *testing.T, line string) {
	t.Helper()
	// in a goroutine, the write left blocked rather than cut: it ends with the pipe, which the end
	// of the test closes, and the test says what it was waiting for from its own goroutine
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(p.stdin, line+"\n")
		written <- err
	}()
	select {
	case err := <-written:
		if err != nil {
			t.Fatalf("writing %s: %v\n%s", line, err, p.logs)
		}
	case <-time.After(exchangeBound):
		t.Fatalf("rat did not read %s within %s\n%s", line, exchangeBound, p.logs)
	}
}

// answer returns the next line rat writes, without its end of line, failing the test when rat
// writes none within exchangeBound. to names the message that line answers, for the failure to
// tell which answer never came.
func (p *ratProcess) answer(t *testing.T, to string) string {
	t.Helper()
	type line struct {
		text string
		err  error
	}
	read := make(chan line, 1)
	go func() {
		text, err := p.stdout.ReadString('\n')
		read <- line{text: text, err: err}
	}()
	var got line
	select {
	case got = <-read:
	case <-time.After(exchangeBound):
		t.Fatalf("no answer to %s within %s\n%s", to, exchangeBound, p.logs)
	}
	if got.err != nil {
		t.Fatalf("no answer to %s: %v\n%s", to, got.err, p.logs)
	}
	return strings.TrimSuffix(got.text, "\n")
}

// connectHarness connects an MCP client of the SDK to rat, speaking protocol version (its default
// when empty), and returns its session. The connection is bounded as an exchange is: a rat that
// answers nothing of the handshake leaves the client of the SDK waiting for ever. Its context is
// not what bounds it: the session reads and writes with that context for as long as it lives.
func connectHarness(t *testing.T, p *ratProcess, version string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "harness", Version: "1"}, nil)
	type connected struct {
		session *mcp.ClientSession
		err     error
	}
	done := make(chan connected, 1)
	go func() {
		session, err := client.Connect(context.Background(),
			&mcp.IOTransport{Reader: p.stdoutReader, Writer: p.stdin},
			&mcp.ClientSessionOptions{ProtocolVersion: version})
		done <- connected{session: session, err: err}
	}()
	var got connected
	select {
	case got = <-done:
	case <-time.After(exchangeBound):
		t.Fatalf("rat did not answer the handshake within %s\n%s", exchangeBound, p.logs)
	}
	if got.err != nil {
		t.Fatalf("%v\n%s", got.err, p.logs)
	}
	t.Cleanup(func() { _ = got.session.Close() })
	return got.session
}

// TestRelay guards that a harness reaches ratd through rat, whatever the protocol version: from
// 2026-07-28 on, each request carries its version, which rat sends with the standard headers;
// before, the version negotiated by initialize is sent with each later message.
func TestRelay(t *testing.T) {
	for _, tc := range []struct {
		version, header, method string
	}{
		{"", "2026-07-28", "tools/call"},
		{"2025-11-25", "2025-11-25", ""},
	} {
		t.Run("protocol "+tc.header, func(t *testing.T) {
			bundle := newBundle(t)
			rec := &recorder{handler: newMCPServer().handler}
			p := startRat(t, bundle, fakeRatd(t, bundle, rec, nil), slog.LevelInfo)
			session := connectHarness(t, p, tc.version)
			result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "echo",
				Arguments: map[string]any{"text": "relayed"}})
			if err != nil || result.IsError || result.Content[0].(*mcp.TextContent).Text != "relayed" {
				t.Fatalf("expected the call relayed, got %+v, %v\n%s", result, err, p.logs)
			}
			header := rec.last("tools/call").header
			if header.Get("Mcp-Protocol-Version") != tc.header || header.Get("Mcp-Method") != tc.method {
				t.Errorf("expected version %s and method %q, got %v", tc.header, tc.method, header)
			}
			if tc.method != "" && header.Get("Mcp-Name") != "echo" {
				t.Errorf("expected the tool named in Mcp-Name, got %v", header)
			}
			if !strings.Contains(p.logs.String(), `msg=relaying version=`) || !strings.Contains(p.logs.String(), "tenant=t session=alice") ||
				!strings.Contains(p.logs.String(), "proxy=none") {
				t.Errorf("expected the startup logged:\n%s", p.logs)
			}
		})
	}
}

// TestRelayUntouched guards that rat relays the bytes of a message as read, whatever their form:
// it reads a message to prepare its request, never to rewrite it.
func TestRelayUntouched(t *testing.T) {
	bundle := newBundle(t)
	rec := &recorder{handler: newMCPServer().handler}
	p := startRat(t, bundle, fakeRatd(t, bundle, rec, nil), slog.LevelInfo)
	line := `{ "method" : "ping",  "id" : 7 , "jsonrpc":"2.0", "extra": {"kept":  true} }`
	if answer := p.exchange(t, line); !strings.Contains(answer, `"id":7`) {
		t.Errorf("expected the answer to ping 7, got %s", answer)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.requests) != 1 || string(rec.requests[0].body) != line {
		t.Errorf("expected the message relayed as read, got %q", rec.requests)
	}
}

// TestRelayCancelTooLate guards a relayed call canceled once rat took its answer, which it is
// writing, the harness not reading yet: the cancel comes too late, the answer is written, once,
// and rat logs the cancel as too late, rather than take the call as canceled and write its answer
// all the same. A call is canceled or answered, one or the other.
func TestRelayCancelTooLate(t *testing.T) {
	bundle := newBundle(t)
	p := startRat(t, bundle, fakeRatd(t, bundle, newMCPServer().handler, nil), slog.LevelDebug)
	send := func(line string) {
		t.Helper()
		p.write(t, line)
	}
	logged := func(text string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !strings.Contains(p.logs.String(), text); {
			if time.Now().After(deadline) {
				t.Fatalf("expected %q logged:\n%s", text, p.logs)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"text":"relayed"}}}`)
	// ratd answered: rat holds the answer, and blocks writing it, nobody reading its output
	logged("method=tools/call")
	send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	logged("call canceled too late")
	line := p.answer(t, "the call")
	if !strings.Contains(line, `"id":1`) || !strings.Contains(line, "relayed") {
		t.Errorf("expected the answer of the call written, got %q", line)
	}
	if logs := p.logs.String(); strings.Contains(logs, `msg="call canceled" `) {
		t.Errorf("expected the call not taken as canceled, its answer written:\n%s", logs)
	}
}

// TestRelayCancel guards that a call the harness cancels is canceled in ratd: rat ends the
// request carrying it (the only cancellation a stateless server sees), and writes nothing for it.
func TestRelayCancel(t *testing.T) {
	bundle := newBundle(t)
	server := newMCPServer()
	p := startRat(t, bundle, fakeRatd(t, bundle, server.handler, nil), slog.LevelDebug)
	session := connectHarness(t, p, "")
	ctx, cancel := context.WithCancel(context.Background())
	called := make(chan error, 1)
	go func() {
		_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "block", Arguments: map[string]any{}})
		called <- err
	}()
	// the call reached ratd
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case <-server.canceled:
	case <-time.After(5 * time.Second):
		t.Fatalf("the call was not canceled in ratd\n%s", p.logs)
	}
	<-called
	// the next call gets its own answer, nothing having been written for the canceled one
	if result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "echo",
		Arguments: map[string]any{"text": "next"}}); err != nil || result.Content[0].(*mcp.TextContent).Text != "next" {
		t.Errorf("expected the next call answered, got %+v, %v", result, err)
	}
	if out := p.logs.String(); !strings.Contains(out, `msg="call canceled"`) || strings.Contains(out, "relay failed") {
		t.Errorf("expected the cancellation logged, and no failure:\n%s", out)
	}
}

// errorOf returns the code and message of the JSON-RPC error answer, and its identifier.
func errorOf(t *testing.T, answer string) (code int, message, id string) {
	t.Helper()
	var resp struct {
		ID    json.RawMessage `json:"id"`
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(answer), &resp); err != nil {
		t.Fatalf("invalid answer %q: %v", answer, err)
	}
	return resp.Error.Code, resp.Error.Message, string(resp.ID)
}

// ping is a call relayed as is, answered by any MCP server.
const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`

// TestRelayFailures guards the answers of rat to a call it could not relay, each telling why:
// ratd unreachable, ratd refusing the client, rat refusing ratd, ratd not answering in time, an
// HTTP error, an event stream; and ratd refusing the call itself, whose error is relayed as is.
func TestRelayFailures(t *testing.T) {
	bundle := newBundle(t)
	timeout := requestTimeout
	requestTimeout = 300 * time.Millisecond
	t.Cleanup(func() { requestTimeout = timeout })

	// the address of a port left free: released once every server of the test listens, none of them
	// can be given it
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()

	otherSide, err := mtls.Load(mtls.ClientDir(newBundle(t), "alice"))
	if err != nil {
		t.Fatal(err)
	}
	fixed := func(status int, contentType, body string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		})
	}
	// net/http only sees a client leaving once the body is read, as ratd reads it
	stuck := http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		<-req.Context().Done()
	})
	refusal := `{"jsonrpc":"2.0","id":1,"error":{"code":-32020,"message":"header mismatch"}}`
	cases := []struct {
		name, addr, expected string
	}{
		{"unreachable", closed, "ratd unreachable at " + closed + ": connection refused"},
		{"client refused", fakeRatd(t, bundle, newMCPServer().handler, otherSide.CA),
			"refused the TLS handshake: remote error: tls: unknown certificate authority. Check the bundle with rat-tool check."},
		{"ratd refused", fakeRatd(t, newBundle(t), newMCPServer().handler, nil),
			"rat refused the certificate of ratd at "},
		{"timeout", fakeRatd(t, bundle, stuck, nil), "did not answer within 300ms"},
		{"HTTP error", fakeRatd(t, bundle, fixed(http.StatusBadGateway, "text/plain", "bad gateway\nmore"), nil),
			"answered HTTP 502: bad gateway"},
		{"event stream", fakeRatd(t, bundle, fixed(http.StatusOK, "text/event-stream", "data: x\n\n"), nil),
			"sent an invalid response: an event stream rather than JSON"},
	}
	_ = listener.Close()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := startRat(t, bundle, tc.addr, slog.LevelInfo)
			code, message, id := errorOf(t, p.exchange(t, ping))
			if code != codeRelayFailed || id != "1" || !strings.Contains(message, tc.expected) {
				t.Errorf("expected error %d for id 1 containing %q, got %d for %s: %q", codeRelayFailed, tc.expected, code, id, message)
			}
			if !strings.Contains(p.logs.String(), `msg="relay failed" method=ping id=1`) {
				t.Errorf("expected the failure logged:\n%s", p.logs)
			}
		})
	}
	// directories of a sub CA, whose CRL the client fetches at its first request: a rat of its own
	// for each case, holding no CRL yet
	var crlBody []byte
	crlServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(crlBody)
	}))
	defer crlServer.Close()
	pki, crl := testpki.SubCABundle(t, "t", crlServer.URL+"/t.crl")
	pkiRatd := fakeRatd(t, pki, newMCPServer().handler, nil)
	for _, tc := range []struct {
		name     string
		crl      []byte
		expected string
	}{
		{"ratd revoked", crl(false, "server"), "rat refused to reach ratd at " + pkiRatd +
			": certificate revoked: the CRL of the CA, fetched from " + crlServer.URL + "/t.crl, revokes the certificate of t"},
		{"rat revoked", crl(false, "alice"), "revokes the certificate of alice"},
		{"no valid CRL", crl(true), "rat refused to reach ratd at " + pkiRatd + ": no valid CRL of the CA"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			crlBody = tc.crl
			p := startRat(t, pki, pkiRatd, slog.LevelInfo)
			code, message, _ := errorOf(t, p.exchange(t, ping))
			if code != codeRelayFailed || !strings.Contains(message, tc.expected) {
				t.Errorf("expected error %d containing %q, got %d: %q", codeRelayFailed, tc.expected, code, message)
			}
		})
	}
	t.Run("call refused by ratd", func(t *testing.T) {
		p := startRat(t, bundle, fakeRatd(t, bundle, fixed(http.StatusBadRequest, "application/json", refusal), nil), slog.LevelInfo)
		if answer := p.exchange(t, ping); answer != refusal {
			t.Errorf("expected the refusal of ratd relayed, got %s", answer)
		}
	})
}

// TestRelayErrorCut guards the first line of an HTTP error of ratd, told to the harness cut to 200
// bytes: at the start of a character, rather than within it, which leaves a text that is not
// UTF-8, the harness getting U+FFFD in its place once encoded in JSON, a character of 2, 3 or 4
// bytes across byte 200; and there only, a byte that is not UTF-8 before the cut kept, as a
// shorter line keeps it.
func TestRelayErrorCut(t *testing.T) {
	r := &relay{peer: peer{address: "ratd:7443"}}
	for _, tc := range []struct{ kept, across string }{
		{strings.Repeat("a", 199), "é"},
		{strings.Repeat("a", 198), "€"},
		{strings.Repeat("a", 197), "😀"},
		{"\xff" + strings.Repeat("a", 198), "é"},
	} {
		text := r.invalidResponseText(response{status: http.StatusBadGateway, contentType: "text/plain",
			body: []byte(tc.kept + tc.across + " and more\nanother line")})
		if expected := "ratd at ratd:7443 answered HTTP 502: " + tc.kept; text != expected {
			t.Errorf("%q across byte 200: expected %q, got %q", tc.across, expected, text)
		}
	}
}

// TestRelayWaitTimeout guards that a call waiting (wait_window) gets what it waits on top of the
// timeout of a request: ratd answering it after the timeout of the other calls is relayed, while
// another call answered as late fails.
func TestRelayWaitTimeout(t *testing.T) {
	bundle := newBundle(t)
	timeout := requestTimeout
	requestTimeout = 300 * time.Millisecond
	t.Cleanup(func() { requestTimeout = timeout })
	late := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		time.Sleep(600 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`)
	})
	p := startRat(t, bundle, fakeRatd(t, bundle, late, nil), slog.LevelInfo)
	wait := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wait_window",` +
		`"arguments":{"window":"main","max_seconds":1}}}`
	if answer := p.exchange(t, wait); !strings.Contains(answer, `"result"`) {
		t.Errorf("expected the late answer to a wait relayed, got %s", answer)
	}
	code, message, _ := errorOf(t, p.exchange(t, ping))
	if code != codeRelayFailed || !strings.Contains(message, "did not answer within 300ms") {
		t.Errorf("expected another call answered as late to fail, got %d: %q", code, message)
	}
}

// TestRelayInvalidInput guards the answers to lines rat can not relay: not JSON, and over 16 MiB,
// after which rat reads on.
func TestRelayInvalidInput(t *testing.T) {
	bundle := newBundle(t)
	p := startRat(t, bundle, fakeRatd(t, bundle, newMCPServer().handler, nil), slog.LevelInfo)
	if code, message, id := errorOf(t, p.exchange(t, "not json")); code != -32700 || id != "null" ||
		!strings.HasPrefix(message, "invalid JSON-RPC message: ") {
		t.Errorf("not JSON: unexpected error %d for %s: %q", code, id, message)
	}
	if code, message, id := errorOf(t, p.exchange(t, strings.Repeat("x", maxMessage+1))); code != codeRelayFailed ||
		id != "null" || message != "message over 16 MiB, not relayed" {
		t.Errorf("too long: unexpected error %d for %s: %q", code, id, message)
	}
	if answer := p.exchange(t, ping); !strings.Contains(answer, `"result"`) {
		t.Errorf("expected rat to read on, got %s", answer)
	}
}

// TestRelayEndOfInput guards that rat stops at the end of its input, the harness leaving, ending
// the calls in flight rather than waiting for them.
func TestRelayEndOfInput(t *testing.T) {
	bundle := newBundle(t)
	server := newMCPServer()
	p := startRat(t, bundle, fakeRatd(t, bundle, server.handler, nil), slog.LevelInfo)
	session := connectHarness(t, p, "")
	go func() {
		_, _ = session.CallTool(context.Background(), &mcp.CallToolParams{Name: "block", Arguments: map[string]any{}})
	}()
	time.Sleep(200 * time.Millisecond)
	_ = p.stdin.Close()
	select {
	case err := <-p.done:
		if err != nil {
			t.Errorf("expected rat to stop without error, got %v", err)
		}
		p.done <- nil
	case <-time.After(5 * time.Second):
		t.Fatalf("rat did not stop\n%s", p.logs)
	}
	select {
	case <-server.canceled:
	case <-time.After(5 * time.Second):
		t.Error("the call in flight was not ended")
	}
	if !strings.Contains(p.logs.String(), `msg=stopped reason="end of input"`) {
		t.Errorf("expected the stop logged:\n%s", p.logs)
	}
}

// TestRunServerDirectory guards that rat refuses the directory of the server: a client presents a
// client certificate.
func TestRunServerDirectory(t *testing.T) {
	bundle := newBundle(t)
	err := run(context.Background(), slog.New(slog.DiscardHandler), flags.Target{Server: "h:1", Bundle: mtls.ServerDir(bundle)},
		"", strings.NewReader(""), io.Discard)
	if !errors.Is(err, mtls.ErrRole) {
		t.Errorf("expected mtls.ErrRole, got %v", err)
	}
}

// TestRelayRenewal guards that rat, as run starts it, presents its client certificate renewed
// while it relays at the next request, rather than the one replaced, on a connection kept alive
// for as long as it is in use.
func TestRelayRenewal(t *testing.T) {
	pki := testpki.NewSubCA(t, "t", "")
	mcp := newMCPServer()
	var mu sync.Mutex
	var presented []string
	addr := fakeRatd(t, pki.Dir, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		presented = append(presented, req.TLS.PeerCertificates[0].SerialNumber.String())
		mu.Unlock()
		mcp.handler.ServeHTTP(w, req)
	}), nil)
	p := startRat(t, pki.Dir, addr, slog.LevelInfo)
	if code, message, _ := errorOf(t, p.exchange(t, ping)); code != 0 {
		t.Fatalf("first ping: %d %s", code, message)
	}
	renewed := pki.Renew("alice", false).String()
	// the files are looked at once a second at most
	time.Sleep(1100 * time.Millisecond)
	if code, message, _ := errorOf(t, p.exchange(t, ping)); code != 0 {
		t.Fatalf("second ping: %d %s", code, message)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(presented) != 2 || presented[1] != renewed || presented[0] == renewed {
		t.Errorf("expected a first certificate, then the renewed %s, got %v", renewed, presented)
	}
	if !strings.Contains(p.logs.String(), `msg="client certificate renewed"`) {
		t.Errorf("expected the renewal logged:\n%s", p.logs)
	}
}
