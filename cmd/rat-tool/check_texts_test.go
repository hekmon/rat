package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/hekmon/rat/internal/servers"
	"github.com/hekmon/rat/mtls"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The texts a peer, a proxy, the server of a CRL, a certificate or a path may carry into the
// output of check: line ends forging lines of rat-tool, a carriage return drawing over a line, an
// escape sequence for the terminal, a NUL, bytes that are not UTF-8, a bidirectional mark.
const (
	payloadLines = "v\nServer x\n  ok    forged"
	payloadCR    = "v\r  ok    forged"
	payloadESC   = "v\x1b[2K\x1b]0;t\x07w"
	payloadNUL   = "v\x00w"
	payloadBytes = "v\xff\xfew"
	payloadBidi  = "v\u202ew"
	// cleanValue is clean, with what quoting would change: quotes, a backslash, a letter beyond ASCII
	cleanValue = `a "b" \c é`
)

// isClean tells whether s is clean: valid UTF-8, every rune one strconv.IsPrint accepts.
func isClean(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !strconv.IsPrint(r) {
			return false
		}
	}
	return true
}

// servePeer serves handler over TLS with config, until the test ends, and returns its address.
func servePeer(t *testing.T, config *tls.Config, handler http.Handler) string {
	t.Helper()
	config.NextProtos = []string{"http/1.1"}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = config
	server.StartTLS()
	t.Cleanup(server.Close)
	return server.Listener.Addr().String()
}

// bundleConfig returns the TLS configuration ratd serves with the server directory of bundle.
func bundleConfig(t *testing.T, bundle string) *tls.Config {
	t.Helper()
	side, err := mtls.Load(mtls.ServerDir(bundle))
	if err != nil {
		t.Fatal(err)
	}
	config, err := mtls.ServerConfig(side)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

// peerTexts are the texts an MCP peer tells, and the requests it answers with an error whose
// message is given, by method.
type peerTexts struct {
	name, version, instructions, toolName, toolDescription string
	failing                                                map[string]string
}

// ratdTexts are what fakeRatd tells.
func ratdTexts() peerTexts {
	return peerTexts{name: "ratd", version: "v1.2.0", instructions: "rat gives you persistent terminals on host.",
		toolName: "list_windows", toolDescription: "List your terminals."}
}

// mcpPeer returns the handler of an MCP server served as ratd serves it, telling texts.
func mcpPeer(texts peerTexts) http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: texts.name, Title: "rat t on host", Version: texts.version},
		&mcp.ServerOptions{Instructions: texts.instructions})
	mcp.AddTool(server, &mcp.Tool{Name: texts.toolName, Description: texts.toolDescription},
		func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{}, nil, nil
		})
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if message, ok := texts.failing[method]; ok {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: message}
			}
			return next(ctx, method, req)
		}
	})
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, DisableLocalhostProtection: true})
}

// rawHTTP serves plain HTTP until the test ends, writing on the connection of each request what
// answer returns for its host, as it is, and returns its URL: a status line no Go server writes.
func rawHTTP(t *testing.T, answer func(host string) string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, answer(req.Host))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// textPKI is a CA the test holds the key of, with a server certificate naming any text, which
// rat-tool bundle generate never writes, and the client directory of alice.
type textPKI struct {
	// dir holds the client directory of alice, laid out as in a bundle
	dir    string
	server *tls.Config
	ca     *x509.Certificate
	key    *ecdsa.PrivateKey
	serial *big.Int
}

// newTextPKI writes the client directory of alice, under a CA of tenant prod, and returns it with
// the TLS configuration of a server whose certificate names serverName. Both certificates name
// crlURL as their CRL distribution point, if not empty.
func newTextPKI(t *testing.T, serverName, crlURL string) *textPKI {
	t.Helper()
	now := time.Now()
	newKey := func() *ecdsa.PrivateKey {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	caKey := newKey()
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "prod"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, MaxPathLenZero: true}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	issue := func(serial int64, name string, usage x509.ExtKeyUsage, key *ecdsa.PrivateKey) []byte {
		template := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{usage}}
		if crlURL != "" {
			template.CRLDistributionPoints = []string{crlURL}
		}
		der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	serverKey, clientKey := newKey(), newKey()
	serverDER := issue(2, serverName, x509.ExtKeyUsageServerAuth, serverKey)
	clientDER := issue(3, "alice", x509.ExtKeyUsageClientAuth, clientKey)
	keyDER, err := x509.MarshalPKCS8PrivateKey(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := mtls.ClientDir(filepath.Join(t.TempDir(), "prod"), "alice")
	if err = os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for file, block := range map[string]*pem.Block{
		"ca.crt":     {Type: "CERTIFICATE", Bytes: caDER},
		"client.crt": {Type: "CERTIFICATE", Bytes: clientDER},
		"client.key": {Type: "PRIVATE KEY", Bytes: keyDER},
	} {
		if err = os.WriteFile(filepath.Join(dir, file), pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	clients := x509.NewCertPool()
	clients.AddCert(ca)
	return &textPKI{dir: dir, ca: ca, key: caKey, serial: big.NewInt(2), server: &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{serverDER}, PrivateKey: serverKey}},
		ClientAuth:   tls.RequireAndVerifyClientCert, ClientCAs: clients, MinVersion: tls.VersionTLS13}}
}

// revokingServer returns a CRL of the CA of p, in DER, revoking its server certificate.
func (p *textPKI) revokingServer(t *testing.T) []byte {
	t.Helper()
	now := time.Now()
	der, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{Number: big.NewInt(1),
		ThisUpdate: now.Add(-time.Hour), NextUpdate: now.Add(time.Hour),
		RevokedCertificateEntries: []x509.RevocationListEntry{{SerialNumber: p.serial, RevocationTime: now.Add(-time.Hour)}}},
		p.ca, p.key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// closedAddress returns the address of a port left free, which refuses connections.
func closedAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	return addr
}

// spot is where a case puts its argument: the beginning of the line it stands in, right after
// which it is written, and the argument whole when the test knows it, from the payload and the
// client directory of the case. When whole is nil, the argument is composed by another package,
// and holds the payload.
type spot struct {
	prefix string
	whole  func(payload, dir string) string
}

// textCase is a way for a text from outside to reach the output of check: a peer, a proxy, the
// server of a CRL, a certificate or a path carrying it.
type textCase struct {
	name     string
	payloads []string
	// target returns the address and the client directory to check, the payload put where the
	// case puts it
	target func(t *testing.T, payload string) (addr, dir string)
	spots  []spot
}

// payloadItself is the argument of a spot that is the payload itself.
func payloadItself(payload, _ string) string { return payload }

// bundlePathCase is the name of the case of the path of a bundle, which tests give by the servers
// file too.
const bundlePathCase = "the path of a bundle"

// textCases returns the cases of a text from outside, but for the proxy, which needs a process of
// its own (see proxyTexts).
func textCases() []textCase {
	five := []string{payloadLines, payloadCR, payloadESC, payloadNUL, payloadBidi}
	peer := func(texts func(payload string) peerTexts) func(*testing.T, string) (string, string) {
		return func(t *testing.T, payload string) (string, string) {
			bundle := newBundle(t)
			return servePeer(t, bundleConfig(t, bundle), mcpPeer(texts(payload))), mtls.ClientDir(bundle, "alice")
		}
	}
	// crlServer returns the address of a ratd of a PKI whose CRL is fetched from a server writing
	// what answer returns, and the client directory of that PKI
	crlServer := func(t *testing.T, answer func(host string) string) (string, string) {
		pki := newTextPKI(t, "prod", rawHTTP(t, answer)+"/prod.crl")
		return servePeer(t, pki.server, mcpPeer(ratdTexts())), pki.dir
	}
	return []textCase{
		{"the name of the server", five, peer(func(p string) peerTexts {
			texts := ratdTexts()
			texts.name = p
			return texts
		}), []spot{{"MCP\n  ok    ", payloadItself}}},
		{"the version of the server", five, peer(func(p string) peerTexts {
			texts := ratdTexts()
			texts.version = p
			return texts
		}), []spot{{"MCP\n  ok    ratd ", payloadItself}}},
		{"an error of the handshake", five, peer(func(p string) peerTexts {
			texts := ratdTexts()
			texts.failing = map[string]string{"server/discover": p, "initialize": p}
			return texts
		}), []spot{{"MCP\n  FAIL  ", nil}}},
		{"an error listing the tools", five, peer(func(p string) peerTexts {
			texts := ratdTexts()
			texts.failing = map[string]string{"tools/list": p}
			return texts
		}), []spot{{"Tools\n  FAIL  ", nil}}},
		{"an answer that is not JSON", []string{payloadLines, payloadESC, payloadNUL, payloadBytes},
			func(t *testing.T, payload string) (string, string) {
				bundle := newBundle(t)
				return servePeer(t, bundleConfig(t, bundle), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, payload)
				})), mtls.ClientDir(bundle, "alice")
			}, []spot{{"MCP\n  FAIL  ", nil}}},
		{"the name of the server certificate", five, func(t *testing.T, payload string) (string, string) {
			pki := newTextPKI(t, payload, "")
			return servePeer(t, pki.server, mcpPeer(ratdTexts())), pki.dir
		}, []spot{{"TLS\n  ok    ratd serves tenant ", payloadItself}}},
		{"a CRL revoking the server", []string{payloadLines}, func(t *testing.T, payload string) (string, string) {
			var crl []byte
			crlServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(crl)
			}))
			t.Cleanup(crlServer.Close)
			pki := newTextPKI(t, payload, crlServer.URL+"/prod.crl")
			crl = pki.revokingServer(t)
			return servePeer(t, pki.server, mcpPeer(ratdTexts())), pki.dir
		}, []spot{{"TLS\n  FAIL  this client checked the CRL of its CA: ", nil}}},
		{"the body of a refusal", []string{payloadCR, payloadESC, payloadNUL, payloadBytes, payloadBidi},
			func(t *testing.T, payload string) (string, string) {
				bundle := newBundle(t)
				return refusingRatd(t, bundle, http.StatusForbidden, payload), mtls.ClientDir(bundle, "alice")
			}, []spot{{"TLS\n  FAIL  ratd refused this client: HTTP 403: ", payloadItself}}},
		{"the reason of the server of a CRL", []string{payloadCR, payloadESC, payloadNUL, payloadBytes, payloadBidi},
			func(t *testing.T, payload string) (string, string) {
				return crlServer(t, func(string) string {
					return "HTTP/1.1 503 " + payload + "\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
				})
			}, []spot{{"TLS\n  FAIL  this client checked the CRL of its CA: ", nil}}},
		{"the PEM type of a CRL", []string{payloadCR, payloadESC, payloadNUL, payloadBytes},
			func(t *testing.T, payload string) (string, string) {
				return crlServer(t, func(string) string {
					body := "-----BEGIN " + payload + "-----\nAAAA\n-----END " + payload + "-----\n"
					return fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
				})
			}, []spot{{"TLS\n  FAIL  this client checked the CRL of its CA: ", nil}}},
		{"the address of a CRL", []string{payloadBytes, payloadBidi}, func(t *testing.T, payload string) (string, string) {
			return closedAddress(t), newTextPKI(t, "prod", "http://127.0.0.1:1/"+payload).dir
		}, []spot{{"\n  revocation: CRL fetched from ", func(payload, _ string) string { return "http://127.0.0.1:1/" + payload }}}},
		{bundlePathCase, []string{payloadLines, payloadCR, payloadESC, payloadBidi},
			func(t *testing.T, payload string) (string, string) {
				return closedAddress(t), filepath.Join(t.TempDir(), payload)
			}, []spot{{"Files: ", func(_, dir string) string { return dir }}, {"\n  FAIL  files of a side: ", nil}}},
	}
}

// tomlString returns s as a TOML basic string: what strconv.IsPrint does not accept escaped with
// \U, an escape TOML has for every rune, where Go's %q writes escapes TOML lacks (\a).
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case strconv.IsPrint(r):
			b.WriteRune(r)
		default:
			fmt.Fprintf(&b, "\\U%08X", r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// checkForms runs check of addr with dir with --server and --bundle, then with --servers, a file
// naming it count times, and returns both outputs. The file is read, or the test fails.
func checkForms(t *testing.T, addr, dir string, count int) (single, several string) {
	t.Helper()
	single, _ = run(t, "check", "-s", addr, "-b", dir)
	var file strings.Builder
	for i := range count {
		fmt.Fprintf(&file, "[servers.s%d]\naddress = %s\nbundle = %s\n", i, tomlString(addr), tomlString(dir))
	}
	several, err := run(t, "check", "--servers", writeServers(t, file.String()))
	if errors.Is(err, servers.ErrRead) || errors.Is(err, servers.ErrSyntax) || errors.Is(err, servers.ErrContent) {
		t.Fatalf("the servers file naming %q, %q was refused: %v", addr, dir, err)
	}
	return single, several
}

// after returns what follows the first occurrence of prefix in out, and whether there is one.
func after(out, prefix string) (string, bool) {
	i := strings.Index(out, prefix)
	if i < 0 {
		return "", false
	}
	return out[i+len(prefix):], true
}

// quotedAt returns the argument written right after the first occurrence of prefix in out,
// unquoted, and whether it is written there quoted.
func quotedAt(out, prefix string) (string, bool) {
	rest, ok := after(out, prefix)
	if !ok {
		return "", false
	}
	quoted, err := strconv.QuotedPrefix(rest)
	if err != nil {
		return "", false
	}
	value, err := strconv.Unquote(quoted)
	return value, err == nil
}

// outputFault returns what in out could reach the terminal as other than printable text, or ""
// when out is valid UTF-8 whose every rune is a line end or one strconv.IsPrint accepts.
func outputFault(out string) string {
	if !utf8.ValidString(out) {
		return "bytes that are not UTF-8"
	}
	for _, r := range out {
		if r != '\n' && !strconv.IsPrint(r) {
			return fmt.Sprintf("the rune %U", r)
		}
	}
	return ""
}

// proxyChildBundleEnv is set in the environment of the process a test runs itself in, with a
// proxy refusing every CONNECT with the reason phrase of a payload, to the bundle checked.
const proxyChildBundleEnv = "RAT_TEST_CHECK_TEXTS_BUNDLE"

// proxyPayloads are the payloads the reason phrase of the proxy carries.
var proxyPayloads = []string{payloadCR, payloadESC, payloadNUL, payloadBytes, payloadBidi}

// proxyTexts runs the checks of the reason of a proxy, a proxy refusing ratd with a reason phrase
// carrying a payload, handing each output to inspect with its payload and the URL of the proxy. Go
// reads the proxy of the environment once per process (see TestCheckProxy): the test named test
// runs itself in a process of its own, with the proxy in its environment, where proxyTexts runs the
// checks and returns true, for the test to stop there; in the process of the test, it returns
// false once that process passed.
func proxyTexts(t *testing.T, test string, inspect func(t *testing.T, payload, proxy, out string)) bool {
	if bundle := os.Getenv(proxyChildBundleEnv); bundle != "" {
		for i, payload := range proxyPayloads {
			out, _ := run(t, "check", "-s", fmt.Sprintf("p%d.invalid:7281", i), "-b", mtls.ClientDir(bundle, "alice"))
			inspect(t, payload, os.Getenv("HTTPS_PROXY"), out)
		}
		return true
	}
	proxy := rawHTTP(t, func(host string) string {
		var i int
		if _, err := fmt.Sscanf(host, "p%d.invalid:7281", &i); err != nil || i >= len(proxyPayloads) {
			return "HTTP/1.1 400 Bad Request\r\n\r\n"
		}
		return "HTTP/1.1 403 " + proxyPayloads[i] + "\r\n\r\n"
	})
	env := slices.DeleteFunc(os.Environ(), func(variable string) bool {
		name, _, _ := strings.Cut(strings.ToUpper(variable), "=")
		return name == "HTTPS_PROXY" || name == "NO_PROXY"
	})
	child := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.count=1", "-test.v")
	child.Env = append(env, proxyChildBundleEnv+"="+newBundle(t), "HTTPS_PROXY="+proxy)
	out, err := child.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "--- PASS: "+test) {
		t.Errorf("the reason of a proxy: in a process with the proxy in its environment: %v\n%s", err, out)
	}
	return false
}

// TestCheckCleanTexts guards that a clean text from outside, quotes, backslash and letters beyond
// ASCII included, is written as received, byte for byte, unquoted: the name of the server, the
// error of the handshake, the body of a refusal, the path of a bundle, given by --bundle and by the
// servers file. What the check of a ratd writes stays as scripts and people read it (TestCheck and
// the others guard the rest).
func TestCheckCleanTexts(t *testing.T) {
	picked := []string{"the name of the server", "an error of the handshake", "the body of a refusal", bundlePathCase}
	ran := 0
	for _, tc := range textCases() {
		if !slices.Contains(picked, tc.name) {
			continue
		}
		ran++
		addr, dir := tc.target(t, cleanValue)
		outs := map[string]string{}
		if tc.name == bundlePathCase {
			outs["--bundle"], outs["--servers"] = checkForms(t, addr, dir, 1)
		} else {
			outs["--bundle"], _ = run(t, "check", "-s", addr, "-b", dir)
		}
		for form, out := range outs {
			for _, at := range tc.spots {
				rest, found := after(out, at.prefix)
				line, _, _ := strings.Cut(rest, "\n")
				// right after the prefix when the test knows the argument whole, within its line otherwise
				if at.whole != nil {
					found = found && strings.HasPrefix(line, at.whole(cleanValue, dir))
				} else {
					found = found && strings.Contains(line, cleanValue)
				}
				if !found || strings.Contains(out, strconv.Quote(cleanValue)) {
					t.Errorf("%s, %s: expected %s unquoted on the line beginning with %q:\n%s", tc.name, form, cleanValue,
						at.prefix, out)
				}
			}
		}
	}
	// a case renamed in textCases would otherwise leave this test silently
	if ran != len(picked) {
		t.Errorf("expected the cases %q in textCases, found %d of them", picked, ran)
	}
}

// TestCheckQuotedTexts guards that a text from outside that is not clean is written quoted, as
// strconv.Quote quotes it, whole, where it stood, whatever brings it: a peer (its name, its
// version, the message of an error, an answer that is not JSON, the body of a refusal), a
// certificate (the name of the server, the address of a CRL), a CRL revoking the server, the
// server of a CRL (the reason of its refusal, the type of its PEM block), a proxy (the reason of
// its refusal), a path, given by --bundle and by the servers file. Quoted, the text can not pass
// for a line of rat-tool, and stays exact.
func TestCheckQuotedTexts(t *testing.T) {
	if proxyTexts(t, "TestCheckQuotedTexts", func(t *testing.T, payload, proxy, out string) {
		prefix := fmt.Sprintf("Network\n  FAIL  p%d.invalid:7281 does not answer through the proxy %s: ",
			slices.Index(proxyPayloads, payload), proxy)
		if value, ok := quotedAt(out, prefix); !ok || value != payload {
			t.Errorf("the reason of a proxy %q: expected it quoted after %q, got %q:\n%s", payload, prefix, value, out)
		}
	}) {
		return
	}
	bundlePathRan := false
	for _, tc := range textCases() {
		for _, payload := range tc.payloads {
			addr, dir := tc.target(t, payload)
			outs := map[string]string{}
			if tc.name == bundlePathCase {
				bundlePathRan = true
				outs["--bundle"], outs["--servers"] = checkForms(t, addr, dir, 1)
			} else {
				outs["--bundle"], _ = run(t, "check", "-s", addr, "-b", dir)
			}
			for form, out := range outs {
				for _, at := range tc.spots {
					value, ok := quotedAt(out, at.prefix)
					switch {
					case !ok:
						t.Errorf("%s %q, %s: expected a quoted text after %q:\n%s", tc.name, payload, form, at.prefix, out)
					case at.whole == nil && !strings.Contains(value, payload):
						t.Errorf("%s %q, %s: expected the quoted text after %q to hold it, got %q:\n%s", tc.name, payload, form,
							at.prefix, value, out)
					case at.whole != nil && value != at.whole(payload, dir):
						t.Errorf("%s %q, %s: expected %q quoted after %q, got %q:\n%s", tc.name, payload, form,
							at.whole(payload, dir), at.prefix, value, out)
					}
				}
			}
		}
	}
	// a case renamed in textCases would otherwise leave the servers file untested
	if !bundlePathRan {
		t.Errorf("expected the case %q in textCases", bundlePathCase)
	}
}

// wrappedCase is a wrapped text a peer tells, and the lines check writes for it.
type wrappedCase struct {
	name  string
	texts peerTexts
	// expected is what the output holds, from the title of the text to the line after it
	expected string
}

// TestCheckWrappedTexts guards the instructions and the line of each tool, its name and its
// description: each word that is not clean is quoted, the colon after the name of a tool with
// its last word, each clean word written as is, a line end or a carriage return between words
// becoming a space; the lines broken at the width, each word counted as written, quoted or not,
// clean instructions of 250 letters and spaces wrapped as before.
func TestCheckWrappedTexts(t *testing.T) {
	q := strconv.Quote
	instructions := func(p string) peerTexts {
		texts := ratdTexts()
		texts.instructions = p
		return texts
	}
	toolName := func(p string) peerTexts {
		texts := ratdTexts()
		texts.toolName = p
		return texts
	}
	toolDescription := func(p string) peerTexts {
		texts := ratdTexts()
		texts.toolDescription = p
		return texts
	}
	nine := strings.Repeat("abcdefghi ", 9)
	var cases []wrappedCase
	for _, tc := range []struct {
		payload string
		words   []string
	}{
		{payloadLines, []string{"v", "Server", "x", "ok", "forged"}},
		{payloadCR, []string{"v", "ok", "forged"}},
		{payloadESC, []string{q(payloadESC)}},
		{payloadNUL, []string{q(payloadNUL)}},
		{payloadBidi, []string{q(payloadBidi)}},
	} {
		words := strings.Join(tc.words, " ")
		cases = append(cases,
			wrappedCase{"the instructions " + q(tc.payload), instructions(tc.payload), "  instructions:\n    " + words + "\nTools\n"},
			wrappedCase{"the description of a tool " + q(tc.payload), toolDescription(tc.payload), "  ok    1 tool\n    list_windows: " + words + "\nratd at "})
		// the colon ends the last word of the name, quoted with it when that word is not clean
		last := tc.payload[strings.LastIndexAny(tc.payload, " \n\r")+1:] + ":"
		nameWords := append(slices.Clone(tc.words[:len(tc.words)-1]), shownWord(last))
		cases = append(cases, wrappedCase{"the name of a tool " + q(tc.payload), toolName(tc.payload),
			"  ok    1 tool\n    " + strings.Join(nameWords, " ") + " List your terminals.\nratd at "})
	}
	// 250 letters and spaces, nine words a line: the tenth would make 103 characters
	long := strings.Repeat("abcdefghi ", 24) + "abcdefghij"
	cases = append(cases, wrappedCase{"the instructions, clean, 250 characters", instructions(long), "  instructions:\n" +
		"    " + strings.TrimSpace(nine) + "\n    " + strings.TrimSpace(nine) + "\n    " +
		strings.TrimSpace(strings.Repeat("abcdefghi ", 6)) + " abcdefghij\nTools\n"})
	// eight words make 83 characters: the payload fits after them raw (96), not quoted (105)
	eight := strings.TrimSpace(strings.Repeat("abcdefghi ", 8))
	cases = append(cases, wrappedCase{"the instructions, counted quoted", instructions(eight + " " + payloadESC),
		"  instructions:\n    " + eight + "\n    " + q(payloadESC) + "\nTools\n"})
	for _, tc := range cases {
		bundle := newBundle(t)
		addr := servePeer(t, bundleConfig(t, bundle), mcpPeer(tc.texts))
		out, _ := run(t, "check", "-s", addr, "-b", mtls.ClientDir(bundle, "alice"))
		if !strings.Contains(out, tc.expected) {
			t.Errorf("%s: expected %q in:\n%s", tc.name, tc.expected, out)
		}
	}
}

// shownWord is a word as the rule writes it: as is when clean, quoted otherwise.
func shownWord(word string) string {
	if isClean(word) {
		return word
	}
	return strconv.Quote(word)
}

// TestCheckOutputPrintable guards that whatever texts from outside carry, the output of check, in
// both its forms, is valid UTF-8 whose every rune is a line end or one strconv.IsPrint accepts:
// nothing reaches the terminal but printable text. Every case: a peer, a certificate, a CRL, the
// server of a CRL, a proxy, a path, and the wrapped texts.
func TestCheckOutputPrintable(t *testing.T) {
	if proxyTexts(t, "TestCheckOutputPrintable", func(t *testing.T, payload, _, out string) {
		if fault := outputFault(out); fault != "" {
			t.Errorf("the reason of a proxy %q: the output holds %s:\n%q", payload, fault, out)
		}
	}) {
		return
	}
	cases := textCases()
	wrapped := []struct {
		name  string
		texts func(string) peerTexts
	}{
		{"the instructions", func(p string) peerTexts { texts := ratdTexts(); texts.instructions = p; return texts }},
		{"the name of a tool", func(p string) peerTexts { texts := ratdTexts(); texts.toolName = p; return texts }},
		{"the description of a tool", func(p string) peerTexts {
			texts := ratdTexts()
			texts.toolDescription = p
			return texts
		}},
	}
	for _, w := range wrapped {
		cases = append(cases, textCase{name: w.name, payloads: []string{payloadLines, payloadCR, payloadESC, payloadNUL, payloadBidi},
			target: func(t *testing.T, payload string) (string, string) {
				bundle := newBundle(t)
				return servePeer(t, bundleConfig(t, bundle), mcpPeer(w.texts(payload))), mtls.ClientDir(bundle, "alice")
			}})
	}
	for _, tc := range cases {
		for _, payload := range tc.payloads {
			addr, dir := tc.target(t, payload)
			single, several := checkForms(t, addr, dir, 1)
			for form, out := range map[string]string{"--server": single, "--servers": several} {
				if fault := outputFault(out); fault != "" {
					t.Errorf("%s %q, %s: the output holds %s:\n%q", tc.name, payload, form, fault, out)
				}
			}
		}
	}
}

// TestCheckServerLines guards that a text from outside can not add a line naming a server: with
// --servers, the output holds as many lines beginning with "Server " as the file names servers,
// and none with --server and --bundle, whatever a peer, a certificate, a CRL or a path carry.
func TestCheckServerLines(t *testing.T) {
	for _, tc := range textCases() {
		if !slices.Contains(tc.payloads, payloadLines) {
			continue
		}
		addr, dir := tc.target(t, payloadLines)
		single, several := checkForms(t, addr, dir, 2)
		if n := serverLines(single); n != 0 {
			t.Errorf("%s, --server: expected no line beginning with \"Server \", got %d:\n%s", tc.name, n, single)
		}
		if n := serverLines(several); n != 2 {
			t.Errorf("%s, --servers: expected 2 lines beginning with \"Server \", got %d:\n%s", tc.name, n, several)
		}
	}
}

// serverLines counts the lines of out beginning with "Server ".
func serverLines(out string) int {
	n := 0
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "Server ") {
			n++
		}
	}
	return n
}

// TestErrorLine guards the line written for the error a command returns: "rat-tool: " then its
// text, as is when clean, quoted when not, on one line: a servers file whose path or address holds
// line ends, and one whose path holds a space only, missing.
func TestErrorLine(t *testing.T) {
	dir := t.TempDir()
	linesDir := filepath.Join(dir, payloadLines)
	if err := os.Mkdir(linesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linesPath := filepath.Join(linesDir, "servers.toml")
	if err := os.WriteFile(linesPath, []byte("[servers]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, file string
		clean      bool
	}{
		{"path with line ends", linesPath, false},
		{"address with line ends", writeServers(t, fmt.Sprintf("[servers.a]\naddress = %q\nbundle = \"b\"\n", payloadLines)), false},
		{"path with a space, missing", filepath.Join(dir, "a b.toml"), true},
	} {
		_, err := run(t, "check", "--servers", tc.file)
		if err == nil {
			t.Fatalf("%s: expected an error", tc.name)
		}
		var line bytes.Buffer
		writeError(&line, err)
		expected := "rat-tool: " + strconv.Quote(err.Error()) + "\n"
		if tc.clean {
			expected = "rat-tool: " + err.Error() + "\n"
		}
		if isClean(err.Error()) != tc.clean || line.String() != expected {
			t.Errorf("%s: expected %q, got %q", tc.name, expected, line.String())
		}
	}
}
