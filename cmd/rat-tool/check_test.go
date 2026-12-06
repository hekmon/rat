package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/hekmon/rat/internal/testpki"
	"github.com/hekmon/rat/mtls"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// syncBuffer collects what is written concurrently.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// fakeRatd serves an MCP server as ratd serves it (stateless, JSON responses), over mutual TLS
// with the server directory of bundle, until the test ends, and returns its address, the count of
// tool calls it received, and the errors of its HTTP server (refused TLS handshakes, which ratd
// logs as warnings). clientCA, when set, replaces the CA it checks clients with, for it to refuse
// them.
func fakeRatd(t *testing.T, bundle string, clientCA *x509.Certificate) (string, *atomic.Int32, *syncBuffer) {
	t.Helper()
	return fakeRatdOfVersion(t, bundle, clientCA, "v1.2.0")
}

// fakeRatdOfVersion is fakeRatd, its server information telling version.
func fakeRatdOfVersion(t *testing.T, bundle string, clientCA *x509.Certificate, version string) (string, *atomic.Int32, *syncBuffer) {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "ratd", Title: "rat t on host", Version: version},
		&mcp.ServerOptions{Instructions: "rat gives you persistent terminals on host."})
	mcp.AddTool(server, &mcp.Tool{Name: "list_windows", Description: "List your terminals."},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{}, nil, nil
		})
	calls := &atomic.Int32{}
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/call" {
				calls.Add(1)
			}
			return next(ctx, method, req)
		}
	})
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
	httpServer := httptest.NewUnstartedServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, DisableLocalhostProtection: true}))
	errors := &syncBuffer{}
	httpServer.Config.ErrorLog = log.New(errors, "", 0)
	httpServer.TLS = config
	httpServer.StartTLS()
	t.Cleanup(httpServer.Close)
	return httpServer.Listener.Addr().String(), calls, errors
}

// refusingRatd serves over mutual TLS with the server directory of bundle, until the test ends,
// answering every request with status and message, as ratd refuses a client the CRL of its CA
// revokes, and returns its address.
func refusingRatd(t *testing.T, bundle string, status int, message string) string {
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
	httpServer := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, message, status)
	}))
	httpServer.TLS = config
	httpServer.StartTLS()
	t.Cleanup(httpServer.Close)
	return httpServer.Listener.Addr().String()
}

// TestCheck guards a check passing: each step, what ratd tells clients (information, protocol,
// instructions, tools), no tool called, and nothing refused in the logs of ratd: the network step
// reaches ratd on the connection the TLS step uses, rather than on one closed before a handshake.
func TestCheck(t *testing.T) {
	bundle := newBundle(t)
	addr, calls, serverErrors := fakeRatd(t, bundle, nil)
	out, err := run(t, "check", "-s", addr, "-b", mtls.ClientDir(bundle, "alice"))
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, part := range []string{
		"Files: " + mtls.ClientDir(bundle, "alice") + "\n  ok    files of a side\n",
		"client alice of tenant prod, working in session alice",
		"Network\n  ok    " + addr + " answers (TCP, ",
		"TLS\n  ok    ratd serves tenant prod, and accepts this client as session alice\n",
		`MCP` + "\n" + `  ok    ratd v1.2.0, "rat t on host", protocol 2026-07-28`,
		"  instructions:\n    rat gives you persistent terminals on host.\n",
		"Tools\n  ok    1 tool\n    list_windows: List your terminals.\n",
		"ratd at " + addr + " serves this client.\n",
	} {
		if !strings.Contains(out, part) {
			t.Errorf("expected %q in:\n%s", part, out)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("expected no tool called, got %d calls", calls.Load())
	}
	if logged := serverErrors.String(); logged != "" {
		t.Errorf("expected nothing refused by ratd, got:\n%s", logged)
	}
}

// TestCheckFailures guards the check stopping at the step failing, telling why, with an error
// naming the step for scripts: a server directory, a key readable by others, ratd unreachable, a
// server of another bundle, ratd refusing the client during the handshake or with an answer (the
// CRL of its CA revoking it), this client refusing the server its CRL revokes.
func TestCheckFailures(t *testing.T) {
	bundle := newBundle(t)
	alice := mtls.ClientDir(bundle, "alice")
	addr, _, _ := fakeRatd(t, bundle, nil)
	otherAddr, _, _ := fakeRatd(t, newBundle(t), nil)
	otherSide, err := mtls.Load(mtls.ClientDir(newBundle(t), "alice"))
	if err != nil {
		t.Fatal(err)
	}
	refusingAddr, _, _ := fakeRatd(t, bundle, otherSide.CA)
	// the address of a port left free: released once every server of the test listens, none of them
	// can be given it
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	var crlBody []byte
	crlServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(crlBody)
	}))
	defer crlServer.Close()
	pki, crl := testpki.SubCABundle(t, "t", crlServer.URL+"/t.crl")
	crlBody = crl(false, "server")
	revokedAddr, _, _ := fakeRatd(t, pki, nil)
	readable := newBundle(t)
	if err = os.Chmod(filepath.Join(mtls.ClientDir(readable, "alice"), "client.key"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, addr, dir, step, expected string
	}{
		{"server directory", addr, mtls.ServerDir(bundle), "Files", "  FAIL  role: the directory of the server, not of a client"},
		{"key readable by others", addr, mtls.ClientDir(readable, "alice"), "Files", "  FAIL  key readable by its owner only: "},
		{"unreachable", closed, alice, "Network", "  FAIL  " + closed + " does not answer: connection refused"},
		{"server of another bundle", otherAddr, alice, "TLS", "  FAIL  this client refused the server: "},
		{"client refused", refusingAddr, alice, "TLS", "  FAIL  ratd refused this client: its certificate is from " +
			"another bundle of the tenant (remote error: tls: unknown certificate authority)"},
		{"client revoked", refusingRatd(t, bundle, http.StatusForbidden, "certificate revoked: the CRL of the CA revokes alice"),
			alice, "TLS", "  FAIL  ratd refused this client: HTTP 403: certificate revoked: the CRL of the CA revokes alice"},
		{"server revoked", revokedAddr, mtls.ClientDir(pki, "alice"), "TLS",
			"  FAIL  this client checked the CRL of its CA: certificate revoked: the CRL of the CA, fetched from " +
				crlServer.URL + "/t.crl, revokes the certificate of t"},
	}
	_ = listener.Close()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := run(t, "check", "-s", tc.addr, "-b", tc.dir)
			if err == nil || err.Error() != "check failed: "+tc.step || !strings.Contains(out, tc.expected) {
				t.Errorf("expected a failure at %s telling %q, got %v:\n%s", tc.step, tc.expected, err, out)
			}
			if strings.Contains(out, "serves this client") {
				t.Errorf("expected the check to stop:\n%s", out)
			}
		})
	}
}
