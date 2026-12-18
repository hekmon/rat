package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/hekmon/rat/cmd/ratd/tools"
	"github.com/hekmon/rat/connect"
	"github.com/hekmon/rat/internal/flags"
	"github.com/hekmon/rat/mtls"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

const (
	// maxMessage is the largest message relayed, as the stdio transport of the MCP SDK reads them.
	maxMessage = 16 << 20
	// codeRelayFailed is the JSON-RPC error code of a call rat could not relay to ratd: in the
	// range JSON-RPC leaves to implementations, apart from the codes MCP and its SDKs use.
	codeRelayFailed = -32050
	// headersProtocol is the first protocol version whose requests carry their version in _meta,
	// and the standard headers (Mcp-Method, Mcp-Name, Mcp-Param-*).
	headersProtocol = "2026-07-28"
	// metaProtocolVersion is the _meta key carrying the protocol version of a request.
	metaProtocolVersion = "io.modelcontextprotocol/protocolVersion"
)

// requestTimeout bounds a request to ratd: above the 10 seconds ratd gives a tool call, so that a
// connection hanging is cut rather than waited for. A call waiting (wait_window) gets what it waits
// on top of it. A variable for tests.
var requestTimeout = 30 * time.Second

// relay relays the messages of a harness to ratd, and the answers of ratd back. It reads inside
// a message only to prepare its HTTP request, never changing what it relays, but for the file
// transfers when offered (see transfers): it answers their calls itself, and adds their tools to
// the tool list of ratd.
type relay struct {
	logger *slog.Logger
	// peer is the ratd of the target, reached by every request
	peer
	// schemas are the input schemas of the tools of ratd, for the headers of annotated arguments
	schemas map[string]*jsonschema.Schema
	// outMu writes the answers to out one at a time
	outMu sync.Mutex
	out   io.Writer
	// versionMu guards version, the protocol version negotiated by initialize, for the messages
	// of older protocols, which carry none
	versionMu sync.Mutex
	version   string
	// callsMu guards calls, the calls in flight by identifier, to cancel on notifications/cancelled
	callsMu sync.Mutex
	calls   map[jsonrpc.ID]*call
	// inFlight counts the requests in flight, waited for when stopping
	inFlight sync.WaitGroup
	// transfers runs the file transfers, nil without a transfers directory: rat then relays alone
	transfers *transfers
}

// call is a call in flight.
type call struct {
	cancel context.CancelFunc
	// timeout bounds the request relaying the call (see requestTimeout)
	timeout time.Duration
	// state tells whether the harness canceled the call, nothing then written for it, or whether
	// its answer is being written, a cancel then coming too late: one or the other, decided once
	// (see answering), for every call. A transfer forgets a job as it tells how it ended: told to a
	// call canceled meanwhile, its text dropped, the outcome would be lost. A relayed call has
	// nothing to lose, but an answer written for a call rat took as canceled is one too many.
	state atomic.Int32
}

// The states of a call, after callOpen, its zero value.
const (
	callOpen int32 = iota
	callCanceled
	callAnswering
)

// canceled tells whether the harness canceled the call.
func (c *call) canceled() bool {
	return c.state.Load() == callCanceled
}

// answering tells whether the answer of the call, which ran with ctx, is to be written: not once
// the harness canceled it, nor while rat stops. From then on a cancel comes too late, and the
// answer is written.
func (c *call) answering(ctx context.Context) bool {
	// ctx ended without a cancel of the harness, which sets the state first: rat is stopping
	if c.state.Load() == callOpen && errors.Is(context.Cause(ctx), context.Canceled) {
		return false
	}
	return c.state.CompareAndSwap(callOpen, callAnswering)
}

// newRelay returns a relay to the ratd of target, through client, writing the answers to out.
func newRelay(logger *slog.Logger, client *http.Client, target flags.Target, schemas map[string]*jsonschema.Schema,
	out io.Writer) *relay {
	return &relay{logger: logger, peer: newPeer(client, target.Server), schemas: schemas, out: out,
		calls: map[jsonrpc.ID]*call{}}
}

// line is a line read from the harness.
type line struct {
	data []byte
	// tooLong tells the line was over maxMessage: its data is dropped
	tooLong bool
	err     error
}

// run relays the messages read from in until it ends or ctx is done, then cancels the requests in
// flight, and returns why it stopped.
func (r *relay) run(ctx context.Context, in io.Reader) string {
	lines := make(chan line)
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		reader := bufio.NewReaderSize(in, 64<<10)
		for {
			l := readLine(reader)
			select {
			case lines <- l:
			case <-stopped:
				return
			}
			if l.err != nil {
				return
			}
		}
	}()
	requests, cancelRequests := context.WithCancel(ctx)
	defer func() {
		cancelRequests()
		r.inFlight.Wait()
	}()
	for {
		select {
		case <-ctx.Done():
			return "signal"
		case l := <-lines:
			if l.tooLong || len(bytes.TrimSpace(l.data)) > 0 {
				r.handle(requests, l)
			}
			switch {
			case errors.Is(l.err, io.EOF):
				return "end of input"
			case l.err != nil:
				return "reading the input failed: " + l.err.Error()
			}
		}
	}
}

// readLine reads a line from reader, without its end of line, up to maxMessage bytes.
func readLine(reader *bufio.Reader) line {
	var l line
	for {
		chunk, err := reader.ReadSlice('\n')
		if !l.tooLong {
			if len(l.data)+len(chunk) > maxMessage {
				l.tooLong, l.data = true, nil
			} else {
				l.data = append(l.data, chunk...)
			}
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			l.data, l.err = bytes.TrimRight(l.data, "\r\n"), err
			return l
		}
	}
}

// message is what rat reads of a message, to prepare its request.
type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// params is what rat reads of the parameters of a request.
type params struct {
	Meta      map[string]any  `json:"_meta"`
	Name      string          `json:"name"`
	URI       string          `json:"uri"`
	Arguments json.RawMessage `json:"arguments"`
	RequestID any             `json:"requestId"`
}

// isCall tells whether m is a request expecting a response.
func (m message) isCall() bool {
	return m.Method != "" && len(m.ID) > 0 && string(m.ID) != "null"
}

// handle relays a line of the harness: a call, answered by ratd or by rat when it could not be
// relayed; anything else (a notification, a response, a batch), only logged when it could not.
func (r *relay) handle(ctx context.Context, l line) {
	if l.tooLong {
		r.logger.Warn("message over 16 MiB, not relayed")
		r.writeError(nil, codeRelayFailed, "message over 16 MiB, not relayed")
		return
	}
	data := bytes.TrimSpace(l.data)
	if data[0] == '[' {
		// a batch (protocol 2025-03-26 only): relayed as is, with the negotiated version
		r.relayOther(ctx, data, r.header(message{}, params{}), "batch")
		return
	}
	var msg message
	if err := json.Unmarshal(data, &msg); err != nil {
		r.logger.Warn("invalid message from the harness", "error", err)
		r.writeError(nil, jsonrpc.CodeParseError, "invalid JSON-RPC message: "+err.Error())
		return
	}
	var p params
	// best effort: a field of another type is left empty, the others read
	_ = json.Unmarshal(msg.Params, &p)
	header := r.header(msg, p)
	if !msg.isCall() {
		if msg.Method == "notifications/cancelled" {
			r.cancelCall(p.RequestID)
		}
		r.relayOther(ctx, data, header, msg.Method)
		return
	}
	id, err := makeID(msg.ID)
	if err != nil {
		r.writeError(nil, jsonrpc.CodeInvalidRequest, "invalid JSON-RPC message: "+err.Error())
		return
	}
	if msg.Method == "tools/call" && r.transfers != nil && r.transfers.handles(p.Name) {
		r.callTransfer(ctx, id, msg, p)
		return
	}
	timeout := requestTimeout
	if msg.Method == "tools/call" && p.Name == tools.WaitWindow {
		timeout += tools.Wait(p.Arguments)
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	c := &call{cancel: cancel, timeout: timeout}
	r.start(id, c, func() { r.relayCall(callCtx, c, msg, data, header) })
}

// start runs do, the call c of identifier id, registered before it runs, for a cancellation read
// next to find it, and until it ends.
func (r *relay) start(id jsonrpc.ID, c *call, do func()) {
	r.callsMu.Lock()
	r.calls[id] = c
	r.callsMu.Unlock()
	r.inFlight.Add(1)
	go func() {
		defer r.inFlight.Done()
		defer func() {
			c.cancel()
			r.callsMu.Lock()
			if r.calls[id] == c {
				delete(r.calls, id)
			}
			r.callsMu.Unlock()
		}()
		do()
	}()
}

// callTransfer runs msg, a call of a transfer tool of parameters p, which rat answers itself (see
// transfers): never relayed to ratd, whose MCP endpoint does not know these tools. Canceling the
// call ends its wait, not the transfer.
func (r *relay) callTransfer(ctx context.Context, id jsonrpc.ID, msg message, p params) {
	callCtx, cancel := context.WithCancel(ctx)
	c := &call{cancel: cancel}
	newProtocol := r.protocol(p) >= headersProtocol
	r.start(id, c, func() {
		// no server named: the relay reaches one ratd, and its transfers hold the one target
		text, isError, told := r.transfers.call(callCtx, p.Name, "", p.Arguments)
		transferAnswering(c)
		// nothing written, the job is kept for the next call
		if !c.answering(callCtx) {
			return
		}
		told()
		r.writeToolResult(msg.ID, text, isError, newProtocol)
	})
}

// transferAnswering is called with the call of a transfer tool once its text is known, before it
// is decided whether to write it: a hook for tests, which cancel the call there.
var transferAnswering = func(*call) {}

// writeToolResult writes the result of a tool call rat answers itself, of identifier rawID: its
// text, and whether it is an error. From protocol 2026-07-28 on, a result tells it is complete.
func (r *relay) writeToolResult(rawID json.RawMessage, text string, isError, newProtocol bool) {
	type content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	result := struct {
		Content    []content `json:"content"`
		IsError    bool      `json:"isError,omitempty"`
		ResultType string    `json:"resultType,omitempty"`
	}{Content: []content{{Type: "text", Text: text}}, IsError: isError}
	if newProtocol {
		result.ResultType = "complete"
	}
	data, err := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}{"2.0", rawID, result})
	if err != nil {
		r.logger.Error("failed to encode a result for the harness", "error", err)
		return
	}
	r.write(data)
}

// makeID returns the identifier of a request, as JSON-RPC compares them: 1 and "1" differ.
func makeID(raw json.RawMessage) (jsonrpc.ID, error) {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return jsonrpc.ID{}, err
	}
	return jsonrpc.MakeID(value)
}

// cancelCall cancels the call requestID names, if still in flight: its request to ratd ends,
// which cancels it in ratd from protocol 2026-07-28 on, and nothing is written for it, unless its
// answer is already being written (see call.state), the cancel then coming too late.
func (r *relay) cancelCall(requestID any) {
	id, err := jsonrpc.MakeID(requestID)
	if err != nil {
		return
	}
	r.callsMu.Lock()
	c := r.calls[id]
	r.callsMu.Unlock()
	if c != nil {
		// too late once its answer is being written: the harness then reads it or drops it
		took := c.state.CompareAndSwap(callOpen, callCanceled) || c.canceled()
		c.cancel()
		if took {
			r.logger.Debug("call canceled", "id", id.Raw())
		} else {
			r.logger.Debug("call canceled too late, its answer being written", "id", id.Raw())
		}
	}
}

// header returns the headers of the request relaying msg, of parameters p: its protocol version
// (carried by the request, or else negotiated by initialize), and from protocol 2026-07-28 on,
// the standard headers derived from it.
func (r *relay) header(msg message, p params) http.Header {
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	// both, as the specification requires, ratd answering in JSON
	header.Set("Accept", "application/json, text/event-stream")
	version := r.protocol(p)
	if version == "" {
		return header
	}
	header.Set("Mcp-Protocol-Version", version)
	if version < headersProtocol || msg.Method == "" {
		return header
	}
	header.Set("Mcp-Method", msg.Method)
	switch msg.Method {
	case "tools/call", "prompts/get":
		if p.Name != "" {
			header.Set("Mcp-Name", p.Name)
		}
	case "resources/read":
		if p.URI != "" {
			header.Set("Mcp-Name", p.URI)
		}
	}
	if msg.Method == "tools/call" {
		for name, value := range tools.ParamHeaders(r.schemas[p.Name], p.Arguments) {
			header.Set(name, value)
		}
	}
	return header
}

// protocol returns the protocol version of a request of parameters p: carried by the request, or
// else negotiated by initialize, empty when neither.
func (r *relay) protocol(p params) string {
	if version, _ := p.Meta[metaProtocolVersion].(string); version != "" {
		return version
	}
	r.versionMu.Lock()
	defer r.versionMu.Unlock()
	return r.version
}

// peer is a ratd rat posts its messages to: its address, the endpoint of its MCP server, the
// client presenting the certificate of its bundle, and the proxy on the way. The relay holds one,
// and the bridge one per server of its file: one code posts to a ratd and tells why it did not
// answer, so that a server of several is told what the one server of the relay is told.
type peer struct {
	client   *http.Client
	address  string
	endpoint string
	// proxy is the proxy of the environment the peer is reached through, nil for none (connect.Proxy)
	proxy *url.URL
}

// newPeer returns the peer at address, reached through client. Its proxy is set by its caller,
// which tells it when starting (see connect.Proxy).
func newPeer(client *http.Client, address string) peer {
	return peer{client: client, address: address, endpoint: connect.Endpoint(address)}
}

// response is what a peer answered a request.
type response struct {
	status      int
	contentType string
	body        []byte
}

// post sends data to the peer with header, and returns its answer.
func (p peer) post(ctx context.Context, data []byte, header http.Header) (response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(data))
	if err != nil {
		return response{}, err
	}
	req.Header = header
	resp, err := p.client.Do(req)
	if err != nil {
		return response{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMessage+1))
	if err == nil && len(body) > maxMessage {
		err = errors.New("response over 16 MiB")
	}
	return response{status: resp.StatusCode, contentType: resp.Header.Get("Content-Type"), body: body}, err
}

// relayCall relays the call msg, data as read, and writes the answer: the response of ratd, or an
// error telling why there is none. Nothing is written for a call the harness canceled, nor while
// rat stops; once it takes the answer, a cancel comes too late (see call.answering).
func (r *relay) relayCall(ctx context.Context, c *call, msg message, data []byte, header http.Header) {
	start := time.Now()
	resp, err := r.post(ctx, data, header)
	if !c.answering(ctx) {
		return
	}
	r.logger.Debug("message", "method", msg.Method, "id", string(msg.ID), "status", resp.status,
		"duration", time.Since(start))
	if err != nil {
		r.logger.Warn("relay failed", "method", msg.Method, "id", string(msg.ID), "error", err)
		r.writeError(msg.ID, codeRelayFailed, r.failureText(ctx, err, c.timeout))
		return
	}
	isResponse := isResponseTo(resp.body, msg.ID)
	switch {
	case resp.status == http.StatusOK && isResponse:
		if msg.Method == "initialize" {
			r.keepVersion(resp.body)
		}
		// offering the transfers, rat names them in the texts of ratd, and lists them
		if r.transfers != nil {
			switch msg.Method {
			case "initialize", "server/discover":
				resp.body = replaceCopyHints(resp.body)
			case "tools/list":
				resp.body = r.transfers.addTools(replaceCopyHints(resp.body))
			}
		}
	case resp.status >= http.StatusBadRequest && isResponse:
		// ratd, or its SDK, refused the call itself: its error is the answer
	default:
		text := r.invalidResponseText(resp)
		r.logger.Warn("relay failed", "method", msg.Method, "id", string(msg.ID), "error", text)
		r.writeError(msg.ID, codeRelayFailed, text)
		return
	}
	r.write(resp.body)
}

// relayOther relays data, a notification, a response or a batch, which gets no answer but for a
// batch of calls; what fails is only logged, having no identifier to answer.
func (r *relay) relayOther(ctx context.Context, data []byte, header http.Header, what string) {
	r.inFlight.Add(1)
	go func() {
		defer r.inFlight.Done()
		ctx, cancel := context.WithTimeout(ctx, requestTimeout)
		defer cancel()
		start := time.Now()
		resp, err := r.post(ctx, data, header)
		if errors.Is(context.Cause(ctx), context.Canceled) {
			return
		}
		r.logger.Debug("message", "method", what, "status", resp.status, "duration", time.Since(start))
		switch {
		case err != nil:
			r.logger.Warn("relay failed", "method", what, "error", err)
		case resp.status == http.StatusAccepted:
		case resp.status == http.StatusOK && json.Valid(resp.body):
			r.write(resp.body)
		default:
			r.logger.Warn("relay failed", "method", what, "error", r.invalidResponseText(resp))
		}
	}()
}

// keepVersion keeps the protocol version negotiated by initialize, from its result, for the
// messages of older protocols, which carry none.
func (r *relay) keepVersion(body []byte) {
	var result struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	if json.Unmarshal(body, &result) == nil && result.Result.ProtocolVersion != "" {
		r.versionMu.Lock()
		r.version = result.Result.ProtocolVersion
		r.versionMu.Unlock()
	}
}

// isResponseTo tells whether body is a JSON-RPC response to the request of identifier rawID.
func isResponseTo(body []byte, rawID json.RawMessage) bool {
	var resp struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &resp) != nil || resp.JSONRPC != "2.0" || (resp.Result == nil && resp.Error == nil) {
		return false
	}
	id, err := makeID(resp.ID)
	want, wantErr := makeID(rawID)
	return err == nil && wantErr == nil && id == want
}

// failureText tells why a request did not reach the peer, or got no answer: ratd unreachable,
// refusing the handshake or refused by rat (its certificate, or a CRL revoking ratd, rat itself,
// or not to be had), or not answering within timeout.
func (p peer) failureText(ctx context.Context, err error, timeout time.Duration) string {
	server := p.address
	// what fails on the way may be the proxy, which Go does not always tell (a CONNECT refused is a
	// bare "Forbidden"): named when there is one
	through := ""
	if p.proxy != nil {
		through = " through the proxy " + p.proxy.Redacted() + " (from the environment)"
	}
	var opErr *net.OpError
	var urlErr interface{ Unwrap() error }
	switch {
	case errors.Is(context.Cause(ctx), context.DeadlineExceeded):
		return fmt.Sprintf("ratd at %s did not answer within %s%s", server, timeout, through)
	case errors.As(err, &opErr) && opErr.Op == "remote error":
		return fmt.Sprintf("ratd at %s refused the TLS handshake: %s. Check the bundle with rat-tool check.", server, opErr)
	case (errors.Is(err, mtls.ErrRevoked) || errors.Is(err, mtls.ErrCRL)) && errors.As(err, &urlErr):
		// the error names the certificate revoked, ratd's or rat's own, and the CRL
		return fmt.Sprintf("rat refused to reach ratd at %s: %s", server, urlErr.Unwrap())
	case refusedByRat(err) && errors.As(err, &urlErr):
		return fmt.Sprintf("rat refused the certificate of ratd at %s: %s. Check the bundle with rat-tool check.", server,
			urlErr.Unwrap())
	default:
		return fmt.Sprintf("ratd unreachable at %s%s: %s", server, through, innermost(err))
	}
}

// refusedByRat tells whether err is rat refusing the certificate of the server (package mtls).
func refusedByRat(err error) bool {
	var unknownAuthority x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	return errors.Is(err, mtls.ErrNotSignedByCA) || errors.Is(err, mtls.ErrValidity) || errors.Is(err, mtls.ErrRole) ||
		errors.As(err, &unknownAuthority) || errors.As(err, &invalid)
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

// invalidResponseText tells why an answer of the peer is not a JSON-RPC response to the request.
func (p peer) invalidResponseText(resp response) string {
	server := p.address
	switch {
	case resp.status >= http.StatusBadRequest:
		text := fmt.Sprintf("ratd at %s answered HTTP %d", server, resp.status)
		if first, _, _ := strings.Cut(strings.TrimSpace(string(resp.body)), "\n"); first != "" {
			if len(first) > 200 {
				// cut at the start of a character, as package tempname cuts a name, rather than within
				// it, which JSON would hand the harness as U+FFFD; the bytes before are kept as a
				// shorter line keeps them, rather than every invalid one dropped (strings.ToValidUTF8)
				n := 200
				for back := 0; back < utf8.UTFMax-1 && !utf8.RuneStart(first[n]); back++ {
					n--
				}
				first = first[:n]
			}
			text += ": " + first
		}
		return text
	case strings.HasPrefix(resp.contentType, "text/event-stream"):
		return fmt.Sprintf("ratd at %s sent an invalid response: an event stream rather than JSON", server)
	case resp.status == http.StatusAccepted:
		return fmt.Sprintf("ratd at %s sent an invalid response: none to the call (HTTP 202)", server)
	default:
		return fmt.Sprintf("ratd at %s sent an invalid response: not a JSON-RPC response to the call (HTTP %d)",
			server, resp.status)
	}
}

// writeError writes a JSON-RPC error to the harness, answering the request of identifier rawID
// (null when unknown).
func (r *relay) writeError(rawID json.RawMessage, code int, text string) {
	if len(rawID) == 0 {
		rawID = json.RawMessage("null")
	}
	data, err := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   *jsonrpc.Error  `json:"error"`
	}{"2.0", rawID, &jsonrpc.Error{Code: int64(code), Message: text}})
	if err != nil {
		r.logger.Error("failed to encode an error for the harness", "error", err)
		return
	}
	r.write(data)
}

// write writes a message to the harness, on a line of its own, trimmed of the whitespace at its
// two ends whatever it holds. When raw line ends are left inside it after that trim (JSON with
// new lines between its values), it is compacted: every insignificant whitespace byte outside its
// strings is removed (line ends, indentation, the space after a colon or a comma), and no other
// byte.
func (r *relay) write(data []byte) {
	data = bytes.TrimSpace(data)
	if bytes.ContainsAny(data, "\r\n") {
		var compact bytes.Buffer
		if err := json.Compact(&compact, data); err == nil {
			data = compact.Bytes()
		}
	}
	r.outMu.Lock()
	defer r.outMu.Unlock()
	if _, err := r.out.Write(append(data, '\n')); err != nil {
		r.logger.Warn("failed to write to the harness", "error", err)
	}
}
