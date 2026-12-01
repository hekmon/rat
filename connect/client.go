package connect

import (
	"context"
	"crypto/tls"
	"errors"
	"math"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/hekmon/rat/mtls"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// goAheadWait is how long a client waits for the go-ahead of ratd (Expect: 100-continue) before
// sending the body of an upload unasked: however long ratd takes to look at its path (a file
// system slow to answer). Past Go's default, a second, the body would leave before the go-ahead:
// a refusal would come once bytes left, and a file written in place could be emptied by bytes
// whose go-ahead never reached the client, which would then tell ratd unreachable. Waiting costs
// nothing: ratd reads no body before its go-ahead, the bytes sent early only filling buffers; a
// ratd stuck holds the upload either way, a cancel or a stop cutting it. Zero would send the body
// at once.
const goAheadWait = time.Duration(math.MaxInt64)

// HTTPClient returns an HTTP client presenting the certificate of side, a client directory of a
// bundle, and checking ratd as package mtls does, the CRL of its CA on every request (see
// revocationTransport). A Watcher as side has its renewed certificate presented from the next
// request on. Its transport is its own, cloned from the default one: setting the
// configuration on http.DefaultTransport would change a global of the process, and a bare
// http.Transport loses the defaults (proxy from the environment, dial and handshake timeouts). It
// has no timeout: callers bound each request. It sends the body of an upload only once ratd gave
// its go-ahead, however long ratd takes (see goAheadWait). Its connections tell when they are
// closed (see watchedConn), for an upload to see its own lost while its body waits for a writer.
func HTTPClient(side mtls.Source) (*http.Client, error) {
	config, err := mtls.ClientConfig(side)
	if err != nil {
		return nil, err
	}
	defaultTransport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("the default HTTP transport was replaced")
	}
	transport := defaultTransport.Clone()
	transport.TLSClientConfig = config
	transport.ExpectContinueTimeout = goAheadWait
	watchConnections(transport)
	// The trailer of a download (HeaderError) must fit whole in the read buffer of its connection,
	// 4 KiB by default, beyond which Go fails the body ("suspiciously long trailer"), the download
	// then told cut: its sentence names a path of up to 4 KiB (PATH_MAX on Linux), twice for a file
	// whose size is not that of its content, a control character encoded in three bytes.
	transport.ReadBufferSize = 64 << 10
	// the default already, set here for Proxy to tell the proxy of every request
	transport.Proxy = http.ProxyFromEnvironment
	// The connections kept idle were checked against the CRL held before: the next request
	// checks ratd against the new one during its handshake, rather than after its response.
	side.OnCRL(mtls.CRLEvents{Fetched: func(*mtls.CRL) { transport.CloseIdleConnections() }})
	// The connections kept idle present the certificate replaced: the next request presents the
	// renewed one during its handshake, rather than the old one until it expires, a client in
	// constant use keeping a connection for hours.
	side.OnWatch(mtls.WatchEvents{Reloaded: func(*mtls.Side, bool) { transport.CloseIdleConnections() }})
	return &http.Client{Transport: &revocationTransport{side: side, next: transport}}, nil
}

// watchedConn is a connection telling when it was closed: its Close closes closed. net/http closes
// a connection as soon as it fails (its peer gone, a reset, the keepalive of a dead link, a request
// cancelled), but tells so through the request alone, which it returns only once the read of its
// body under way returned: an upload whose body waits for a writer (see UploadStream) would learn
// nothing of a ratd gone for as long as nobody writes. Nothing else tells it: httptrace has no hook
// for a connection closed, and the connection is net/http's to read.
type watchedConn struct {
	net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func (c *watchedConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// watchConnections makes every connection transport dials a watchedConn, for connectionClosed to
// find under the connection of a request.
func watchConnections(transport *http.Transport) {
	dial := transport.DialContext
	if dial == nil {
		// a default transport replaced by one without it: dialed as net/http then does
		dial = new(net.Dialer).DialContext
	}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &watchedConn{Conn: conn, closed: make(chan struct{})}, nil
	}
}

// connectionClosed returns the channel closed once conn was, the connection of a request as
// httptrace tells it: the one of the watchedConn under its TLS layers, that of ratd, and one more
// for a proxy reached over TLS. It returns nil, which never closes, for a connection that is not
// watched: one of a client HTTPClient did not build.
func connectionClosed(conn net.Conn) <-chan struct{} {
	for {
		switch c := conn.(type) {
		case *watchedConn:
			return c.closed
		case *tls.Conn:
			conn = c.NetConn()
		default:
			return nil
		}
	}
}

// Proxy returns the proxy the client of HTTPClient reaches the ratd at server (HOST:PORT) through,
// nil for none: the one of the environment (HTTPS_PROXY, NO_PROXY), as http.ProxyFromEnvironment
// tells it, which never proxies a loopback address, and reads the environment once per process. For
// a caller to tell it: a request failing at the proxy (a CONNECT refused) only says "Forbidden".
// Its error is the one of an address the environment holds invalid, which every request then fails
// with.
func Proxy(server string) (*url.URL, error) {
	return http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: server, Path: Path}})
}

// revocationTransport checks the CRL of the CA of side around every request, as ratd does: a
// connection kept alive outlives the check of its handshake, and a client calling more often
// than the idle timeout keeps it for hours. Before the request, it gets the CRL (mtls.Side.CRL),
// which refreshes it, refusing the request without a valid one, or with the client revoked. After
// the response, it checks the certificate of ratd on the connection used (mtls.Side.CheckPeer),
// dropping the response of a ratd expired or revoked since its handshake.
type revocationTransport struct {
	side mtls.Source
	next *http.Transport
}

func (t *revocationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if _, err := t.side.Side().CRL(req.Context()); err != nil {
		// a RoundTripper closes the body of the request, even when failing
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		if err = t.side.Side().CheckPeer(req.Context(), resp.TLS.PeerCertificates[0]); err != nil {
			_ = resp.Body.Close()
			t.next.CloseIdleConnections()
			return nil, err
		}
	}
	return resp, nil
}

// CloseIdleConnections closes the connections kept idle, for http.Client.CloseIdleConnections.
func (t *revocationTransport) CloseIdleConnections() {
	t.next.CloseIdleConnections()
}

// Transport returns the transport of an MCP client of the Go SDK reaching the ratd at server
// (HOST:PORT), presenting the certificate of side, a client side of a bundle (mtls.Load or
// mtls.Parse): the only addition ratd asks of a standard MCP client.
//
//	side, err := mtls.Load("clients/alice")
//	transport, err := connect.Transport(side, "host:7281")
//	session, err := mcp.NewClient(implementation, nil).Connect(ctx, transport, nil)
func Transport(side mtls.Source, server string) (*mcp.StreamableClientTransport, error) {
	client, err := HTTPClient(side)
	if err != nil {
		return nil, err
	}
	return &mcp.StreamableClientTransport{Endpoint: Endpoint(server), HTTPClient: client}, nil
}
