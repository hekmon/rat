package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/hekmon/rat/internal/servers"
	"github.com/hekmon/rat/internal/version"
	"github.com/hekmon/rat/mtls"
)

// writeServers writes content as a servers file in a directory of the test, and returns its path.
func writeServers(t *testing.T, content string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "servers.toml")
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return file
}

// runSafely runs rat-tool as run does, a panic turned into an error carrying its stack: a check
// must fail a step, not end the program.
func runSafely(t *testing.T, args ...string) (out string, err error) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("ended abnormally: %v\n%s", r, debug.Stack())
		}
	}()
	return run(t, args...)
}

// hasLine tells whether out holds a line beginning with prefix.
func hasLine(out, prefix string) bool {
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

// anonymousPeer serves over mutual TLS with the server directory of bundle, until the test ends,
// a peer answering the MCP handshake (server/discover, or initialize) with a result holding no
// server information, and returns its address. Any other request gets an error.
func anonymousPeer(t *testing.T, bundle string) string {
	t.Helper()
	side, err := mtls.Load(mtls.ServerDir(bundle))
	if err != nil {
		t.Fatal(err)
	}
	config, err := mtls.ServerConfig(side)
	if err != nil {
		t.Fatal(err)
	}
	config.NextProtos = []string{"http/1.1"}
	httpServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var message struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(req.Body).Decode(&message); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if message.ID == nil {
			// a notification
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result string
		switch message.Method {
		case "server/discover":
			result = `{"resultType":"complete","supportedVersions":["2026-07-28"],"capabilities":{},"ttlMs":0}`
		case "initialize":
			result = `{"protocolVersion":"2025-11-25","capabilities":{}}`
		default:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"method not found"}}`, message.ID)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, message.ID, result)
	}))
	httpServer.TLS = config
	httpServer.StartTLS()
	t.Cleanup(httpServer.Close)
	return httpServer.Listener.Addr().String()
}

// TestCheckNoServerInformation guards that a peer passing TLS and answering the MCP handshake with
// a result holding no server information fails the MCP step, the check ending as a failure rather
// than abnormally, with --server and --bundle as with --servers: one peer misbehaving must not
// stop the checks of the servers after it.
func TestCheckNoServerInformation(t *testing.T) {
	bundle := newBundle(t)
	addr := anonymousPeer(t, bundle)
	alice := mtls.ClientDir(bundle, "alice")
	out, err := runSafely(t, "check", "-s", addr, "-b", alice)
	if err == nil || err.Error() != "check failed: MCP" || !strings.Contains(out, "MCP\n  FAIL  ") {
		t.Errorf("single form: expected a failure at MCP, got %v:\n%s", err, out)
	}
	file := writeServers(t, fmt.Sprintf("[servers.anon]\naddress = %q\nbundle = %q\n", addr, alice))
	out, err = runSafely(t, "check", "--servers", file)
	if err == nil || err.Error() != "1 of 1 servers failed their check: anon (MCP)" || !strings.Contains(out, "MCP\n  FAIL  ") {
		t.Errorf("servers form: expected a failure at MCP, got %v:\n%s", err, out)
	}
}

// TestCheckFlagsTogether guards the flags of check going together: --servers alone, or --server
// with --bundle, each given once; anything else refused before a step runs or a file is read
// (--servers naming a file that does not exist, with another flag, is refused for the flags).
func TestCheckFlagsTogether(t *testing.T) {
	bundle := newBundle(t)
	alice := mtls.ClientDir(bundle, "alice")
	missing := filepath.Join(t.TempDir(), "missing.toml")
	good := writeServers(t, "[servers.a]\naddress = \"a.invalid:7281\"\nbundle = \"b\"\n")
	for _, args := range [][]string{
		{"--servers", missing, "--server", "a.invalid:7281"},
		{"--servers", missing, "--bundle", alice},
		{"--servers", missing, "-s", "a.invalid:7281", "-b", alice},
		{},
		{"--server", "a.invalid:7281"},
		{"--bundle", alice},
		{"-s", "a.invalid:7281", "-s", "b.invalid:7281", "-b", alice},
		{"-s", "a.invalid:7281", "-b", alice, "--bundle", alice},
		{"--servers", good, "--servers", good},
	} {
		out, err := run(t, append([]string{"check"}, args...)...)
		if err == nil || hasLine(out, "Files:") || hasLine(out, "Server ") ||
			errors.Is(err, servers.ErrRead) || errors.Is(err, servers.ErrSyntax) || errors.Is(err, servers.ErrContent) {
			t.Errorf("%v: expected the flags refused, nothing checked nor read, got %v:\n%s", args, err, out)
		}
	}
}

// TestCheckAddressRefused guards that check refuses an address --server refuses, telling the
// expected form, before any step.
func TestCheckAddressRefused(t *testing.T) {
	out, err := run(t, "check", "-s", "host", "-b", mtls.ClientDir(newBundle(t), "alice"))
	if err == nil || !strings.Contains(err.Error(), "expected HOST:PORT") || hasLine(out, "Files:") {
		t.Errorf("expected the address refused, telling HOST:PORT, got %v:\n%s", err, out)
	}
}

// TestCheckSingleOutput guards that the check of one server prints what it printed before servers
// files: from the line of the Files step to the closing line, no line naming the server, and no
// warning on the version of ratd, though it differs from this rat-tool's.
func TestCheckSingleOutput(t *testing.T) {
	bundle := newBundle(t)
	alice := mtls.ClientDir(bundle, "alice")
	addr, _, _ := fakeRatd(t, bundle, nil)
	out, err := run(t, "check", "-s", addr, "-b", alice)
	if err != nil || !strings.HasPrefix(out, "Files: "+alice+"\n") || !strings.HasSuffix(out, "\nratd at "+addr+" serves this client.\n") ||
		hasLine(out, "Server ") || hasLine(out, "  WARNING: ratd is version") {
		t.Errorf("expected the output of one check alone, got %v:\n%s", err, out)
	}
}

// refusedListener returns a listener of the test nothing should connect to, and a function telling
// whether a connection reached it.
func refusedListener(t *testing.T) (string, func() bool) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener.Addr().String(), func() bool {
		// a connection made is waiting in the backlog
		_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(200 * time.Millisecond))
		conn, err := listener.Accept()
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	}
}

// TestCheckServersWrongFile guards that a wrong servers file is refused whole, with the error of
// its reading, before any server is checked: no step, no connection to the servers it names.
func TestCheckServersWrongFile(t *testing.T) {
	addr, reached := refusedListener(t)
	alice := mtls.ClientDir(newBundle(t), "alice")
	good := fmt.Sprintf("[servers.a]\naddress = %q\nbundle = %q\n", addr, alice)
	for _, tc := range []struct {
		name, content string
		sentinel      error
	}{
		{"syntax", good + "[servers.b\n", servers.ErrSyntax},
		{"content", good + "[servers.b]\nadress = \"b.invalid:7281\"\nbundle = \"b\"\n", servers.ErrContent},
		{"server defined twice", good + good, servers.ErrSyntax},
	} {
		out, err := run(t, "check", "--servers", writeServers(t, tc.content))
		if !errors.Is(err, tc.sentinel) || hasLine(out, "Files:") || hasLine(out, "Server ") {
			t.Errorf("%s: expected the file refused, nothing checked, got %v:\n%s", tc.name, err, out)
		}
	}
	out, err := run(t, "check", "--servers", filepath.Join(t.TempDir(), "missing.toml"))
	if !errors.Is(err, servers.ErrRead) || hasLine(out, "Files:") || hasLine(out, "Server ") {
		t.Errorf("missing: expected the file refused, nothing checked, got %v:\n%s", err, out)
	}
	if reached() {
		t.Error("a server of a wrong file was reached")
	}
}

// milliseconds matches the time the network step tells, which differs from one run to the next.
var milliseconds = regexp.MustCompile(`, [0-9]+ ms\)`)

// blocks returns the blocks of the output of check --servers, the times told by the network step
// blanked: split by the empty lines between them, each but the last keeping its final newline.
func blocks(out string) []string {
	out = milliseconds.ReplaceAllString(out, ", N ms)")
	parts := strings.Split(out, "\n\n")
	for i := range parts[:len(parts)-1] {
		parts[i] += "\n"
	}
	return parts
}

// alone returns the block the server name prints when it is the only server of a file.
func alone(t *testing.T, name, addr, bundle string) string {
	t.Helper()
	out, _ := run(t, "check", "--servers", writeServers(t, fmt.Sprintf("[servers.%s]\naddress = %q\nbundle = %q\n", name, addr, bundle)))
	return blocks(out)[0]
}

// TestCheckServersBlocks guards the output of check --servers: a block per server, in name order
// whatever the order of the file, one empty line between two blocks, none after the last.
func TestCheckServersBlocks(t *testing.T) {
	bundle := newBundle(t)
	alice := mtls.ClientDir(bundle, "alice")
	addr, _, _ := fakeRatd(t, bundle, nil)
	server := func(name string) string {
		return fmt.Sprintf("[servers.%s]\naddress = %q\nbundle = %q\n", name, addr, alice)
	}
	out, err := run(t, "check", "--servers", writeServers(t, server("c")+server("B")+server("a")))
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	parts := strings.Split(out, "\n\n")
	if len(parts) != 3 || strings.HasSuffix(out, "\n\n") || !strings.HasSuffix(out, "serves this client.\n") {
		t.Fatalf("expected three blocks, one empty line between two, none after the last:\n%s", out)
	}
	for i, name := range []string{"B", "a", "c"} {
		if !strings.HasPrefix(parts[i], "Server "+name+"\n") || strings.Count(parts[i], "Server ") != 1 ||
			strings.Count(parts[i], "Files: ") != 1 {
			t.Errorf("expected block %d to be the one of %s alone:\n%s", i, name, parts[i])
		}
	}
}

// TestCheckServersBlock guards the block of a server: the line naming it, then what the check of
// that server alone prints, with the warning on the version of ratd at most, whether its check
// passes or fails.
func TestCheckServersBlock(t *testing.T) {
	bundle := newBundle(t)
	alice := mtls.ClientDir(bundle, "alice")
	addr, _, _ := fakeRatd(t, bundle, nil)
	otherAddr, _, _ := fakeRatd(t, newBundle(t), nil)
	out, _ := run(t, "check", "--servers", writeServers(t, fmt.Sprintf(
		"[servers.good]\naddress = %q\nbundle = %q\n[servers.other]\naddress = %q\nbundle = %q\n", addr, alice, otherAddr, alice)))
	got := blocks(out)
	if len(got) != 2 {
		t.Fatalf("expected two blocks:\n%s", out)
	}
	warning := regexp.MustCompile(`(?m)^  WARNING: ratd is version .*\n`)
	for i, server := range []string{addr, otherAddr} {
		single, _ := run(t, "check", "-s", server, "-b", alice)
		expected := "Server " + []string{"good", "other"}[i] + "\n" + milliseconds.ReplaceAllString(single, ", N ms)")
		if block := warning.ReplaceAllString(got[i], ""); block != expected {
			t.Errorf("expected the block:\n%s\ngot:\n%s", expected, got[i])
		}
		if strings.Count(got[i], "WARNING") > 1 {
			t.Errorf("expected one warning at most:\n%s", got[i])
		}
	}
}

// TestCheckServersGoOn guards that a server failing does not stop the next ones, nor changes what
// they print: after a server failing at Files and one failing at Network, each next block is the
// one its server prints alone.
func TestCheckServersGoOn(t *testing.T) {
	bundle := newBundle(t)
	alice := mtls.ClientDir(bundle, "alice")
	addr, _, _ := fakeRatd(t, bundle, nil)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	_ = listener.Close()
	missing := filepath.Join(t.TempDir(), "missing")
	out, err := run(t, "check", "--servers", writeServers(t, fmt.Sprintf(
		"[servers.a]\naddress = %q\nbundle = %q\n[servers.b]\naddress = %q\nbundle = %q\n[servers.c]\naddress = %q\nbundle = %q\n",
		addr, missing, closed, alice, addr, alice)))
	got := blocks(out)
	if err == nil || len(got) != 3 || !strings.Contains(got[0], "  FAIL  ") || !strings.Contains(got[1], "Network\n  FAIL  ") {
		t.Fatalf("expected a failing at Files, b at Network, got %v:\n%s", err, out)
	}
	if expected := alone(t, "b", closed, alice); got[1] != expected {
		t.Errorf("after a failure at Files, expected the block:\n%s\ngot:\n%s", expected, got[1])
	}
	if expected := alone(t, "c", addr, alice); got[2] != expected {
		t.Errorf("after a failure at Network, expected the block:\n%s\ngot:\n%s", expected, got[2])
	}
}

// TestCheckServersPass guards that check --servers succeeds when the check of every server passes.
func TestCheckServersPass(t *testing.T) {
	bundle := newBundle(t)
	addr, _, _ := fakeRatdOfVersion(t, bundle, nil, version.Module())
	out, err := run(t, "check", "--servers", writeServers(t, fmt.Sprintf(
		"[servers.a]\naddress = %q\nbundle = %q\n[servers.b]\naddress = %q\nbundle = %q\n",
		addr, mtls.ClientDir(bundle, "alice"), addr, mtls.ClientDir(bundle, "bob"))))
	if err != nil || strings.Count(out, "serves this client.\n") != 2 {
		t.Errorf("expected both checks to pass, got %v:\n%s", err, out)
	}
}

// TestCheckServersFailed guards the error of check --servers when servers fail: how many of how
// many, then each failing server in name order with its failing step, for scripts.
func TestCheckServersFailed(t *testing.T) {
	bundle := newBundle(t)
	alice := mtls.ClientDir(bundle, "alice")
	addr, _, _ := fakeRatd(t, bundle, nil)
	otherAddr, _, _ := fakeRatd(t, newBundle(t), nil)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	_ = listener.Close()
	server := func(name, addr, bundle string) string {
		return fmt.Sprintf("[servers.%s]\naddress = %q\nbundle = %q\n", name, addr, bundle)
	}
	out, err := run(t, "check", "--servers", writeServers(t, server("d", otherAddr, alice)+server("c", closed, alice)+
		server("b", addr, alice)+server("a", addr, mtls.ServerDir(bundle))+server("e", anonymousPeer(t, bundle), alice)))
	if expected := "4 of 5 servers failed their check: a (Files), c (Network), d (TLS), e (MCP)"; err == nil || err.Error() != expected {
		t.Errorf("expected the error %q, got %v:\n%s", expected, err, out)
	}
}

// TestCheckServersVersionWarning guards the warning of check --servers on a ratd telling a version
// other than this rat-tool's: both versions quoted, right before the Tools step.
func TestCheckServersVersionWarning(t *testing.T) {
	bundle := newBundle(t)
	addr, _, _ := fakeRatdOfVersion(t, bundle, nil, "v0.9.0 \"next\"")
	out, _ := run(t, "check", "--servers", writeServers(t, fmt.Sprintf("[servers.a]\naddress = %q\nbundle = %q\n",
		addr, mtls.ClientDir(bundle, "alice"))))
	expected := fmt.Sprintf("\n  WARNING: ratd is version %q, this rat-tool %q\nTools\n", "v0.9.0 \"next\"", version.Module())
	if !strings.Contains(out, expected) || strings.Count(out, "WARNING") != 1 {
		t.Errorf("expected %q once, got:\n%s", expected, out)
	}
}

// TestCheckServersSameVersion guards that a ratd telling the version of this rat-tool gets no
// warning.
func TestCheckServersSameVersion(t *testing.T) {
	bundle := newBundle(t)
	addr, _, _ := fakeRatdOfVersion(t, bundle, nil, version.Module())
	out, err := run(t, "check", "--servers", writeServers(t, fmt.Sprintf("[servers.a]\naddress = %q\nbundle = %q\n",
		addr, mtls.ClientDir(bundle, "alice"))))
	if err != nil || hasLine(out, "  WARNING: ratd is version") || !strings.Contains(out, "serves this client.") {
		t.Errorf("expected the check to pass without a warning, got %v:\n%s", err, out)
	}
}

// TestCheckServersWarningPasses guards that the warning on the version does not fail a check: a
// server whose steps pass, its ratd telling another version, passes, alone or next to one failing.
func TestCheckServersWarningPasses(t *testing.T) {
	bundle := newBundle(t)
	alice := mtls.ClientDir(bundle, "alice")
	addr, _, _ := fakeRatdOfVersion(t, bundle, nil, "v0.0.1")
	file := fmt.Sprintf("[servers.a]\naddress = %q\nbundle = %q\n", addr, alice)
	out, err := run(t, "check", "--servers", writeServers(t, file))
	if err != nil || !hasLine(out, "  WARNING: ratd is version") {
		t.Errorf("expected a warning and the check to pass, got %v:\n%s", err, out)
	}
	file += fmt.Sprintf("[servers.b]\naddress = %q\nbundle = %q\n", addr, mtls.ServerDir(bundle))
	out, err = run(t, "check", "--servers", writeServers(t, file))
	if expected := "1 of 2 servers failed their check: b (Files)"; err == nil || err.Error() != expected {
		t.Errorf("expected the error %q, got %v:\n%s", expected, err, out)
	}
}
