package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/hekmon/rat/cmd/ratd/tools"
	"github.com/hekmon/rat/connect"
	"github.com/hekmon/rat/internal/servers"
	"github.com/hekmon/rat/internal/version"
	"github.com/hekmon/rat/mtls"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The bridge is rat started with a file naming several servers (--servers): it answers the MCP
// handshake and the tool list itself, from its own release, and sends each tool call to the server
// the call names. Its tools are the nine of ratd, each taking one argument more naming that
// server, and list_servers, which tells which servers it reaches and what each says of itself;
// with a transfers directory, upload_file and download_file as well, which it runs itself against
// the server their call names, as the relay runs them against its one ratd (see transfers).
// The relay of one server (--server and --bundle) is the other mode, untouched by this one: see
// relay, and the README for the design of both.

const (
	// bridgeProtocol is the protocol version the bridge writes in every request it sends to a
	// server, and the only one. It sends no initialize: every ratd released serves a call at that
	// version with no handshake, and one version in every request lets a rat age past the servers it
	// reaches. A server that does not accept it refuses the call, and the bridge tells so.
	bridgeProtocol = headersProtocol
	// metaClientCapabilities is the _meta key carrying the capabilities of a client, which a server
	// requires in every request of bridgeProtocol, next to metaProtocolVersion. The bridge asks
	// nothing of a server, answering its harness itself: it sends an empty object.
	metaClientCapabilities = "io.modelcontextprotocol/clientCapabilities"
	// metaServerInfo is the _meta key of the result carrying the name and the version of a server.
	metaServerInfo = "io.modelcontextprotocol/serverInfo"
	// discoverMethod is the method a client of bridgeProtocol asks a server what it is with: its
	// name and version, its instructions. It is not initialize, which that version removed.
	discoverMethod = "server/discover"
)

// The texts of a tool result the bridge answers itself, in place of calling a server. Each is one
// line, marked as an error: a tool result reaches the agent, which can then call list_servers or
// name another server, where a protocol error is the harness's to read.
const (
	noServerText = "This call names no server. This bridge reaches %s: give one of them as the server argument. " +
		"Call " + tools.ListServers + "."
	unknownServerText = "No server named %s. This bridge reaches %s. Call " + tools.ListServers + "."
	notLoadedText     = "The server %s was not loaded when this bridge started: %s. Nothing runs on it until " +
		"whoever runs this bridge fixes it and starts it again."
	unreachableText = "The server %s could not be reached. %s"
	refusedText     = "The server %s refused the call: %s. Call " + tools.ListServers + ": it tells which " +
		"version that server runs."
	// callCanceledText answers a call the harness canceled: the library writes a response for every
	// call its handler returns from, so a canceled call can not be left unanswered. What the server
	// had already done stands, rat having no way to undo it.
	callCanceledText = "This call was canceled. Whatever the server had already done stands: read the window to see."
	// transferCanceledText answers a call of a transfer tool the harness canceled: canceling a call
	// ends its wait, never the transfer, which goes on in rat with the outcome it will tell. Its %s
	// is the tool called.
	transferCanceledText = "This call was canceled. The transfer goes on: call %s again with the same paths and " +
		"server to follow it, or with cancel to stop it."
)

// The first line of the block list_servers returns for a server, one per state it can be in.
const (
	answersLine        = "%s: answers."
	answersVersionLine = "%s: answers. It runs rat %s where this bridge is %s: some tools may differ."
	anonymousLine      = "%s: answers, but tells nothing of itself: its answer carries no server information."
	silentLine         = "%s: does not answer. %s"
	notLoadedLine      = "%s: not loaded when this bridge started. %s"
)

// bridgeInstructions are the instructions the bridge sends its harness. They name no tool of a
// machine and no fact of one: what holds on each server is list_servers', since a harness may not
// pass instructions on, and nothing an agent needs lives in them alone. They end with the generic
// copy hint of the texts of ratd, which holds where rat offers no copy by path: where it offers
// its two file transfers, the sentence naming them takes its place, here as in the descriptions
// the bridge serves (see runServers).
const bridgeInstructions = "rat gives you persistent terminals on several machines: commands run there, not " +
	"where you run. Each machine is a server, named in the configuration of this bridge, and every tool but " +
	tools.ListServers + " takes a server argument naming the one it acts on. Call " + tools.ListServers + " " +
	"first: it names the servers, tells which answer, and gives for each what the ratd of that machine says of " +
	"it: where commands run, how to tell whether a command finished, and what its terminals do with pasted " +
	"text. Terminals persist across your restarts and across restarts of this bridge: list_windows on a server " +
	"finds the windows you left there, and a window named main exists on each. Nothing is shared between " +
	"servers: a window of one is not a window of another, and a file written on one is not on the others. " +
	tools.InstructionsCopyHint

// server is a server of the file: its name, the ratd it names, and whether its bundle loaded when
// rat started.
type server struct {
	name string
	peer peer
	// loadErr tells why the bundle of the server did not load, nil when it loaded. The file is read
	// and its bundles are loaded once, when rat starts: a server not loaded stays so until rat is
	// started again, every call naming it answered telling so.
	loadErr error
}

// bridge answers the tools of rat for the servers of a file, sending each call to the server it
// names. It keeps nothing of a server between two calls: no tool list, no instructions, no
// version, only the client of each bundle and what package mtls holds of it.
type bridge struct {
	logger *slog.Logger
	// servers are the servers of the file by name, names them in name order, bytewise, as the reader
	// of the file returns them (see internal/servers): the order of the names of the enum of the
	// server argument, and of the blocks of list_servers.
	servers map[string]*server
	names   []string
	// schemas are the input schemas of the tools as the bridge serves them, for the headers of
	// annotated arguments (see header)
	schemas map[string]*jsonschema.Schema
	// ids numbers the requests the bridge sends: its own identifiers, never those of its harness,
	// which the library answers
	ids atomic.Int64
	// transfers runs the file transfers against the server each of their calls names, nil without a
	// transfers directory: the bridge then relays alone, as the relay does without one. One for every
	// server (see transfers), holding the target of each.
	transfers *transfers
}

// runServers serves the tools of rat over stdin and stdout, sending each call to the server it
// names among those the file at path names, until stdin ends or ctx is done, offering the file
// transfers between transfersDir and the server each of their calls names unless it is empty. It
// reads the file and loads the bundles first, then checks the transfers directory, failing while
// the harness still shows it for a file or a directory it refuses; a
// bundle that does not load fails its server alone, told on stderr, the others serving. No server
// is reached, and no CRL fetched, before the first message it answers: a server briefly down does
// not fail the startup of the harness. Once stopping, it cuts the transfers under way, waiting for
// them to remove their temporary files.
func runServers(ctx context.Context, logger *slog.Logger, path, transfersDir string, stdin io.Reader,
	stdout io.Writer) error {
	list, err := servers.Read(path)
	if err != nil {
		return err
	}
	// the warnings end with the run, not with the process: tests run it many times
	warnings, stopWarnings := context.WithCancel(ctx)
	defer stopWarnings()
	b := &bridge{logger: logger, servers: make(map[string]*server, len(list))}
	loaded := 0
	for _, entry := range list {
		s := b.load(warnings, entry)
		if s.loadErr == nil {
			loaded++
		}
		b.servers[s.name] = s
		b.names = append(b.names, s.name)
	}
	definitions, err := tools.BridgeDefinitions(b.names)
	if err != nil {
		return err
	}
	instructions := bridgeInstructions
	transfersText := "none"
	if transfersDir != "" {
		// one transfers for every server, each target reached through the peer of its server, built
		// from its bundle: a job records the server it runs against, and two servers meeting at a local
		// path of the one transfers directory see each other (see transfers)
		targets := make(map[string]target, len(b.servers))
		for name, s := range b.servers {
			targets[name] = target{peer: s.peer, reachText: func(err error) string {
				return s.peer.failureText(context.Background(), err, 0)
			}}
		}
		if b.transfers, err = newServerTransfers(logger, transfersDir, b.names, targets); err != nil {
			return fmt.Errorf("transfers directory: %w", err)
		}
		defer b.transfers.close()
		definitions = append(definitions, b.transfers.served...)
		transfersText = b.transfers.dir
		// the transfers offered, the texts pointing a copy by path at "a tool copying files by path if
		// you have one" name the two tools instead, as the relay rewords the answers of ratd (see
		// replaceCopyHints): the instructions of the bridge and the descriptions of write_file and
		// read_file, which carry the generic hints of ratd as ratd serves them (see tools.CopyHints)
		for _, hint := range tools.CopyHints() {
			instructions = strings.ReplaceAll(instructions, hint.Generic, hint.Direct)
			for _, definition := range definitions {
				definition.Description = strings.ReplaceAll(definition.Description, hint.Generic, hint.Direct)
			}
		}
	}
	b.schemas = make(map[string]*jsonschema.Schema, len(definitions))
	for _, definition := range definitions {
		if schema, ok := definition.InputSchema.(*jsonschema.Schema); ok {
			b.schemas[definition.Name] = schema
		}
	}
	logger.Info("relaying", "version", version.String(), "file", path, "servers", len(list), "loaded", loaded,
		"transfers", transfersText)
	// the harness leaving, a signal, or a message the library refused, which ends its session: rat
	// has nothing left to do either way, and its stop is told rather than returned
	reason := "end of input"
	switch err = b.serve(ctx, instructions, definitions, stdin, stdout); {
	case ctx.Err() != nil:
		reason = "signal"
	case err != nil:
		reason = "the session ended: " + err.Error()
	}
	logger.Info("stopped", "reason", reason)
	return nil
}

// load loads the bundle of the server the file names, as the single mode loads its one (mtls.Watch,
// the directory of a server refused in place of a client's), and returns the server, not loaded
// when that failed. One bad bundle among several must not stop the others: a server not loaded is
// kept, and told at every call naming it.
func (b *bridge) load(ctx context.Context, entry servers.Server) *server {
	s := &server{name: entry.Name, peer: newPeer(nil, entry.Address)}
	notLoaded := func(err error) *server {
		s.loadErr = err
		b.logger.Warn("server not loaded", "name", entry.Name, "address", entry.Address, "error", err)
		return s
	}
	// reloaded when renewed: a rat may run for weeks, past the expiry of the certificate it started
	// with, and each bundle is renewed on its own
	watcher, err := mtls.Watch(entry.Bundle)
	if err != nil {
		return notLoaded(fmt.Errorf("bundle: %w", err))
	}
	side := watcher.Side()
	if side.Role != mtls.Client {
		return notLoaded(fmt.Errorf("bundle: %w: %s is the directory of the server, not of a client", mtls.ErrRole,
			entry.Bundle))
	}
	logger := b.logger.With("name", entry.Name)
	warnExpiry(ctx, logger, watcher)
	watcher.OnCRL(logCRL(logger))
	watcher.OnWatch(logWatch(logger))
	client, err := connect.HTTPClient(watcher)
	if err != nil {
		return notLoaded(err)
	}
	// told when starting, and with each request failing at it: a proxy refusing a server only says why
	proxy, err := connect.Proxy(entry.Address)
	if err != nil {
		return notLoaded(fmt.Errorf("invalid proxy in the environment: %w", err))
	}
	s.peer = newPeer(client, entry.Address)
	s.peer.proxy = proxy
	crl := side.CRLURL()
	if crl == "" {
		crl = "none"
	}
	proxyText := "none"
	if proxy != nil {
		// its password, if any, never told
		proxyText = proxy.Redacted()
	}
	b.logger.Info("server loaded", "name", entry.Name, "address", entry.Address, "tenant", side.Tenant,
		"session", side.Name, "bundle_expiry", side.NotAfter(), "crl", crl, "proxy", proxyText)
	return s
}

// serve answers the messages of stdin on stdout with the MCP library, until stdin ends or ctx is
// done, instructions being what it sends its harness and definitions the tools it serves. The
// library is what answers the handshake and the tool list inside ratd too: a new protocol version
// then arrives with an upgrade of it, rather than written by hand. What it does with input
// no working harness sends is what rat does: a line that is not JSON-RPC, or over 16 MiB, ends the
// session, the calls in flight losing their answers.
func (b *bridge) serve(ctx context.Context, instructions string, definitions []*mcp.Tool, stdin io.Reader,
	stdout io.Writer) error {
	server := mcp.NewServer(&mcp.Implementation{Name: "rat", Version: version.Module()}, &mcp.ServerOptions{
		Instructions: instructions,
		// tools and nothing else: rat answers no logging call in this mode, and its tool list never
		// changes while it runs, being its own release's
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		Logger:       sdkLogger(b.logger),
	})
	server.AddReceivingMiddleware(keepResultBytes)
	for _, definition := range definitions {
		handler := mcp.ToolHandler(b.listServers)
		switch {
		case definition.Name == tools.ListServers:
		case b.transfers != nil && b.transfers.handles(definition.Name):
			// rat runs them itself, on the server the call names: they reach no MCP endpoint
			handler = b.callTransfer(definition.Name)
		default:
			handler = b.callTool(definition.Name)
		}
		// (*Server).AddTool, not the generic mcp.AddTool: the schema is served as it is and nothing is
		// validated, so that the handler gets the arguments as they arrived and rat tells a call
		// naming no server of the file in its own words, where the library would answer a text of its
		// own about an enum
		server.AddTool(definition, handler)
	}
	return server.Run(ctx, &mcp.IOTransport{Reader: io.NopCloser(stdin), Writer: nopWriteCloser{stdout}})
}

// callTool returns the handler of a tool of ratd: it sends the call to the server the call names,
// and hands the bytes of its result to the harness. rat answers itself, in a tool result marked as
// an error, a call naming no server or one it could not reach, as it answers one its server
// refused or the harness canceled.
func (b *bridge) callTool(tool string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		s, arguments, refused := b.serverOf(req.Params.Arguments)
		if refused != nil {
			return refused, nil
		}
		name := s.name
		// bounded as a call of the relay is: a call waiting (wait_window) gets what it waits on top
		timeout := requestTimeout
		if tool == tools.WaitWindow {
			timeout += tools.Wait(arguments)
		}
		got := b.ask(ctx, s, "tools/call", tool, arguments, timeout)
		switch {
		case got.result != nil:
			// the bytes of the result, whatever they hold, the middleware of the call writing them in
			// place of the result returned here; a call canceled as its answer came gets it, the
			// harness then reading it or dropping it
			keepResult(ctx, got.result)
			return &mcp.CallToolResult{}, nil
		case ctx.Err() != nil:
			// the harness canceled the call, which ended the request carrying it, or rat is stopping,
			// where the library writes nothing for a call anyway
			return toolError(callCanceledText)
		case got.refused:
			return toolError(fmt.Sprintf(refusedText, strconv.Quote(name), shown(got.why)))
		default:
			return toolError(fmt.Sprintf(unreachableText, strconv.Quote(name), shown(got.why)))
		}
	}
}

// serverOf returns the server the arguments of a call name and those arguments without the member
// naming it, or the tool result refusing the call: naming no server, naming one the bridge does
// not reach, or naming one whose bundle did not load. Every tool of the bridge is refused the same
// way, the two file transfers of rat as the nine of ratd, from this one code: an agent meets one
// sentence per mistake, whichever tool it called.
func (b *bridge) serverOf(arguments json.RawMessage) (*server, json.RawMessage, *mcp.CallToolResult) {
	refusing := func(text string) (*server, json.RawMessage, *mcp.CallToolResult) {
		result, _ := toolError(text)
		return nil, nil, result
	}
	name, rest, ok := splitServer(arguments)
	if !ok {
		return refusing(fmt.Sprintf(noServerText, b.namesText()))
	}
	s := b.servers[name]
	switch {
	case s == nil:
		return refusing(fmt.Sprintf(unknownServerText, strconv.Quote(name), b.namesText()))
	case s.loadErr != nil:
		return refusing(fmt.Sprintf(notLoadedText, strconv.Quote(name), shown(s.loadErr.Error())))
	}
	return s, rest, nil
}

// callTransfer returns the handler of a file transfer of rat in the bridge: rat runs it itself, on
// the server the call names, as the relay runs it on its one ratd (see transfers). It is never
// sent to a server as a call: the MCP endpoint of ratd does not know these tools. A bad server is
// refused as it is for the tools of ratd (see serverOf), before any job starts, any byte is
// written and any temporary file is made.
//
// A call the harness cancels is told the transfer goes on, the library writing a response for
// every call its handler returns from: its outcome is not taken (told is not called), and the next
// call with its paths and its server is given it.
func (b *bridge) callTransfer(tool string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		s, arguments, refused := b.serverOf(req.Params.Arguments)
		if refused != nil {
			return refused, nil
		}
		text, isError, told := b.transfers.call(ctx, tool, s.name, arguments)
		if text == "" && ctx.Err() != nil {
			// the only answer with no text: the call was canceled, or rat is stopping
			return toolError(fmt.Sprintf(transferCanceledText, tool))
		}
		told()
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, IsError: isError}, nil
	}
}

// namesText names the servers of the file, in their order, for a text of rat: they are plain names
// (package tmux/names), which need no quoting.
func (b *bridge) namesText() string {
	return strings.Join(b.names, ", ")
}

// toolError returns a tool result marked as an error, holding text: what the agent reads.
func toolError(text string) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, IsError: true}, nil
}

// listServers answers list_servers: the block of each server of the file, in the order of the
// names, one empty line between two blocks and a line end after the last. Every server is asked at
// the same time, each request bounded as a call is: a tool asking every server can not be left
// waiting for the slowest, and a server that times out is a server that does not answer. Nothing
// of what a server answers is kept: a server repaired, or started again, is told as answering by
// the next call.
func (b *bridge) listServers(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	blocks := make([]string, len(b.names))
	var asking sync.WaitGroup
	for i, name := range b.names {
		asking.Add(1)
		go func() {
			defer asking.Done()
			blocks[i] = b.block(ctx, b.servers[name])
		}()
	}
	asking.Wait()
	return &mcp.CallToolResult{Content: []mcp.Content{
		&mcp.TextContent{Text: strings.Join(blocks, "\n\n") + "\n"}}}, nil
}

// block returns the block of a server for list_servers, without its end of line: its first line,
// telling the state of that server, then, for one that answers, the instructions it gave, every
// line of them indented by two spaces. The instructions are passed on whole, nothing bounding what
// a server makes rat write; the values rat writes inside a line of its own (the version a server
// tells, why it did not answer) go through shown.
func (b *bridge) block(ctx context.Context, s *server) string {
	if s.loadErr != nil {
		return fmt.Sprintf(notLoadedLine, s.name, shown(s.loadErr.Error()))
	}
	got := b.ask(ctx, s, discoverMethod, "", nil, requestTimeout)
	if got.result == nil && !got.refused {
		return fmt.Sprintf(silentLine, s.name, shown(got.why))
	}
	var result struct {
		Meta         map[string]json.RawMessage `json:"_meta"`
		Instructions string                     `json:"instructions"`
	}
	// a server that refused the request answered no result: it tells nothing of itself either
	_ = json.Unmarshal(got.result, &result)
	var info struct {
		Version string `json:"version"`
	}
	if raw, ok := result.Meta[metaServerInfo]; !ok || json.Unmarshal(raw, &info) != nil {
		return fmt.Sprintf(anonymousLine, s.name)
	}
	first := fmt.Sprintf(answersLine, s.name)
	if mine := version.Module(); info.Version != mine {
		// the bridge serves the tools of its own release, whatever a server runs: a description may
		// not match that server
		first = fmt.Sprintf(answersVersionLine, s.name, shown(info.Version), shown(mine))
	}
	if result.Instructions == "" {
		return first
	}
	lines := []string{first}
	// indented, not quoted: the instructions are a paragraph meant to be read, which quoting whole
	// for one odd character would hide, and indenting keeps them from reading as lines of rat's
	for line := range strings.SplitSeq(strings.TrimSuffix(result.Instructions, "\n"), "\n") {
		lines = append(lines, "  "+line)
	}
	return strings.Join(lines, "\n")
}

// answered is what a request of rat got from a server: it answered a result, it answered an error
// refusing the request, or it did not answer at all.
type answered struct {
	// result holds the bytes of the result of the response the server answered, nil when it answered
	// an error instead, or did not answer.
	result json.RawMessage
	// refused tells the server answered an error, which is its answer: why holds the message of it.
	refused bool
	// why is the message of that error, or, for a server that did not answer, the sentence telling
	// why there is no response of its own to the request; empty when it answered a result.
	why string
}

// ask sends a request of rat to a server, bounded by timeout, and returns what it answered. A body
// holding a JSON-RPC response to that request is an answer, whatever its HTTP status: anything
// else (no answer at all, a status with another body, a body that is not JSON-RPC, a stream rather
// than JSON) is a server that could not be reached, told as the relay tells one, naming its
// address.
func (b *bridge) ask(ctx context.Context, s *server, method, tool string, arguments json.RawMessage,
	timeout time.Duration) answered {
	id := b.ids.Add(1)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := s.peer.post(ctx, requestBody(id, method, tool, arguments), b.header(method, tool, arguments))
	if err != nil {
		return answered{why: s.peer.failureText(ctx, err, timeout)}
	}
	if !isResponseTo(resp.body, json.RawMessage(strconv.FormatInt(id, 10))) {
		return answered{why: s.peer.invalidResponseText(resp)}
	}
	var response struct {
		Result json.RawMessage `json:"result"`
		Error  struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	// the body parses, and holds a result or an error: isResponseTo read it
	_ = json.Unmarshal(resp.body, &response)
	if response.Result == nil {
		return answered{refused: true, why: response.Error.Message}
	}
	return answered{result: response.Result}
}

// header returns the headers of a request of rat: the two media types the specification requires,
// the protocol version, and the standard headers derived from the request (the method, the tool a
// call names, and the arguments the schema of that tool annotates to travel in a header, computed
// from the schemas of rat's own release).
func (b *bridge) header(method, tool string, arguments json.RawMessage) http.Header {
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	// both, as the specification requires, a server answering in JSON
	header.Set("Accept", "application/json, text/event-stream")
	header.Set("Mcp-Protocol-Version", bridgeProtocol)
	header.Set("Mcp-Method", method)
	if tool != "" {
		header.Set("Mcp-Name", tool)
		for name, value := range tools.ParamHeaders(b.schemas[tool], arguments) {
			header.Set(name, value)
		}
	}
	return header
}

// requestBody returns the body of a request of rat: a JSON-RPC request of identifier id, carrying
// in its _meta the protocol version and the capabilities of a client, which a server requires at
// that version; and, for a call, the name of the tool and its arguments.
//
// It is written here rather than encoded from a value: encoding the arguments again changes their
// bytes (the spaces of the agent gone, & < > escaped, an escape rewritten), and decoding them to
// encode them again would add the defaults of their schema, so that the call reaching the server
// would not be the call the agent sent.
func requestBody(id int64, method, tool string, arguments json.RawMessage) []byte {
	var body bytes.Buffer
	body.WriteString(`{"jsonrpc":"2.0","id":` + strconv.FormatInt(id, 10))
	body.WriteString(`,"method":` + quoted(method))
	body.WriteString(`,"params":{"_meta":{` + quoted(metaProtocolVersion) + `:` + quoted(bridgeProtocol))
	body.WriteString(`,` + quoted(metaClientCapabilities) + `:{}}`)
	if tool != "" {
		body.WriteString(`,"name":` + quoted(tool))
	}
	if len(arguments) > 0 {
		body.WriteString(`,"arguments":`)
		body.Write(arguments)
	}
	body.WriteString(`}}`)
	return body.Bytes()
}

// quoted returns s as a JSON string. It writes the values rat composes itself (a method, the name
// of a tool, a key of _meta), never what it relays.
func quoted(s string) string {
	// json.Marshal of a string fails for no string
	data, _ := json.Marshal(s)
	return string(data)
}

// splitServer returns the name of the server the arguments of a call name, and those arguments
// without that member, every other byte of them unchanged: the spaces of the agent, the order of
// the members and every escape are left as they arrived, where decoding and encoding them again
// would add the defaults of their schema.
//
// It tells it found none when the arguments are not an object, hold no member named server, hold
// one that is not a string, or hold it twice: which of two the server would read is not for rat to
// guess, and the four are one mistake to tell an agent, with the names rat reaches.
func splitServer(arguments json.RawMessage) (name string, rest json.RawMessage, found bool) {
	decoder := json.NewDecoder(bytes.NewReader(arguments))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return "", nil, false
	}
	start, end, first := -1, -1, false
	for members := 0; decoder.More(); members++ {
		// the offset of what comes next, the spaces before it skipped: the comma separating this
		// member from the one before, which the member removed takes with it, or the key of the
		// member itself when it is the first
		before := int(decoder.InputOffset())
		key, err := decoder.Token()
		if err != nil {
			return "", nil, false
		}
		var value json.RawMessage
		if err = decoder.Decode(&value); err != nil {
			return "", nil, false
		}
		if key != tools.ServerArgument {
			continue
		}
		var named *string
		// a pointer: for null, json.Unmarshal leaves the empty string without an error, and null is
		// not a string
		if start >= 0 || json.Unmarshal(value, &named) != nil || named == nil {
			return "", nil, false
		}
		name = *named
		start, end, first = before, int(decoder.InputOffset()), members == 0
	}
	if start < 0 {
		return "", nil, false
	}
	if first {
		// nothing before it to take a comma from: the comma after it goes with it, and so do the
		// spaces between the member and that comma, which lie in the span removed; the spaces after
		// that comma stay, as does every other byte of the arguments
		next := end
		for next < len(arguments) && isJSONSpace(arguments[next]) {
			next++
		}
		if next < len(arguments) && arguments[next] == ',' {
			end = next + 1
		}
	}
	return name, append(arguments[:start:start], arguments[end:]...), true
}

// isJSONSpace tells whether c is a byte JSON allows between two tokens.
func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// resultBytes keys the place a tool handler leaves the bytes of a server's result in the context of
// its call, for keepResultBytes to hand them to the harness as they are.
type resultBytes struct{}

// keepResult leaves the bytes of a server's result for the middleware of the call, which writes
// them as they are; the result the handler returns is then dropped. Through the result type of the
// library instead, a result would lose what that type does not know: unknown fields at every
// level, the order of its keys, numbers passed through float64, and a content type it does not
// know, which fails its decoding altogether.
func keepResult(ctx context.Context, result json.RawMessage) {
	if kept, ok := ctx.Value(resultBytes{}).(*json.RawMessage); ok {
		*kept = result
	}
}

// keepResultBytes is the middleware handing the harness the bytes of the result a server answered,
// in place of the result its handler returned (see keepResult): the library writes a result of a
// type of its own as it is, where it would rewrite one of its own type. A handler that left no
// bytes (rat answering the call itself) keeps its result.
func keepResultBytes(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method != "tools/call" {
			return next(ctx, method, req)
		}
		var kept json.RawMessage
		result, err := next(context.WithValue(ctx, resultBytes{}, &kept), method, req)
		if err == nil && kept != nil {
			return &rawResult{raw: kept}, nil
		}
		return result, err
	}
}

// rawResult is the result a server answered, written to the harness as it is: compacted, always,
// and nothing else of it changed, whatever fields it holds and whatever the protocol version the
// harness negotiated. The compaction is not done by rat's own code: the encoder of encoding/json
// does it to every output of a MarshalJSON, and MarshalJSON here hands the bytes back untouched.
type rawResult struct {
	mcp.ResultBase
	raw json.RawMessage
}

func (r *rawResult) MarshalJSON() ([]byte, error) {
	return r.raw, nil
}

// nopWriteCloser is the writer of the harness as a closer, which the transport of the library
// takes: rat never closes the output it was handed, its caller owning it.
type nopWriteCloser struct {
	io.Writer
}

func (nopWriteCloser) Close() error {
	return nil
}

// shown returns value as a text of rat writes it: as is when it is clean (valid UTF-8, every rune
// one strconv.IsPrint accepts, the space included), quoted as strconv.Quote quotes it otherwise.
// Every value rat writes inside a line or a sentence of its own and did not write itself goes
// through it: the version a server tells, the message of an error it answered, the sentence saying
// why it did not answer, the error a bundle gave. Unquoted, a line end in such a value writes
// lines that read as rat's own (the block of another server), and an escape sequence reaches a
// terminal of the human reading the logs.
//
// Quoted rather than refused: the value stays exact, to be looked for where it came from. Clean is
// stricter than free of control characters: a bidirectional or zero-width mark, or a no-break
// space, misleads a reader as much. The instructions a server gives list_servers are not written
// this way: every line of them is indented instead.
func shown(value string) string {
	if utf8.ValidString(value) && !strings.ContainsFunc(value, func(r rune) bool { return !strconv.IsPrint(r) }) {
		return value
	}
	return strconv.Quote(value)
}

// sdkLogger returns the logger of the MCP library: its own lines are noise next to rat's, which
// tell what a harness and a server did, so they are kept to its warnings and errors unless rat
// logs at debug level.
func sdkLogger(logger *slog.Logger) *slog.Logger {
	if logger.Enabled(context.Background(), slog.LevelDebug) {
		return logger
	}
	return slog.New(minLevel{Handler: logger.Handler(), min: slog.LevelWarn})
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
