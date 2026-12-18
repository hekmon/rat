package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hekmon/rat/cmd/ratd/tools"
	"github.com/hekmon/rat/connect"
	"github.com/hekmon/rat/mtls"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The file transfers of rat with a file naming several servers: the tools served, which server a
// call reaches, and what two servers meeting in the one transfers directory are told. The
// transfers themselves are tested against ratd and against a fake ratd in transfers_test.go and
// the files beside it, one mode or the other making no difference to them; here the fake of those
// tests serves one ratd per server, so that a test can tell which server a transfer reached.

// fakeServer is one server of a test of the bridge's transfers: a fake ratd serving MCP and the
// transfer endpoints over a bundle of its own, the directory of its files, and what the servers
// file names it by.
type fakeServer struct {
	fake   *fakeTransfers
	remote string
	entry  aServer
	// bundle is the bundle it serves, whose client directory of alice its entry names
	bundle string
	// mu guards presented, the serial of the client certificate the server last saw: which bundle
	// reached it, and whether anything reached it at all
	mu        sync.Mutex
	presented string
}

// recording returns next wrapped so that the server remembers the client certificate presented to
// it.
func (s *fakeServer) recording(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		s.mu.Lock()
		s.presented = req.TLS.PeerCertificates[0].SerialNumber.String()
		s.mu.Unlock()
		next.ServeHTTP(w, req)
	})
}

// reached returns the serial of the client certificate the server last saw, empty for a server
// nothing reached.
func (s *fakeServer) reached() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.presented
}

// ownCertificate returns the serial of the certificate of the client directory the servers file
// gives for the server: what its own bundle presents.
func (s *fakeServer) ownCertificate(t *testing.T) string {
	t.Helper()
	side, err := mtls.Load(s.entry.bundle)
	if err != nil {
		t.Fatal(err)
	}
	return side.Certificate.Leaf.SerialNumber.String()
}

// bridgeTransfers is rat bridging several servers with the file transfers offered: a harness
// connected to it and the transfers directory (transferTest, whose call, expect and stopRat it
// reuses), and the servers by name.
type bridgeTransfers struct {
	*transferTest
	servers map[string]*fakeServer
}

// startBridgeTransfersTest starts a fake ratd per name, each serving MCP and the transfer
// endpoints over a bundle of its own, rat bridging them with a fresh transfers directory, its
// links resolved, and a harness connected to it.
func startBridgeTransfersTest(t *testing.T, names ...string) *bridgeTransfers {
	t.Helper()
	local, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	servers := newFakeServers(t, names...)
	list := make([]aServer, 0, len(names))
	for _, name := range names {
		list = append(list, servers[name].entry)
	}
	p := startBridgeTransfers(t, serversFile(t, list...), slog.LevelInfo, local)
	return &bridgeTransfers{servers: servers,
		transferTest: &transferTest{rat: p, session: connectHarness(t, p, ""), local: local}}
}

// newFakeServers starts a fake ratd per name, each serving MCP and the transfer endpoints over a
// bundle and in a directory of its own, and returns them by name.
func newFakeServers(t *testing.T, names ...string) map[string]*fakeServer {
	t.Helper()
	servers := make(map[string]*fakeServer, len(names))
	for _, name := range names {
		remote, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		s := &fakeServer{fake: &fakeTransfers{t: t}, remote: remote, bundle: newBundle(t)}
		mux := http.NewServeMux()
		mux.Handle("/mcp", newMCPServer().handler)
		mux.HandleFunc("POST "+connect.UploadPath, s.fake.upload)
		mux.HandleFunc("GET "+connect.DownloadPath, s.fake.download)
		s.entry = aServer{name: name, address: fakeRatd(t, s.bundle, s.recording(mux), nil),
			bundle: mtls.ClientDir(s.bundle, "alice")}
		servers[name] = s
	}
	return servers
}

// clientOf returns an HTTP client presenting the certificate of alice of the bundle, as rat builds
// it for a server of its file.
func clientOf(t *testing.T, bundle string) *http.Client {
	t.Helper()
	side, err := mtls.Load(mtls.ClientDir(bundle, "alice"))
	if err != nil {
		t.Fatal(err)
	}
	client, err := connect.HTTPClient(side)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// inProcessTransfers returns the transfers of a bridge for the servers given, between dir and
// each of them, called by the test as the bridge calls them: a test then holds a call's context,
// and its jobs.
func inProcessTransfers(t *testing.T, dir string, servers map[string]*fakeServer) *transfers {
	t.Helper()
	names := slices.Sorted(maps.Keys(servers))
	targets := make(map[string]target, len(servers))
	for name, s := range servers {
		peer := newPeer(clientOf(t, s.bundle), s.entry.address)
		targets[name] = target{peer: peer, reachText: func(err error) string {
			return peer.failureText(context.Background(), err, 0)
		}}
	}
	tr, err := newServerTransfers(slog.New(slog.NewTextHandler(io.Discard, nil)), dir, names, targets)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tr.close)
	return tr
}

// callOn calls tool on server through tr, with args, its answer written as the bridge writes it:
// told is called.
func callOn(t *testing.T, tr *transfers, tool, server string, args map[string]any) (string, bool) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), transferWait+exchangeBound)
	defer cancel()
	text, isError, told := tr.call(ctx, tool, server, raw)
	told()
	return text, isError
}

// transferArgs returns the arguments of a transfer call on server, with the paths and whatever
// more the call asks.
func transferArgs(server, local, remote string, more map[string]any) map[string]any {
	args := map[string]any{tools.ServerArgument: server, "local_path": local, "remote_path": remote}
	for name, value := range more {
		args[name] = value
	}
	return args
}

// stalling makes the fake of the server stall after the first chunk of its next transfer, until
// the test ends: a transfer stays under way for the calls that follow.
func (bt *bridgeTransfers) stalling(t *testing.T, server string) {
	t.Helper()
	stall := make(chan struct{})
	release := sync.OnceFunc(func() { close(stall) })
	t.Cleanup(release)
	bt.servers[server].fake.set(func(f *fakeTransfers) { f.stall = stall })
}

// listTools returns the tools rat serves, as its harness reads them.
func (bt *bridgeTransfers) listTools(t *testing.T) []*mcp.Tool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), exchangeBound)
	defer cancel()
	result, err := bt.session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("expected the tool list: %v\n%s", err, bt.rat.logs)
	}
	return result.Tools
}

// schemaOf returns the input schema of the tool, as a test reads what it names and requires.
func schemaOf(t *testing.T, tool *mcp.Tool) struct {
	Properties map[string]json.RawMessage `json:"properties"`
	Required   []string                   `json:"required"`
} {
	t.Helper()
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal([]byte(mustJSON(t, tool.InputSchema)), &schema); err != nil {
		t.Fatalf("%s: %v", tool.Name, err)
	}
	return schema
}

// TestBridgeTransferTools guards the tools rat serves with a file naming several servers and a
// transfers directory: twelve, sorted by name, the ten of the bridge and its own two file
// transfers, eleven of them taking the argument naming the server to act on, list_servers alone
// taking none, with the names of the servers of the file as its enum, in their order.
func TestBridgeTransferTools(t *testing.T) {
	bt := startBridgeTransfersTest(t, "one", "two")
	listed := bt.listTools(t)
	names := make([]string, len(listed))
	for i, tool := range listed {
		names[i] = tool.Name
	}
	expected := slices.Sorted(slices.Values([]string{tools.ListWindows, tools.CreateWindow, tools.CloseWindow,
		tools.SendText, tools.SendKeys, tools.ReadWindow, tools.WaitWindow, tools.WriteFile, tools.ReadFile,
		tools.ListServers, uploadTool, downloadTool}))
	if !slices.Equal(names, expected) {
		t.Fatalf("expected the tools %v, got %v", expected, names)
	}
	for _, tool := range listed {
		schema := schemaOf(t, tool)
		_, named := schema.Properties[tools.ServerArgument]
		required := slices.Contains(schema.Required, tools.ServerArgument)
		if tool.Name == tools.ListServers {
			if named || required {
				t.Errorf("%s: expected no server argument, got %s", tool.Name, mustJSON(t, tool.InputSchema))
			}
			continue
		}
		if !named || !required {
			t.Errorf("%s: expected the server argument, required, got %s", tool.Name, mustJSON(t, tool.InputSchema))
		}
		if got := string(schema.Properties[tools.ServerArgument]); !strings.Contains(got, `"type":"string"`) ||
			!strings.Contains(got, `"enum":["one","two"]`) || !strings.Contains(got, `"description":"The server to act on`) {
			t.Errorf("%s: expected the servers of the file as the enum of the argument, got %s", tool.Name, got)
		}
	}
}

// TestBridgeCopyHintsReplaced guards that the bridge offering the file transfers puts the sentences
// naming them in place of the generic copy hints of the texts of ratd, as the relay does in the
// answers it relays: in the instructions it sends its harness and in the descriptions of write_file
// and read_file, which it serves from its own release. A bridge without a transfers directory
// leaves the generic ones, having no copy by path to name.
func TestBridgeCopyHintsReplaced(t *testing.T) {
	direct := map[string]string{}
	for _, hint := range tools.CopyHints() {
		direct[hint.Generic] = hint.Direct
	}
	file := serversFile(t, newFakeServers(t, "one")["one"].entry)
	for _, tc := range []struct{ what, dir string }{
		{"with the transfers", t.TempDir()},
		{"without them", ""},
	} {
		t.Run(tc.what, func(t *testing.T) {
			session := connectHarness(t, startBridgeTransfers(t, file, slog.LevelInfo, tc.dir), "")
			ctx, cancel := context.WithTimeout(context.Background(), exchangeBound)
			defer cancel()
			list, err := session.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			texts := map[string]string{"instructions": session.InitializeResult().Instructions}
			for _, tool := range list.Tools {
				texts[tool.Name] = tool.Description
			}
			for name, generic := range map[string]string{tools.WriteFile: tools.WriteFileCopyHint,
				tools.ReadFile: tools.ReadFileCopyHint, "instructions": tools.InstructionsCopyHint} {
				expected, replaced := direct[generic], generic
				if tc.dir == "" {
					expected, replaced = generic, direct[generic]
				}
				if !strings.Contains(texts[name], expected) || strings.Contains(texts[name], replaced) {
					t.Errorf("%s: expected %q, got %q", name, expected, texts[name])
				}
			}
		})
	}
}

// TestBridgeTransferReachesItsServer guards that a transfer reaches the ratd its server argument
// names, over that server's own bundle, and contacts no other server.
func TestBridgeTransferReachesItsServer(t *testing.T) {
	bt := startBridgeTransfersTest(t, "one", "two")
	content := randomFile(t, filepath.Join(bt.local, "up.bin"), 64<<10, 0o644)
	remote := filepath.Join(bt.servers["two"].remote, "up.bin")
	bt.expect(t, uploadTool, transferArgs("two", "up.bin", remote, nil), false,
		"Uploaded up.bin to "+remote+" (64 KiB): created.")
	expectContent(t, remote, content, 0o644)
	if got, want := bt.servers["two"].reached(), bt.servers["two"].ownCertificate(t); got != want {
		t.Errorf("expected the certificate of its bundle, %s, presented to two, got %s", want, got)
	}
	if got := bt.servers["one"].reached(); got != "" {
		t.Errorf("expected nothing sent to one, it saw the certificate %s", got)
	}
	if got := bt.servers["one"].fake.count(); got != 0 {
		t.Errorf("expected no transfer request to one, got %d", got)
	}
	if got := bt.servers["two"].fake.count(); got != 1 {
		t.Errorf("expected one transfer request to two, got %d", got)
	}
}

// TestBridgeUploadIsAJobPerServer guards that one file uploaded to the same remote path on two
// servers is two jobs, both of which arrive: a remote path is a file on each machine, so the
// server is part of the key of an upload. Were it not, the second call would be answered by the
// job of the first, which tells the copy done, and the second machine would never be asked.
func TestBridgeUploadIsAJobPerServer(t *testing.T) {
	shortWait(t, 300*time.Millisecond)
	bt := startBridgeTransfersTest(t, "one", "two")
	// the fake of one stalls after the first chunk: its job is still under way when the second call
	// comes, which is when a key holding no server would answer it with that job
	bt.stalling(t, "one")
	randomFile(t, filepath.Join(bt.local, "up.bin"), 1<<20, 0o644)
	// one remote path for the two servers, two files: they share the file system of the test, so
	// what tells the two copies apart is that each server was asked
	remote := filepath.Join(bt.servers["one"].remote, "up.bin")
	bt.expect(t, uploadTool, transferArgs("one", "up.bin", remote, nil), false,
		"Still copying up.bin to "+remote)
	bt.expect(t, uploadTool, transferArgs("two", "up.bin", remote, map[string]any{"overwrite": true}), false,
		"Uploaded up.bin to "+remote+" (1 MiB): created.")
	for _, name := range []string{"one", "two"} {
		if got := bt.servers[name].fake.count(); got != 1 {
			t.Errorf("%s: expected one transfer request, got %d", name, got)
		}
	}
}

// TestBridgeTransferLogsItsServer guards that the line rat logs when a transfer ends names the
// server it ran against: one file uploaded to the same remote path on two servers is two copies
// (see TestBridgeUploadIsAJobPerServer), whose lines hold the same paths and the same size, so an
// operator tells which machine each copy went to by that name alone.
func TestBridgeTransferLogsItsServer(t *testing.T) {
	bt := startBridgeTransfersTest(t, "one", "two")
	randomFile(t, filepath.Join(bt.local, "up.bin"), 64<<10, 0o644)
	// one remote path for the two servers, as an agent copying a file to every machine gives it:
	// what the two lines differ in is their server, the paths and the size being the same
	remote := filepath.Join(bt.servers["one"].remote, "up.bin")
	bt.expect(t, uploadTool, transferArgs("one", "up.bin", remote, nil), false,
		"Uploaded up.bin to "+remote+" (64 KiB): created.")
	bt.expect(t, uploadTool, transferArgs("two", "up.bin", remote, map[string]any{"overwrite": true}), false,
		"Uploaded up.bin to "+remote+" (64 KiB): replaced by a new file.")
	// the line of a job is written before the call it answers: a call told the copy done finds it
	ended := "msg=transfer direction=" + uploadTool + " local=up.bin remote=" + remote + " outcome=ok"
	for _, name := range []string{"one", "two"} {
		if !slices.ContainsFunc(strings.Split(bt.rat.logs.String(), "\n"), func(line string) bool {
			return strings.Contains(line, ended) && strings.Contains(line, "server="+name)
		}) {
			t.Errorf("expected the copy to %s logged with its server:\n%s", name, bt.rat.logs)
		}
	}
}

// TestBridgeDownloadHoldsOneLocalPath guards that a download whose local path a job of another
// server already holds is refused, with a sentence naming that server and the remote path it
// copies from: the transfers directory is one for every server, so that path is one file, which
// one download at a time writes.
func TestBridgeDownloadHoldsOneLocalPath(t *testing.T) {
	shortWait(t, 300*time.Millisecond)
	bt := startBridgeTransfersTest(t, "one", "two")
	bt.stalling(t, "one")
	held := filepath.Join(bt.servers["one"].remote, "src.bin")
	randomFile(t, held, 1<<20, 0o644)
	other := filepath.Join(bt.servers["two"].remote, "src.bin")
	randomFile(t, other, 1<<10, 0o644)
	bt.expect(t, downloadTool, transferArgs("one", "out.bin", held, nil), false, "Still copying "+held+" to out.bin")
	refusal := "A transfer to out.bin from " + held + " on one is under way: wait for it with its paths and that " +
		"server, or stop it with cancel."
	// another remote path, and the same remote path on another server: both are another copy into
	// that one local file, and the refusal names the server holding it either way
	for _, remote := range []string{other, held} {
		bt.expect(t, downloadTool, transferArgs("two", "out.bin", remote, nil), true, refusal)
	}
	if got := bt.servers["two"].fake.count(); got != 0 {
		t.Errorf("expected the refused downloads to ask nothing of two, got %d requests", got)
	}
}

// TestBridgeTransferJoinsItsOwnServer guards that a transfer joins the job of another call only
// when the two are identical: the same paths on the same server wait for one copy, told once,
// where the same paths on another server are a copy of their own.
func TestBridgeTransferJoinsItsOwnServer(t *testing.T) {
	shortWait(t, 300*time.Millisecond)
	bt := startBridgeTransfersTest(t, "one", "two")
	bt.stalling(t, "one")
	remote := filepath.Join(bt.servers["one"].remote, "src.bin")
	randomFile(t, remote, 1<<20, 0o644)
	args := transferArgs("one", "out.bin", remote, nil)
	bt.expect(t, downloadTool, args, false, "Still copying "+remote+" to out.bin")
	// the same call again: the job of the first, not a second one, which would meet the temporary
	// file of the first or ask the server twice
	bt.expect(t, downloadTool, args, false, "Still copying "+remote+" to out.bin")
	if got := bt.servers["one"].fake.count(); got != 1 {
		t.Errorf("expected one transfer request for the two calls, got %d", got)
	}
	// the same paths on another server: refused rather than joined, that path being held
	bt.expect(t, downloadTool, transferArgs("two", "out.bin", remote, nil), true,
		"A transfer to out.bin from "+remote+" on one is under way: ")
}

// TestBridgeTransferCanceledCallKeepsItsJob guards a transfer call the harness cancels: its
// wait ends, the transfer goes on, and its outcome is kept for the next call with its paths and
// its server, rather than consumed by the call that was canceled.
func TestBridgeTransferCanceledCallKeepsItsJob(t *testing.T) {
	bt := startBridgeTransfersTest(t, "one", "two")
	// the fake stalls after the first chunk: the call is canceled while the download runs, where one
	// that ended would have told its outcome and forgotten its job
	stall := make(chan struct{})
	release := sync.OnceFunc(func() { close(stall) })
	t.Cleanup(release)
	bt.servers["one"].fake.set(func(f *fakeTransfers) { f.stall = stall })
	remote := filepath.Join(bt.servers["one"].remote, "src.bin")
	content := randomFile(t, remote, 64<<10, 0o644)
	args := transferArgs("one", "out.bin", remote, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, _ = bt.session.CallTool(ctx, &mcp.CallToolParams{Name: downloadTool, Arguments: args})
	release()
	// the same call again is given the outcome of that job: had the canceled call taken it, this
	// one would start a copy of its own and find the file the first one wrote
	bt.expect(t, downloadTool, args, false, "Downloaded "+remote+" to out.bin (64 KiB): created.")
	expectContent(t, filepath.Join(bt.local, "out.bin"), content, 0o644)
	if got := bt.servers["one"].fake.count(); got != 1 {
		t.Errorf("expected the one transfer request of the job kept, got %d", got)
	}
}

// TestBridgeTransferRefusesItsServer guards the refusals of a transfer call by its server argument,
// each with a sentence of its own and no job started: no server, a server the bridge does
// not reach, a server whose bundle did not load, and a server whose ratd serves no transfer
// endpoints. The first three are the refusals the nine tools of ratd give, from one code.
//
// Naming no server is every state splitServer refuses, told as one mistake: arguments that are not
// an object, no member named server, one that is not a string, one that is null, and one given
// twice. Which of two servers a call means is not for rat to guess, and an agent reads one sentence
// with the names rat reaches. A sixth state, arguments that are not JSON at all, is refused by the
// library before any handler of rat is called, which ends the session: it is not tested here
// because no call of it exists.
func TestBridgeTransferRefusesItsServer(t *testing.T) {
	bt := startBridgeTransfersTest(t, "one")
	old := bt.servers["one"]
	old.fake.set(func(f *fakeTransfers) { f.old = true })
	gone := aServer{name: "gone", address: "127.0.0.1:1", bundle: filepath.Join(t.TempDir(), "gone")}
	file := serversFile(t, old.entry, gone)
	p := startBridgeTransfers(t, file, slog.LevelInfo, bt.local)
	session := connectHarness(t, p, "")
	loaded := &bridgeTransfers{transferTest: &transferTest{rat: p, session: session, local: bt.local},
		servers: bt.servers}
	randomFile(t, filepath.Join(bt.local, "up.bin"), 10, 0o644)
	remote := filepath.Join(old.remote, "up.bin")
	for _, tc := range []struct {
		what, server, text string
	}{
		{"no server", "", "This call names no server. This bridge reaches gone, one: give one of them as the server " +
			"argument. Call " + tools.ListServers + "."},
		{"an unknown server", "three", `No server named "three". This bridge reaches gone, one. Call ` +
			tools.ListServers + "."},
		{"a server not loaded", "gone", `The server "gone" was not loaded when this bridge started: `},
		{"a ratd without the transfers", "one", "The ratd at " + old.entry.address + " is older than this rat and " +
			"serves no file transfers: whoever runs it must upgrade it."},
	} {
		args := transferArgs(tc.server, "up.bin", remote, nil)
		if tc.server == "" {
			delete(args, tools.ServerArgument)
		}
		loaded.expect(t, uploadTool, args, true, tc.text)
	}
	// the states a harness can send that a map of arguments can not hold: read from the bytes of the
	// call, each told as naming no server. A rat of its own, with no harness of the library on it:
	// a session reads the answers rat writes, where these calls are written and read as lines
	raw := startBridgeTransfers(t, file, slog.LevelInfo, bt.local)
	noServer := fmt.Sprintf(noServerText, "gone, one")
	paths := `"local_path":"up.bin","remote_path":` + quoted(remote)
	for i, arguments := range []string{
		`{` + paths + `,"server":1}`,
		`{` + paths + `,"server":null}`,
		`{` + paths + `,"server":"one","server":"gone"}`,
		`[` + quoted(remote) + `]`,
	} {
		if text, isError := textOf(t, raw.exchange(t, aCall(i+1, uploadTool, arguments))); !isError ||
			text != noServer {
			t.Errorf("%s: expected %q, got %v: %q", arguments, noServer, isError, text)
		}
	}
	if _, err := os.Lstat(remote); err == nil {
		t.Error("expected nothing written on the machine of the server")
	}
	expectNoTemporary(t, bt.local)
}

// TestBridgeTransferKeepsItsOwnBound guards that a transfer call is not cut by the bound the bridge
// puts on a call it sends to a server: a transfer answers itself after transferWait, telling
// its progress, where a request bounded below it would be cut and the call told the server did not
// answer, losing the progress an agent needs to know the transfer is alive.
func TestBridgeTransferKeepsItsOwnBound(t *testing.T) {
	timeout := requestTimeout
	requestTimeout = 100 * time.Millisecond
	t.Cleanup(func() { requestTimeout = timeout })
	shortWait(t, 2*time.Second)
	bt := startBridgeTransfersTest(t, "one")
	bt.stalling(t, "one")
	remote := filepath.Join(bt.servers["one"].remote, "src.bin")
	randomFile(t, remote, 1<<20, 0o644)
	started := time.Now()
	bt.expect(t, downloadTool, transferArgs("one", "out.bin", remote, nil), false,
		"Still copying "+remote+" to out.bin")
	if waited := time.Since(started); waited < transferWait {
		t.Errorf("expected the call to wait its own %s, it answered after %s", transferWait, waited)
	}
}

// TestBridgeTransfersStopWithRat guards that the transfers of the bridge are closed when it stops:
// a transfer under way is cut and its temporary file removed before rat exits, as the relay
// closes its own.
func TestBridgeTransfersStopWithRat(t *testing.T) {
	bt := startBridgeTransfersTest(t, "one", "two")
	bt.stalling(t, "one")
	remote := filepath.Join(bt.servers["one"].remote, "big.bin")
	randomFile(t, remote, 1<<20, 0o644)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, _ = bt.session.CallTool(ctx, &mcp.CallToolParams{Name: downloadTool,
		Arguments: transferArgs("one", "big.bin", remote, nil)})
	matches, _ := filepath.Glob(filepath.Join(bt.local, ".big.bin.rat-*"))
	if len(matches) != 1 {
		t.Fatalf("expected the temporary file of the download, got %v", matches)
	}
	bt.stopRat(t)
	expectNoTemporary(t, bt.local)
}

// TestRelayTransferToolsNameNoServer guards that the two file transfers the relay serves are what
// they were: the same descriptions as the bridge serves, word for word, and schemas naming
// no server, the argument being the bridge's alone. A call of the relay reaches the one ratd of
// its bundle, and has no server to name.
func TestRelayTransferToolsNameNoServer(t *testing.T) {
	bt := startBridgeTransfersTest(t, "one")
	// the same transfers directory: its path is written in both descriptions, which are otherwise
	// the same words
	tt := startTransfersAt(t, bt.local)
	ctx, cancel := context.WithTimeout(context.Background(), exchangeBound)
	defer cancel()
	result, err := tt.session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("expected the tool list: %v\n%s", err, tt.rat.logs)
	}
	relayed := map[string]*mcp.Tool{}
	for _, tool := range result.Tools {
		relayed[tool.Name] = tool
	}
	bridged := map[string]*mcp.Tool{}
	for _, tool := range bt.listTools(t) {
		bridged[tool.Name] = tool
	}
	for _, name := range []string{uploadTool, downloadTool} {
		tool := relayed[name]
		if tool == nil {
			t.Fatalf("expected %s served by the relay, got %v", name, slices.Sorted(maps.Keys(relayed)))
		}
		schema := schemaOf(t, tool)
		if _, named := schema.Properties[tools.ServerArgument]; named ||
			slices.Contains(schema.Required, tools.ServerArgument) {
			t.Errorf("%s: the relay names a server in its schema: %s", name, mustJSON(t, tool.InputSchema))
		}
		if bridged[name] == nil || tool.Description != bridged[name].Description {
			t.Errorf("%s: expected the description of the two modes to be the same words", name)
		}
	}
}

// TestTransfersOneForEveryServer guards the state the refusals of the bridge rest on: one
// transfers serves every server, holding one job map, and each job records the server it runs
// against. One per server would answer a call of its own server as well, and lose every refusal
// naming another: two job maps never see each other's local paths.
func TestTransfersOneForEveryServer(t *testing.T) {
	shortWait(t, 300*time.Millisecond)
	local, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	servers := newFakeServers(t, "one", "two")
	tr := inProcessTransfers(t, local, servers)
	stall := make(chan struct{})
	release := sync.OnceFunc(func() { close(stall) })
	t.Cleanup(release)
	for _, s := range servers {
		s.fake.set(func(f *fakeTransfers) { f.stall = stall })
	}
	randomFile(t, filepath.Join(local, "up.bin"), 1<<20, 0o644)
	// one remote path for the two servers: two files, two jobs, which the key of an upload tells
	// apart by its server
	remote := filepath.Join(servers["one"].remote, "up.bin")
	for _, name := range []string{"one", "two"} {
		args := map[string]any{"local_path": "up.bin", "remote_path": remote, "overwrite": true}
		if text, isError := callOn(t, tr, uploadTool, name, args); isError ||
			!strings.HasPrefix(text, "Still copying up.bin to "+remote) {
			t.Fatalf("%s: expected the upload under way, got %v: %q", name, isError, text)
		}
	}
	tr.jobsMu.Lock()
	defer tr.jobsMu.Unlock()
	if len(tr.jobs) != 2 {
		t.Fatalf("expected the two jobs in one map, got %d", len(tr.jobs))
	}
	recorded := make([]string, 0, 2)
	for _, j := range tr.jobs {
		recorded = append(recorded, j.request.server)
	}
	slices.Sort(recorded)
	if !slices.Equal(recorded, []string{"one", "two"}) {
		t.Errorf("expected each job to record its server, got %v", recorded)
	}
}
