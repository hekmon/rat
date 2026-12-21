package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hekmon/rat/cmd/ratd/tools"
	"github.com/hekmon/rat/internal/servers"
	"github.com/hekmon/rat/internal/version"
	"github.com/hekmon/rat/mtls"
)

// aServer is a server of a servers file in a test: its name, the address of its ratd and the
// client directory to present to it.
type aServer struct {
	name, address, bundle string
}

// newServer starts a fake ratd of its own bundle, answering handler, and returns the server a
// servers file names it by, with the client directory of alice.
func newServer(t *testing.T, name string, handler http.Handler) aServer {
	t.Helper()
	bundle := newBundle(t)
	return aServer{name: name, address: fakeRatd(t, bundle, handler, nil), bundle: mtls.ClientDir(bundle, "alice")}
}

// serversFile writes a file naming the servers, in a directory of the test, and returns its path.
func serversFile(t *testing.T, list ...aServer) string {
	t.Helper()
	var content strings.Builder
	for _, s := range list {
		fmt.Fprintf(&content, "[servers.%s]\naddress = %q\nbundle = %q\n", s.name, s.address, s.bundle)
	}
	file := filepath.Join(t.TempDir(), "servers.toml")
	if err := os.WriteFile(file, []byte(content.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// startBridge runs rat on the servers file at path, logging from level, until the test ends,
// without the file transfers: it serves the ten tools of the bridge alone (see
// startBridgeTransfers for the twelve).
func startBridge(t *testing.T, path string, level slog.Level) *ratProcess {
	t.Helper()
	return startBridgeTransfers(t, path, level, "")
}

// startBridgeTransfers is startBridge offering the file transfers between transfersDir and the
// server each of their calls names, unless it is empty.
func startBridgeTransfers(t *testing.T, path string, level slog.Level, transfersDir string) *ratProcess {
	t.Helper()
	return startProcess(t, level, func(ctx context.Context, logger *slog.Logger, stdin io.Reader,
		stdout io.Writer) error {
		return runServers(ctx, logger, path, transfersDir, stdin, stdout)
	})
}

// sentRequest is what a test reads of a request of rat.
type sentRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		Meta      map[string]json.RawMessage `json:"_meta"`
		Name      string                     `json:"name"`
		Arguments json.RawMessage            `json:"arguments"`
	} `json:"params"`
}

// answers returns a handler answering every request of rat with what reply gives for it: a result
// as raw JSON, or, when failure is not empty, a JSON-RPC error carrying it as its message.
func answers(reply func(sentRequest) (result, failure string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var message sentRequest
		if err := json.NewDecoder(req.Body).Decode(&message); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		result, failure := reply(message)
		w.Header().Set("Content-Type", "application/json")
		if failure != "" {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":%s}}`, message.ID,
				quoted(failure))
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, message.ID, result)
	})
}

// answersResult returns a handler answering every request of rat with result, raw JSON.
func answersResult(result string) http.Handler {
	return answers(func(sentRequest) (string, string) { return result, "" })
}

// discoverResult is the result a server answers server/discover with, telling the version and the
// instructions given; an empty version is a server telling nothing of itself.
func discoverResult(version, instructions string) string {
	info := ""
	if version != "" {
		info = fmt.Sprintf(`"_meta":{%s:{"name":"ratd","version":%s}},`, quoted(metaServerInfo), quoted(version))
	}
	return fmt.Sprintf(`{%s"instructions":%s}`, info, quoted(instructions))
}

// aCall returns the line of a tools/call, as a harness of the newest protocol version sends it:
// its version and its capabilities in _meta, with no handshake before.
func aCall(id int, tool, arguments string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"_meta":{%s:"%s",%s:{}},`+
		`"name":%s,"arguments":%s}}`, id, quoted(metaProtocolVersion), bridgeProtocol,
		quoted(metaClientCapabilities), quoted(tool), arguments)
}

// resultOf returns the raw result of a response of rat, failing when it holds none.
func resultOf(t *testing.T, answer string) string {
	t.Helper()
	var response struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(answer), &response); err != nil || response.Result == nil {
		t.Fatalf("expected a result, got %s: %v", answer, err)
	}
	return string(response.Result)
}

// textOf returns the text and the error flag of the tool result of a response of rat.
func textOf(t *testing.T, answer string) (string, bool) {
	t.Helper()
	var response struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(answer), &response); err != nil || len(response.Result.Content) != 1 {
		t.Fatalf("expected one content in %s: %v", answer, err)
	}
	return response.Result.Content[0].Text, response.Result.IsError
}

// TestBridgeFlagsOfTheModes guards which flags start which mode: rat starts with --servers, or
// with --server and --bundle, either of them with --transfers-dir, and refuses to start for
// anything else, with an error of its own naming the flags, or the one of the command line library
// for a flag given twice.
func TestBridgeFlagsOfTheModes(t *testing.T) {
	bundle := newBundle(t)
	alice := mtls.ClientDir(bundle, "alice")
	file := serversFile(t, aServer{name: "one", address: "127.0.0.1:1", bundle: alice})
	start := func(args ...string) error {
		var out strings.Builder
		cmd := command(strings.NewReader(""), &out, &out)
		cmd.Writer = &out
		cmd.ErrWriter = &out
		return cmd.Run(context.Background(), append([]string{"rat"}, args...))
	}
	for _, args := range [][]string{
		{"--servers", file},
		{"--server", "127.0.0.1:1", "--bundle", alice},
		// the transfers go with either mode: with a file naming several servers, each of their calls
		// names the server it copies to or from
		{"--servers", file, "--transfers-dir", t.TempDir()},
		{"--server", "127.0.0.1:1", "--bundle", alice, "--transfers-dir", t.TempDir()},
	} {
		if err := start(args...); err != nil {
			t.Errorf("%v: expected rat to start, got %v", args, err)
		}
	}
	for _, args := range [][]string{
		{"--servers", file, "--server", "127.0.0.1:1"},
		{"--servers", file, "--bundle", alice},
		{"--server", "127.0.0.1:1"},
		{"--bundle", alice},
		{},
		{"--transfers-dir", t.TempDir()},
	} {
		err := start(args...)
		if err == nil || !strings.Contains(err.Error(), "--") {
			t.Errorf("%v: expected an error naming the flags, got %v", args, err)
		}
	}
	for _, args := range [][]string{
		{"--servers", file, "--servers", file},
		{"--server", "127.0.0.1:1", "--server", "127.0.0.1:2", "--bundle", alice},
		{"--server", "127.0.0.1:1", "--bundle", alice, "--bundle", alice},
	} {
		if err := start(args...); err == nil || !strings.Contains(err.Error(), "can't duplicate this flag") {
			t.Errorf("%v: expected the repeated flag refused, got %v", args, err)
		}
	}
}

// TestBridgeEmptyServersPath guards that --servers given an empty value is the file mode all the
// same: which mode rat is in is what the flags on the command line say, not what their values
// hold, so an empty path is a path no file is at, refused by the reader of the file, with a
// transfers directory as without one, the file being read before the directory is checked. Read
// from the value instead, rat would take an empty path for the single mode, where neither --server
// nor --bundle was given.
func TestBridgeEmptyServersPath(t *testing.T) {
	start := func(args ...string) error {
		var out strings.Builder
		cmd := command(strings.NewReader(""), &out, &out)
		cmd.Writer = &out
		cmd.ErrWriter = &out
		return cmd.Run(context.Background(), append([]string{"rat"}, args...))
	}
	if err := start("--servers", ""); err == nil || !strings.Contains(err.Error(), servers.ErrRead.Error()) {
		t.Errorf("an empty path: expected the error of the reader, got %v", err)
	}
	if err := start("--servers", "", "--transfers-dir", t.TempDir()); err == nil ||
		!strings.Contains(err.Error(), servers.ErrRead.Error()) {
		t.Errorf("an empty path with the transfers: expected the error of the reader, got %v", err)
	}
}

// TestBridgeWrongFile guards that a file that does not name servers as expected refuses the
// start, with the error of the reader, and that nothing is served.
func TestBridgeWrongFile(t *testing.T) {
	for _, content := range []string{"", "[servers]\n", "[servers.a]\naddress = 1\n", "oops\n"} {
		file := filepath.Join(t.TempDir(), "servers.toml")
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		err := runServers(context.Background(), slog.New(slog.DiscardHandler), file, "", strings.NewReader(aCall(1,
			tools.ListWindows, `{"server":"a"}`)+"\n"), io.Discard)
		if err == nil || (!strings.Contains(err.Error(), servers.ErrContent.Error()) &&
			!strings.Contains(err.Error(), servers.ErrSyntax.Error())) {
			t.Errorf("%q: expected the error of the reader, got %v", content, err)
		}
	}
	missing := filepath.Join(t.TempDir(), "missing.toml")
	if err := runServers(context.Background(), slog.New(slog.DiscardHandler), missing, "", strings.NewReader(""),
		io.Discard); err == nil || !strings.Contains(err.Error(), servers.ErrRead.Error()) {
		t.Errorf("a missing file: expected the error of the reader, got %v", err)
	}
}

// TestBridgeNotLoaded guards that rat starts and serves its tools when the bundle of a server did
// not load, telling so on stderr, and that it starts when none of them loaded.
func TestBridgeNotLoaded(t *testing.T) {
	good := newServer(t, "good", answersResult(discoverResult(version.Module(), "")))
	bundle := newBundle(t)
	broken := aServer{name: "broken", address: "127.0.0.1:1", bundle: filepath.Join(t.TempDir(), "gone")}
	// the directory of the server in place of a client's: a client presents a client certificate
	wrongRole := aServer{name: "role", address: "127.0.0.1:2", bundle: mtls.ServerDir(bundle)}
	for _, tc := range []struct {
		name string
		list []aServer
	}{
		{"one loaded", []aServer{good, broken, wrongRole}},
		{"none loaded", []aServer{broken, wrongRole}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := startBridge(t, serversFile(t, tc.list...), slog.LevelInfo)
			answer := p.exchange(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{`+
				quoted(metaProtocolVersion)+`:"`+bridgeProtocol+`",`+quoted(metaClientCapabilities)+`:{}}}}`)
			var response struct {
				Result struct {
					Tools []struct {
						Name string `json:"name"`
					} `json:"tools"`
				} `json:"result"`
			}
			if err := json.Unmarshal([]byte(answer), &response); err != nil || len(response.Result.Tools) != 10 {
				t.Errorf("expected ten tools served, got %s: %v", answer, err)
			}
			for _, s := range []aServer{broken, wrongRole} {
				line := fmt.Sprintf("server not loaded\" name=%s address=%s error=", s.name, s.address)
				if !strings.Contains(p.logs.String(), line) {
					t.Errorf("expected %q on stderr:\n%s", line, p.logs)
				}
			}
			if strings.Contains(p.logs.String(), "name=good") && !strings.Contains(p.logs.String(),
				"server loaded\" name=good") {
				t.Errorf("expected the server loaded told apart:\n%s", p.logs)
			}
		})
	}
}

// TestBridgeNoRequestBeforeAMessage guards that rat reaches no server, and fetches no CRL, before
// the first message it answers, so that a server or a PKI briefly down does not fail the startup
// of the harness.
func TestBridgeNoRequestBeforeAMessage(t *testing.T) {
	var requests atomic.Int64
	counting := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		answersResult(discoverResult(version.Module(), "")).ServeHTTP(w, req)
	})
	p := startBridge(t, serversFile(t, newServer(t, "one", counting)), slog.LevelInfo)
	// long enough for a request sent when starting to arrive
	time.Sleep(300 * time.Millisecond)
	if got := requests.Load(); got != 0 {
		t.Errorf("expected no request before the first message, got %d", got)
	}
	if !strings.Contains(p.logs.String(), "msg=relaying") {
		t.Fatalf("expected rat started:\n%s", p.logs)
	}
	if _, isError := textOf(t, p.exchange(t, aCall(1, tools.ListServers, `{}`))); isError {
		t.Errorf("expected list_servers answered:\n%s", p.logs)
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("expected one request for the first call, got %d", got)
	}
	if strings.Contains(p.logs.String(), "CRL fetched") {
		t.Errorf("expected no CRL fetched:\n%s", p.logs)
	}
}

// TestBridgeHandshake guards that rat answers initialize itself, for every version its library
// negotiates, and server/discover, telling its own name and version, the instructions of the
// bridge, and tools alone among its capabilities, with no notification of a changing tool list.
func TestBridgeHandshake(t *testing.T) {
	for _, protocol := range []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25", ""} {
		t.Run("protocol "+protocol, func(t *testing.T) {
			// a rat of its own per version: closing a session closes the pipes it speaks over
			p := startBridge(t, serversFile(t, newServer(t, "one", answersResult(`{}`))), slog.LevelInfo)
			session := connectHarness(t, p, protocol)
			result := session.InitializeResult()
			if result.ServerInfo == nil || result.ServerInfo.Name != "rat" ||
				result.ServerInfo.Version != version.Module() {
				t.Errorf("expected rat %s, got %+v", version.Module(), result.ServerInfo)
			}
			if result.Instructions != bridgeInstructions {
				t.Errorf("expected the instructions of the bridge, got %q", result.Instructions)
			}
			capabilities := result.Capabilities
			if capabilities == nil || capabilities.Tools == nil || capabilities.Tools.ListChanged ||
				capabilities.Logging != nil || capabilities.Prompts != nil || capabilities.Resources != nil ||
				capabilities.Completions != nil {
				t.Errorf("expected tools alone, with no listChanged, got %+v", capabilities)
			}
		})
	}
}

// TestBridgeToolList guards the tool list as served: ten tools, sorted by name, each with the
// name, the description, the annotations and the input schema of the definitions of the bridge,
// the argument naming the server among them, in the bytes rat writes.
func TestBridgeToolList(t *testing.T) {
	names := []string{"one", "two"}
	p := startBridge(t, serversFile(t, aServer{name: "one", address: "127.0.0.1:1", bundle: "gone"},
		aServer{name: "two", address: "127.0.0.1:2", bundle: "gone"}), slog.LevelInfo)
	var response struct {
		Result struct {
			Tools json.RawMessage `json:"tools"`
		} `json:"result"`
	}
	answer := p.exchange(t, aList(1))
	if err := json.Unmarshal([]byte(answer), &response); err != nil {
		t.Fatalf("%s: %v", answer, err)
	}
	definitions, err := tools.BridgeDefinitions(names)
	if err != nil {
		t.Fatal(err)
	}
	if got, expected := string(response.Result.Tools), mustJSON(t, definitions); got != expected {
		t.Errorf("expected the tools\n%s\ngot\n%s", expected, got)
	}
	var listed []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(response.Result.Tools, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 10 {
		t.Errorf("expected ten tools, got %d", len(listed))
	}
	for i, tool := range listed {
		if i > 0 && tool.Name <= listed[i-1].Name {
			t.Errorf("expected the tools sorted by name, got %s after %s", tool.Name, listed[i-1].Name)
		}
	}
}

// aList returns the line of a tools/list, as a harness of the newest protocol version sends it.
func aList(id int) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/list","params":{"_meta":{%s:"%s",%s:{}}}}`, id,
		quoted(metaProtocolVersion), bridgeProtocol, quoted(metaClientCapabilities))
}

// mustJSON returns the JSON of value, as the MCP library writes it: & < > as they are, which
// json.Marshal escapes.
func mustJSON(t *testing.T, value any) string {
	t.Helper()
	var out strings.Builder
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(out.String(), "\n")
}

// TestBridgeToolListSame guards that the tool list is the same bytes whatever the servers answer,
// so that an agent's tools never come and go with a server down or of another version.
func TestBridgeToolListSame(t *testing.T) {
	answering := newServer(t, "one", answersResult(discoverResult(version.Module(), "")))
	unreachable := aServer{name: "one", address: "127.0.0.1:1", bundle: answering.bundle}
	notLoaded := aServer{name: "one", address: answering.address, bundle: filepath.Join(t.TempDir(), "gone")}
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{` + quoted(metaProtocolVersion) +
		`:"` + bridgeProtocol + `",` + quoted(metaClientCapabilities) + `:{}}}}`
	answers := make([]string, 0, 3)
	for _, s := range []aServer{answering, unreachable, notLoaded} {
		p := startBridge(t, serversFile(t, s), slog.LevelInfo)
		answers = append(answers, p.exchange(t, list))
	}
	for i, answer := range answers {
		if answer != answers[0] {
			t.Errorf("case %d: expected the same bytes as\n%s\ngot\n%s", i, answers[0], answer)
		}
	}
}

// TestRelayToolListOfOneServer guards that in the single mode the tool list is the one ratd
// answers, with no server argument and no list_servers.
func TestRelayToolListOfOneServer(t *testing.T) {
	bundle := newBundle(t)
	p := startRat(t, bundle, fakeRatd(t, bundle, newMCPServer().handler, nil), slog.LevelInfo)
	session := connectHarness(t, p, "")
	// bounded as an exchange is: relayed to ratd, the list is answered by it, and a list never
	// answered must tell so rather than leave the test waiting
	ctx, cancel := context.WithTimeout(context.Background(), exchangeBound)
	defer cancel()
	result, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("expected the tool list of ratd: %v\n%s", err, p.logs)
	}
	for _, tool := range result.Tools {
		if tool.Name == tools.ListServers {
			t.Errorf("the single mode serves %s", tools.ListServers)
		}
		if strings.Contains(mustJSON(t, tool.InputSchema), `"`+tools.ServerArgument+`"`) {
			t.Errorf("%s: the single mode names a server in its schema: %s", tool.Name,
				mustJSON(t, tool.InputSchema))
		}
	}
	// the tools of the fake ratd, which rat did not list itself
	if len(result.Tools) != 2 {
		t.Errorf("expected the tools of ratd, got %d", len(result.Tools))
	}
}

// TestBridgeCall guards that a call naming a loaded server is sent to it as a request of rat,
// presenting that server's own client certificate, with the headers and the _meta of the protocol
// version rat writes, and the arguments of the call as they arrived with the member naming the
// server removed, every other byte of them unchanged.
func TestBridgeCall(t *testing.T) {
	var mu sync.Mutex
	presented := map[string]string{}
	record := func(name string, next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			mu.Lock()
			presented[name] = req.TLS.PeerCertificates[0].SerialNumber.String()
			mu.Unlock()
			next.ServeHTTP(w, req)
		})
	}
	first := &recorder{handler: answersResult(`{"content":[{"type":"text","text":"done"}]}`)}
	second := &recorder{handler: answersResult(`{"content":[{"type":"text","text":"done"}]}`)}
	one := newServer(t, "one", record("one", first))
	two := newServer(t, "two", record("two", second))
	p := startBridge(t, serversFile(t, one, two), slog.LevelInfo)
	// the spaces of the agent, an escape, the characters JSON may escape, the member removed last
	arguments := `{  "window" : "main" ,  "text":"a & b <c> \u00e9" ,  "enter":true , "server":"one"  }`
	if text, isError := textOf(t, p.exchange(t, aCall(1, tools.SendText, arguments))); isError || text != "done" {
		t.Fatalf("expected the call answered, got %q, %v\n%s", text, isError, p.logs)
	}
	sent := first.last("tools/call")
	for header, expected := range map[string]string{
		"Content-Type":         "application/json",
		"Accept":               "application/json, text/event-stream",
		"Mcp-Protocol-Version": bridgeProtocol,
		"Mcp-Method":           "tools/call",
		"Mcp-Name":             tools.SendText,
	} {
		if got := sent.header.Get(header); got != expected {
			t.Errorf("%s: expected %q, got %q", header, expected, got)
		}
	}
	var request sentRequest
	if err := json.Unmarshal(sent.body, &request); err != nil {
		t.Fatalf("%s: %v", sent.body, err)
	}
	if string(request.Params.Meta[metaProtocolVersion]) != `"`+bridgeProtocol+`"` ||
		string(request.Params.Meta[metaClientCapabilities]) != `{}` {
		t.Errorf("expected the version and the capabilities in _meta, got %v", request.Params.Meta)
	}
	if request.Method != "tools/call" || request.Params.Name != tools.SendText {
		t.Errorf("expected a call of %s, got %+v", tools.SendText, request)
	}
	expected := `{  "window" : "main" ,  "text":"a & b <c> \u00e9" ,  "enter":true   }`
	if got := string(request.Params.Arguments); got != expected {
		t.Errorf("expected the arguments %s, got %s", expected, got)
	}
	// each server gets the certificate of its own bundle
	for _, s := range []aServer{one, two} {
		if s.name == "two" {
			if _, isError := textOf(t, p.exchange(t, aCall(2, tools.ListWindows, `{"server":"two"}`))); isError {
				t.Fatalf("expected the call to the second server answered\n%s", p.logs)
			}
		}
		side, err := mtls.Load(s.bundle)
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		got := presented[s.name]
		mu.Unlock()
		if want := side.Certificate.Leaf.SerialNumber.String(); got != want {
			t.Errorf("%s: expected the certificate %s presented, got %s", s.name, want, got)
		}
	}
}

// TestBridgeCallArguments guards every place the member naming the server can hold in the
// arguments of a call: removed wherever it is, every other byte of them left as it arrived.
func TestBridgeCallArguments(t *testing.T) {
	rec := &recorder{handler: answersResult(`{"content":[{"type":"text","text":"done"}]}`)}
	p := startBridge(t, serversFile(t, newServer(t, "one", rec)), slog.LevelInfo)
	for i, tc := range []struct{ arguments, expected string }{
		{`{"server":"one"}`, `{}`},
		{`{ "server" : "one" }`, `{  }`},
		{`{"server":"one","window":"main"}`, `{"window":"main"}`},
		{`{ "server":"one" , "window":"main" }`, `{  "window":"main" }`},
		{`{"window":"main","server":"one"}`, `{"window":"main"}`},
		{`{"window":"main","server":"one","scrollback_rows":2}`, `{"window":"main","scrollback_rows":2}`},
		{`{"window":"main"` + "\n" + `,"server":"one"}`, `{"window":"main"` + "\n" + `}`},
	} {
		if _, isError := textOf(t, p.exchange(t, aCall(i+1, tools.ReadWindow, tc.arguments))); isError {
			t.Fatalf("%s: expected the call answered\n%s", tc.arguments, p.logs)
		}
		var request sentRequest
		if err := json.Unmarshal(rec.last("tools/call").body, &request); err != nil {
			t.Fatal(err)
		}
		if got := string(request.Params.Arguments); got != tc.expected {
			t.Errorf("%s: expected %s, got %s", tc.arguments, tc.expected, got)
		}
	}
}

// TestBridgeCallBound guards the bound of a call: it is bounded as a call of the relay is, and a
// call of wait_window gets what it waits on top of it.
func TestBridgeCallBound(t *testing.T) {
	timeout := requestTimeout
	requestTimeout = 300 * time.Millisecond
	t.Cleanup(func() { requestTimeout = timeout })
	late := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		time.Sleep(600 * time.Millisecond)
		answersResult(`{"content":[{"type":"text","text":"late"}]}`).ServeHTTP(w, req)
	})
	p := startBridge(t, serversFile(t, newServer(t, "one", late)), slog.LevelInfo)
	wait := `{"window":"main","max_seconds":1,"server":"one"}`
	if text, isError := textOf(t, p.exchange(t, aCall(1, tools.WaitWindow, wait))); isError || text != "late" {
		t.Errorf("expected the late answer to a wait relayed, got %q, %v", text, isError)
	}
	text, isError := textOf(t, p.exchange(t, aCall(2, tools.ListWindows, `{"server":"one"}`)))
	if !isError || !strings.Contains(text, "did not answer within 300ms") {
		t.Errorf("expected another call answered as late to fail, got %q, %v", text, isError)
	}
}

// TestBridgeResultBytes guards that what reaches the harness is the bytes of the result of the
// server, whatever fields they hold, where the result type of the library would drop what it does
// not know, reorder its keys and pass its numbers through float64. A result spread over lines
// reaches it compacted: the whitespace between its values is removed (line ends, indentation,
// the space after a colon), the space inside its strings kept.
func TestBridgeResultBytes(t *testing.T) {
	result := `{"isError":true,"_meta":{"z":1,"a":2},"content":[{"type":"text","text":"a & b <c> é","extra":"kept"},` +
		`{"type":"video","data":"AA"}],"structuredContent":{"b":9007199254740993,"a":"x<y"},"unknown":{"k":"v"},` +
		`"resultType":"complete"}`
	p := startBridge(t, serversFile(t, newServer(t, "one", answersResult(result))), slog.LevelInfo)
	if got := resultOf(t, p.exchange(t, aCall(1, tools.ListWindows, `{"server":"one"}`))); got != result {
		t.Errorf("expected the bytes of the result\n%s\ngot\n%s", result, got)
	}
	// spread over lines: compacted, the whitespace between the values removed, not the one inside
	spread := "{\n  \"content\": [\n    {\"type\": \"text\", \"text\": \"over lines\"}\n  ]\n}"
	p = startBridge(t, serversFile(t, newServer(t, "two", answersResult(spread))), slog.LevelInfo)
	expected := `{"content":[{"type":"text","text":"over lines"}]}`
	if got := resultOf(t, p.exchange(t, aCall(1, tools.ListWindows, `{"server":"two"}`))); got != expected {
		t.Errorf("expected %s, got %s", expected, got)
	}
}

// TestBridgeAnsweredByRat guards that rat answers a call itself, in a tool result marked as an
// error and never a protocol error, when the call names no server of the file, names one that did
// not load, names one it could not reach, or when that server refused the call.
func TestBridgeAnsweredByRat(t *testing.T) {
	refusing := newServer(t, "refusing", answers(func(sentRequest) (string, string) {
		return "", "unknown tool \"list_windows\""
	}))
	notLoaded := aServer{name: "gone", address: "127.0.0.1:1", bundle: filepath.Join(t.TempDir(), "nothing")}
	unreachable := aServer{name: "down", address: "127.0.0.1:1", bundle: refusing.bundle}
	p := startBridge(t, serversFile(t, refusing, notLoaded, unreachable), slog.LevelInfo)
	names := "down, gone, refusing"
	for i, tc := range []struct{ arguments, expected string }{
		{`{}`, fmt.Sprintf(noServerText, names)},
		{`{"window":"main"}`, fmt.Sprintf(noServerText, names)},
		{`{"server":2}`, fmt.Sprintf(noServerText, names)},
		{`{"server":null}`, fmt.Sprintf(noServerText, names)},
		{`{"server":"refusing","server":"down"}`, fmt.Sprintf(noServerText, names)},
		{`[1]`, fmt.Sprintf(noServerText, names)},
		{`{"server":"nowhere"}`, fmt.Sprintf(unknownServerText, `"nowhere"`, names)},
		{`{"server":"refusing"}`, fmt.Sprintf(refusedText, `"refusing"`, `unknown tool "list_windows"`)},
	} {
		text, isError := textOf(t, p.exchange(t, aCall(i+1, tools.ListWindows, tc.arguments)))
		if !isError || text != tc.expected {
			t.Errorf("%s:\nexpected %q\n     got %q (error %v)", tc.arguments, tc.expected, text, isError)
		}
	}
	text, isError := textOf(t, p.exchange(t, aCall(100, tools.ListWindows, `{"server":"gone"}`)))
	if !isError || !strings.HasPrefix(text, `The server "gone" was not loaded when this bridge started: `) ||
		!strings.HasSuffix(text, ". Nothing runs on it until whoever runs this bridge fixes it and starts it again.") {
		t.Errorf("not loaded: got %q (error %v)", text, isError)
	}
	text, isError = textOf(t, p.exchange(t, aCall(101, tools.ListWindows, `{"server":"down"}`)))
	if expected := fmt.Sprintf(unreachableText, `"down"`,
		"ratd unreachable at 127.0.0.1:1: connection refused"); !isError || text != expected {
		t.Errorf("unreachable:\nexpected %q\n     got %q (error %v)", expected, text, isError)
	}
}

// TestBridgeCallCanceled guards that a call the harness cancels ends the request carrying it, and
// that the harness gets a tool result marked as an error telling the call was canceled and that
// what the server had already done stands.
func TestBridgeCallCanceled(t *testing.T) {
	cut := make(chan struct{}, 1)
	holding := http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		<-req.Context().Done()
		select {
		case cut <- struct{}{}:
		default:
		}
	})
	p := startBridge(t, serversFile(t, newServer(t, "one", holding)), slog.LevelInfo)
	p.write(t, aCall(1, tools.ListWindows, `{"server":"one"}`))
	// the request reached the server
	time.Sleep(300 * time.Millisecond)
	p.write(t, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	answer := p.answer(t, "the canceled call")
	if text, isError := textOf(t, answer); !isError || text != callCanceledText {
		t.Errorf("expected %q, got %q (error %v)", callCanceledText, text, isError)
	}
	select {
	case <-cut:
	case <-time.After(5 * time.Second):
		t.Error("the request to the server was not ended")
	}
}

// TestBridgeCallsOfTwoServers guards that a call to one server does not wait for a call to
// another, the second answered first when the first server holds its answer.
func TestBridgeCallsOfTwoServers(t *testing.T) {
	holding := make(chan struct{})
	// released whatever the test does, and once: a server left holding its answer keeps the fake
	// ratd of the test from closing, so a failure before the release below would end the test
	// hanging in its own cleanup rather than on its message. Deferred, not a cleanup: a cleanup
	// would run after the one closing that fake ratd, registered when it was started
	release := sync.OnceFunc(func() { close(holding) })
	defer release()
	slow := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case <-holding:
		case <-req.Context().Done():
			return
		}
		answersResult(`{"content":[{"type":"text","text":"slow"}]}`).ServeHTTP(w, req)
	})
	p := startBridge(t, serversFile(t, newServer(t, "slow", slow),
		newServer(t, "quick", answersResult(`{"content":[{"type":"text","text":"quick"}]}`))), slog.LevelInfo)
	p.write(t, aCall(1, tools.ListWindows, `{"server":"slow"}`))
	// the first call reached its server, which holds its answer
	time.Sleep(300 * time.Millisecond)
	p.write(t, aCall(2, tools.ListWindows, `{"server":"quick"}`))
	if text, _ := textOf(t, p.answer(t, "the call to the quick server")); text != "quick" {
		t.Errorf("expected the second call answered first, got %q", text)
	}
	// the first call answered too, so that rat has nothing left to write when it stops
	release()
	if text, _ := textOf(t, p.answer(t, "the call to the slow server")); text != "slow" {
		t.Errorf("expected the first call answered after it, got %q", text)
	}
}

// TestBridgeListServers guards that list_servers returns the block of each server of the file, in
// the order of the names, one empty line between two blocks, a line end after the last, and the
// instructions a server gave indented by two spaces.
func TestBridgeListServers(t *testing.T) {
	mine := version.Module()
	one := newServer(t, "one", answersResult(discoverResult(mine, "the first machine.\nits second line.")))
	two := newServer(t, "two", answersResult(discoverResult(mine, "the second machine.")))
	p := startBridge(t, serversFile(t, two, one), slog.LevelInfo)
	text, isError := textOf(t, p.exchange(t, aCall(1, tools.ListServers, `{}`)))
	expected := "one: answers.\n  the first machine.\n  its second line.\n\ntwo: answers.\n  the second machine.\n"
	if isError || text != expected {
		t.Errorf("expected\n%q\ngot\n%q (error %v)", expected, text, isError)
	}
}

// TestBridgeListServersLines guards that the first line of the block of a server tells its state,
// one line per state it can be in.
func TestBridgeListServersLines(t *testing.T) {
	mine := version.Module()
	same := newServer(t, "same", answersResult(discoverResult(mine, "")))
	other := newServer(t, "other", answersResult(discoverResult("v0.1.0", "")))
	anonymous := newServer(t, "anonymous", answersResult(discoverResult("", "")))
	silent := aServer{name: "silent", address: "127.0.0.1:1", bundle: same.bundle}
	notLoaded := aServer{name: "gone", address: "127.0.0.1:2", bundle: filepath.Join(t.TempDir(), "nothing")}
	p := startBridge(t, serversFile(t, same, other, anonymous, silent, notLoaded), slog.LevelInfo)
	text, _ := textOf(t, p.exchange(t, aCall(1, tools.ListServers, `{}`)))
	blocks := strings.Split(strings.TrimSuffix(text, "\n"), "\n\n")
	expected := []string{
		"anonymous: answers, but tells nothing of itself: its answer carries no server information.",
		fmt.Sprintf("gone: not loaded when this bridge started. bundle: %s", ""),
		fmt.Sprintf("other: answers. It runs rat %s where this bridge is %s: some tools may differ.", "v0.1.0", mine),
		"same: answers.",
		"silent: does not answer. ratd unreachable at 127.0.0.1:1: connection refused",
	}
	if len(blocks) != len(expected) {
		t.Fatalf("expected %d blocks, got %q", len(expected), text)
	}
	for i, block := range blocks {
		if i == 1 {
			if !strings.HasPrefix(block, "gone: not loaded when this bridge started. ") {
				t.Errorf("block %d: expected the server not loaded, got %q", i, block)
			}
			continue
		}
		if block != expected[i] {
			t.Errorf("block %d:\nexpected %q\n     got %q", i, expected[i], block)
		}
	}
}

// TestBridgeListServersKeepsNothing guards that list_servers asks every server at the same time,
// each time it is called, and keeps nothing of what it got, so that a server repaired is told as
// answering by the next call.
func TestBridgeListServersKeepsNothing(t *testing.T) {
	mine := version.Module()
	var answering atomic.Bool
	var inFlight, together atomic.Int64
	gate := func(w http.ResponseWriter, req *http.Request) {
		if count := inFlight.Add(1); count > together.Load() {
			together.Store(count)
		}
		defer inFlight.Add(-1)
		// long enough for the request of the other server to arrive while this one is held
		time.Sleep(200 * time.Millisecond)
		if !answering.Load() {
			req.Context().Done()
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		answersResult(discoverResult(mine, "")).ServeHTTP(w, req)
	}
	p := startBridge(t, serversFile(t, newServer(t, "one", http.HandlerFunc(gate)),
		newServer(t, "two", http.HandlerFunc(gate))), slog.LevelInfo)
	text, _ := textOf(t, p.exchange(t, aCall(1, tools.ListServers, `{}`)))
	if strings.Count(text, "does not answer") != 2 {
		t.Errorf("expected both servers telling they do not answer, got %q", text)
	}
	if got := together.Load(); got != 2 {
		t.Errorf("expected the two servers asked at the same time, got %d at most", got)
	}
	answering.Store(true)
	text, _ = textOf(t, p.exchange(t, aCall(2, tools.ListServers, `{}`)))
	if expected := "one: answers.\n\ntwo: answers.\n"; text != expected {
		t.Errorf("expected %q once they answer, got %q", expected, text)
	}
}

// TestBridgeListServersBound guards that list_servers bounds its request to each server by the
// bound of a call, and returns the blocks of every server whatever they do, telling a server that
// never answers as one that does not.
func TestBridgeListServersBound(t *testing.T) {
	timeout := requestTimeout
	requestTimeout = 300 * time.Millisecond
	t.Cleanup(func() { requestTimeout = timeout })
	stuck := http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		<-req.Context().Done()
	})
	p := startBridge(t, serversFile(t, newServer(t, "stuck", stuck),
		newServer(t, "quick", answersResult(discoverResult(version.Module(), "")))), slog.LevelInfo)
	start := time.Now()
	text, _ := textOf(t, p.exchange(t, aCall(1, tools.ListServers, `{}`)))
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("expected the blocks within the bound, took %s", took)
	}
	expected := "quick: answers.\n\nstuck: does not answer. ratd at " +
		"127.0.0.1:0 did not answer within 300ms\n"
	expected = strings.Replace(expected, "127.0.0.1:0", addressOf(t, text), 1)
	if text != expected {
		t.Errorf("expected\n%q\ngot\n%q", expected, text)
	}
}

// addressOf returns the address of the server the text of list_servers names as not answering, for
// a test whose servers listen on a port of the system's choosing.
func addressOf(t *testing.T, text string) string {
	t.Helper()
	_, after, found := strings.Cut(text, "ratd at ")
	address, _, _ := strings.Cut(after, " did not answer")
	if !found || address == "" {
		t.Fatalf("expected a server not answering in %q", text)
	}
	return address
}

// TestBridgeOutsideTexts guards that a value of a server that rat writes inside a line of its own
// is written as it is when it is clean, and quoted otherwise, so that none of them writes lines
// that read as rat's own, nor reaches a terminal as an escape sequence.
func TestBridgeOutsideTexts(t *testing.T) {
	// what a server can send inside a JSON string: invalid UTF-8 is not of them, the library writing
	// U+FFFD in its place, and reaches rat in the body of an answer that is not JSON-RPC instead
	for _, payload := range []string{"v\nsame: answers.\n  forged", "v\r  forged", "v\x1b[2Kw", "v\x00w",
		"v\u202ew"} {
		telling := newServer(t, "telling", answersResult(discoverResult(payload, "the instructions.")))
		refusing := newServer(t, "refusing", answers(func(sentRequest) (string, string) { return "", payload }))
		p := startBridge(t, serversFile(t, telling, refusing), slog.LevelInfo)
		text, _ := textOf(t, p.exchange(t, aCall(1, tools.ListServers, `{}`)))
		if !strings.Contains(text, strconv.Quote(payload)) {
			t.Errorf("%q: expected the version quoted in %q", payload, text)
		}
		if lines := strings.Count(text, "\n"); lines != 4 {
			t.Errorf("%q: expected four line ends in the two blocks, got %d: %q", payload, lines, text)
		}
		refusal, _ := textOf(t, p.exchange(t, aCall(2, tools.ListWindows, `{"server":"refusing"}`)))
		if !strings.Contains(refusal, strconv.Quote(payload)) {
			t.Errorf("%q: expected the message of the refusal quoted in %q", payload, refusal)
		}
	}
	// the sentence telling why a server did not answer, holding the first line of a body of its own
	for _, payload := range []string{"v\xff\xfew", "v\x1b[2Kw"} {
		body := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, payload+"\nanother line")
		})
		p := startBridge(t, serversFile(t, newServer(t, "answering", body)), slog.LevelInfo)
		text, _ := textOf(t, p.exchange(t, aCall(1, tools.ListServers, `{}`)))
		escaped := strconv.Quote(payload)
		if !strings.Contains(text, `. "ratd at `) || !strings.Contains(text, escaped[1:len(escaped)-1]) {
			t.Errorf("%q: expected the sentence quoted whole in %q", payload, text)
		}
		if lines := strings.Count(text, "\n"); lines != 1 {
			t.Errorf("%q: expected one line end, got %d: %q", payload, lines, text)
		}
	}
	// a clean value is written as it is
	clean := `a "b" \c é`
	p := startBridge(t, serversFile(t, newServer(t, "clean", answersResult(discoverResult(clean, "")))),
		slog.LevelInfo)
	text, _ := textOf(t, p.exchange(t, aCall(1, tools.ListServers, `{}`)))
	if !strings.Contains(text, "It runs rat "+clean+" where") {
		t.Errorf("expected the clean version as it is, got %q", text)
	}
}

// TestBridgeInstructionsOfARefusal guards that a server answering an error to the request of
// list_servers is told as one that tells nothing of itself: it answered, so it was reached, and its
// answer carries no server information.
func TestBridgeInstructionsOfARefusal(t *testing.T) {
	refusing := newServer(t, "refusing", answers(func(sentRequest) (string, string) {
		return "", `method not found: "server/discover"`
	}))
	p := startBridge(t, serversFile(t, refusing), slog.LevelInfo)
	text, _ := textOf(t, p.exchange(t, aCall(1, tools.ListServers, `{}`)))
	if expected := fmt.Sprintf(anonymousLine, "refusing") + "\n"; text != expected {
		t.Errorf("expected %q, got %q", expected, text)
	}
}

// TestBridgeStops guards that rat stops at the end of its input, as the relay does, telling why.
func TestBridgeStops(t *testing.T) {
	p := startBridge(t, serversFile(t, newServer(t, "one", answersResult(`{}`))), slog.LevelInfo)
	if _, isError := textOf(t, p.exchange(t, aCall(1, tools.ListServers, `{}`))); isError {
		t.Fatalf("expected list_servers answered\n%s", p.logs)
	}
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
	if !strings.Contains(p.logs.String(), `msg=stopped reason="end of input"`) {
		t.Errorf("expected the stop logged:\n%s", p.logs)
	}
}

// TestBridgeTexts guards the texts the bridge writes, word for word: the first line of each block
// of list_servers, what rat answers in place of calling a server, and its own instructions. The
// values filled in are written here as the names of what they stand for, so that a text reads
// with its parts in their places.
func TestBridgeTexts(t *testing.T) {
	for _, tc := range []struct{ got, expected string }{
		{fmt.Sprintf(answersLine, "NAME"), `NAME: answers.`},
		{fmt.Sprintf(answersVersionLine, "NAME", "VERSION", "OWN"), `NAME: answers. It runs rat VERSION where this bridge is OWN: some tools may differ.`},
		{fmt.Sprintf(anonymousLine, "NAME"), `NAME: answers, but tells nothing of itself: its answer carries no server information.`},
		{fmt.Sprintf(silentLine, "NAME", "WHY"), `NAME: does not answer. WHY`},
		{fmt.Sprintf(notLoadedLine, "NAME", "WHY"), `NAME: not loaded when this bridge started. WHY`},
		{fmt.Sprintf(noServerText, "NAMES"), `This call names no server. This bridge reaches NAMES: give one of them as the server argument. Call list_servers.`},
		{fmt.Sprintf(unknownServerText, "NAME", "NAMES"), `No server named NAME. This bridge reaches NAMES. Call list_servers.`},
		{fmt.Sprintf(notLoadedText, "NAME", "WHY"), `The server NAME was not loaded when this bridge started: WHY. Nothing runs on it until whoever runs this bridge fixes it and starts it again.`},
		{fmt.Sprintf(unreachableText, "NAME", "WHY"), `The server NAME could not be reached. WHY`},
		{fmt.Sprintf(refusedText, "NAME", "WHY"), `The server NAME refused the call: WHY. Call list_servers: it tells which version that server runs.`},
		{bridgeInstructions, `rat gives you persistent terminals on several machines: commands run there, not where you run. Each machine is a server, named in the configuration of this bridge, and every tool but list_servers takes a server argument naming the one it acts on. Call list_servers first: it names the servers, tells which answer, and gives for each what the ratd of that machine says of it: where commands run, how to tell whether a command finished, and what its terminals do with pasted text. Terminals persist across your restarts and across restarts of this bridge: list_windows on a server finds the windows you left there, and a window named main exists on each. Nothing is shared between servers: a window of one is not a window of another, and a file written on one is not on the others. To copy files without them entering your context, use a tool copying files by path if you have one.`},
		{callCanceledText, `This call was canceled. Whatever the server had already done stands: read the window to see.`},
	} {
		if tc.got != tc.expected {
			t.Errorf("expected %q\n     got %q", tc.expected, tc.got)
		}
	}
}

// TestSplitServer guards the member naming the server taken out of the arguments of a call: the
// name it holds, the arguments without it, and the cases rat answers as a call naming no server.
func TestSplitServer(t *testing.T) {
	for _, tc := range []struct {
		arguments, name, rest string
		found                 bool
	}{
		{`{"server":"one"}`, "one", `{}`, true},
		{`{"a":1,"server":"one"}`, "one", `{"a":1}`, true},
		{`{}`, "", "", false},
		{`{"a":1}`, "", "", false},
		{`{"server":1}`, "", "", false},
		{`{"server":["one"]}`, "", "", false},
		{`{"server":null}`, "", "", false},
		{`{"server":null,"a":1}`, "", "", false},
		{`{"server":"one","server":"two"}`, "", "", false},
		{`[1]`, "", "", false},
		{`null`, "", "", false},
		{``, "", "", false},
		{`{"server"`, "", "", false},
	} {
		name, rest, found := splitServer([]byte(tc.arguments))
		if found != tc.found || name != tc.name || (found && string(rest) != tc.rest) {
			t.Errorf("%s: expected %q, %s, %v, got %q, %s, %v", tc.arguments, tc.name, tc.rest, tc.found, name,
				rest, found)
		}
	}
}
