package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
)

// closeCounter is a connection recording its closes, standing for the connection of a request.
type closeCounter struct {
	net.Conn
	closes atomic.Int32
}

func (c *closeCounter) Close() error {
	c.closes.Add(1)
	return nil
}

// transferOn returns a request served on conn, as net/http serves it (http.Server.ConnContext).
func transferOn(conn net.Conn) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	return req.WithContext(withConn(context.Background(), conn))
}

// TestLinksIdleKept guards that a connection which served a transfer, then went idle, is not cut
// by the stop: an MCP call reusing it keeps the grace of the shutdown.
func TestLinksIdleKept(t *testing.T) {
	var l links
	conn := &closeCounter{}
	l.register(transferOn(conn))
	l.state(conn, http.StateIdle)
	l.cut()
	if n := conn.closes.Load(); n != 0 {
		t.Fatalf("a connection idle once its transfer was over was closed %d times by the cut", n)
	}
}

// TestLinksRegisteredAfterCut guards that a transfer starting once the stop came has its
// connection cut at once: a request accepted just before the door closed does not escape.
func TestLinksRegisteredAfterCut(t *testing.T) {
	var l links
	l.cut()
	conn := &closeCounter{}
	l.register(transferOn(conn))
	if n := conn.closes.Load(); n != 1 {
		t.Fatalf("a connection registered after the cut was closed %d times, want 1", n)
	}
}

// TestLinksActiveCut guards that the stop cuts a connection serving a transfer, still active (the
// handler returned or not), once, and leaves alone a request with no connection in its context.
func TestLinksActiveCut(t *testing.T) {
	var l links
	conn := &closeCounter{}
	l.register(transferOn(conn))
	l.state(conn, http.StateActive)
	l.register(httptest.NewRequest(http.MethodGet, "/", nil))
	l.cut()
	if n := conn.closes.Load(); n != 1 {
		t.Fatalf("a connection serving a transfer was closed %d times by the cut, want 1", n)
	}
	l.state(conn, http.StateClosed)
	l.cut()
	if n := conn.closes.Load(); n != 1 {
		t.Fatalf("a connection was closed %d times after a second cut, want 1", n)
	}
}

// TestLinksForgetServed guards that ratd, serving, forgets the connection of a transfer once the
// transfer is over, the connection kept open by its client: the next request finds that
// connection again, and the stop has none to cut meanwhile. A connection never forgotten would be
// cut under a call reusing it, and kept for as long as ratd runs.
func TestLinksForgetServed(t *testing.T) {
	r, client, _ := transferRatd(t)
	forgotten := func() bool {
		r.d.links.mu.Lock()
		defer r.d.links.mu.Unlock()
		return len(r.d.links.serving) == 0
	}
	for i, name := range []string{"~/first.bin", "~/second.bin"} {
		reused := false
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
		req := newUpload(t, r.addr, name, &fileBody{content: []byte("content")}, "0644", false)
		resp, body, err := sendTransfer(client, req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
		if err != nil || resp.StatusCode != http.StatusCreated {
			t.Fatalf("expected %s uploaded, got %v: %q", name, err, body)
		}
		if i == 1 && !reused {
			t.Fatal("expected the second upload on the connection of the first, kept open")
		}
		eventually(t, "the connection of "+name+" forgotten", forgotten)
	}
}
