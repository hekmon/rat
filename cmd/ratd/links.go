package main

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"sync"
)

// links are the connections serving a file transfer, which the stop cuts at once: the kill switch
// does not depend on what agents copy. http.Server cancels no request when shutting down, it waits
// for them, and a transfer can last hours: it would hold the door open for the whole grace, then
// be cut all the same.
//
// A connection serves a transfer from the moment the handler of the transfer starts until net/http
// is done with that request on it, not until the handler returns: net/http still reads the
// connection then, the rest of an upload's body (up to 256 KiB), with no deadline, a client
// sending nothing holding the shutdown for its whole grace. Cutting the handler alone, by the read
// and write deadlines of its connection set when ratd stops (http.ResponseController), was
// rejected for that, and for what TLS does once a write fails on a deadline (see cutConn).
//
// A connection serving nothing but MCP calls is not cut: a call in flight keeps the grace of the
// shutdown, even on a connection that served a transfer before. This holds for HTTP/1.1, the only
// protocol ratd serves (see serve), where a connection carries one request at a time: over HTTP/2
// a call could share the connection of a transfer, and be cut with it. Nothing is cut before ratd
// serves. The zero value is ready for use.
type links struct {
	// mu guards the fields below
	mu sync.Mutex
	// stopped tells the stop came: a connection registered then is cut at once
	stopped bool
	// serving are the connections serving a transfer
	serving map[net.Conn]struct{}
}

// connKey keys the connection of a request in its context (see withConn).
type connKey struct{}

// withConn returns ctx carrying conn, the connection of the requests served with it, for a
// transfer to register (see links.register): http.Server.ConnContext.
func withConn(ctx context.Context, conn net.Conn) context.Context {
	return context.WithValue(ctx, connKey{}, conn)
}

// register records the connection of req as serving a transfer, until net/http is done with req
// on it (see state), or cuts it at once if the stop came: a request accepted just before the door
// closed does not escape. A request with no connection in its context (see withConn) registers
// nothing.
func (l *links) register(req *http.Request) {
	conn, ok := req.Context().Value(connKey{}).(net.Conn)
	if !ok {
		return
	}
	l.mu.Lock()
	if l.stopped {
		l.mu.Unlock()
		cutConn(conn)
		return
	}
	if l.serving == nil {
		l.serving = make(map[net.Conn]struct{})
	}
	l.serving[conn] = struct{}{}
	l.mu.Unlock()
}

// state forgets conn once net/http is done with its request, entering any state but new or active
// (idle, hijacked, closed): http.Server.ConnState. Idle included: a client may reuse a connection
// for an MCP call once its transfer is over.
func (l *links) state(conn net.Conn, state http.ConnState) {
	if state == http.StateNew || state == http.StateActive {
		return
	}
	l.mu.Lock()
	delete(l.serving, conn)
	l.mu.Unlock()
}

// cut cuts every connection serving a transfer, and those registered from now on. The reads and
// writes of a cut connection fail at once: the handler's, net/http's own, and the close alert of
// TLS.
func (l *links) cut() {
	l.mu.Lock()
	serving := l.serving
	l.stopped, l.serving = true, nil
	l.mu.Unlock()
	for conn := range serving {
		cutConn(conn)
	}
}

// cutConn closes conn, the TCP connection under it when it is a TLS one, rather than the TLS
// connection: closing that one sends its close alert under a write deadline of its own, 5 seconds
// from then, unless a write is in flight at that instant, and the alert waits all of them for a
// client taking nothing more (a stalled link). net/http closes the TLS connection later, a write
// having failed or the request done: its alert then fails at once, the connection under closed.
func cutConn(conn net.Conn) {
	if tlsConn, ok := conn.(*tls.Conn); ok {
		conn = tlsConn.NetConn()
	}
	_ = conn.Close()
}
