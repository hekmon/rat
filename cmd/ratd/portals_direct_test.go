package main

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hekmon/rat/connect"
)

// portalRequest returns the request of a portal at path, of alice, for a handler called directly:
// a download (GET) or an upload (POST) of body.
func portalRequest(method, path string, body io.Reader) *http.Request {
	endpoint := connect.DownloadPath
	if method == http.MethodPost {
		endpoint = connect.UploadPath
	}
	req := httptest.NewRequest(method, endpoint, body)
	req.Header.Set("Content-Type", connect.OctetStream)
	req.Header.Set(connect.HeaderPath, connect.EncodePath(path))
	req.Header.Set(connect.HeaderPipe, "true")
	req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{Subject: pkix.Name{CommonName: "alice"}}}}
	return req
}

// unflushedRecorder is a portalRecorder whose flush fails, as the flush of a connection whose
// client left fails: the ready headers of a portal never reach it. pipeAtFlush tells, at that
// flush, whether the pipe of the portal was at path.
type unflushedRecorder struct {
	portalRecorder
	path        string
	pipeAtFlush chan bool
}

func (r unflushedRecorder) FlushError() error {
	info, err := os.Lstat(r.path)
	r.pipeAtFlush <- err == nil && info.Mode().Type() == fs.ModeNamedPipe
	return errors.New("the client left")
}

// TestPortalReadyNotSent guards a portal whose ready answer could not be sent, the flush of its
// headers failing: it leaves no pipe behind, its path free for the next portal, whichever way it
// goes. The pipe is made before that flush, the headers telling it exists: a portal ending there
// deletes it, as any other end does, nobody else knowing of it.
func TestPortalReadyNotSent(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			d := &daemon{logger: slog.New(slog.DiscardHandler), stopping: make(chan struct{})}
			t.Cleanup(d.portals.release)
			path := filepath.Join(t.TempDir(), "portal.pipe")
			body, send := io.Pipe()
			t.Cleanup(func() { _ = send.Close() })
			w := unflushedRecorder{portalRecorder: portalRecorder{ResponseRecorder: httptest.NewRecorder(), body: body},
				path: path, pipeAtFlush: make(chan bool, 1)}
			req := portalRequest(method, path, body)
			served := make(chan result, 1)
			go func() {
				if method == http.MethodGet {
					served <- d.downloadPipe(w, req)
				} else {
					served <- d.uploadPipe(w, req)
				}
			}()
			var r result
			select {
			case r = <-served:
			case <-time.After(10 * time.Second):
				t.Fatal("the portal did not end with the flush of its headers failing")
			}
			select {
			case made := <-w.pipeAtFlush:
				if !made {
					t.Fatal("expected the pipe made by the time the ready headers are flushed")
				}
			default:
				t.Fatalf("expected the ready headers flushed, the portal ended with %v", r.err)
			}
			if r.outcome != failed {
				t.Errorf("expected the portal failed, got %v", r.err)
			}
			if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("expected no pipe left at %s, got %v", path, err)
			}
			d.portals.mu.Lock()
			holder := d.portals.open[path]
			d.portals.mu.Unlock()
			if holder != nil {
				t.Errorf("expected no portal holding %s", path)
			}
		})
	}
}

// deadlineRecorder is a portalRecorder recording the read deadlines set on its connection.
type deadlineRecorder struct {
	portalRecorder
	mu  sync.Mutex
	set []time.Time
	// past tells a deadline in the past was set, which cuts a read of the body
	past bool
}

func (r *deadlineRecorder) SetReadDeadline(deadline time.Time) error {
	r.mu.Lock()
	r.set = append(r.set, deadline)
	r.past = r.past || !deadline.IsZero() && !deadline.After(time.Now())
	r.mu.Unlock()
	return r.portalRecorder.SetReadDeadline(deadline)
}

// TestPortalUploadCloseLiftsReadDeadline guards what closing an upload portal leaves on its
// connection, its pump waiting in a read of the body, a client sending nothing more: that read is
// cut by a read deadline in the past, and the deadline is lifted once closing is set, none left on
// the connection as the handler returns (see stopBodyRead for what reads it then).
func TestPortalUploadCloseLiftsReadDeadline(t *testing.T) {
	d := &daemon{logger: slog.New(slog.DiscardHandler), stopping: make(chan struct{})}
	t.Cleanup(d.portals.release)
	path := filepath.Join(t.TempDir(), "in.pipe")
	body, send := io.Pipe()
	t.Cleanup(func() { _ = send.Close() })
	w := &deadlineRecorder{portalRecorder: portalRecorder{ResponseRecorder: httptest.NewRecorder(), body: body}}
	req := portalRequest(http.MethodPost, path, body)
	served := make(chan result, 1)
	go func() { served <- d.uploadPipe(w, req) }()
	portalAt := func() *portal {
		d.portals.mu.Lock()
		defer d.portals.mu.Unlock()
		return d.portals.open[path]
	}
	eventually(t, "the pump waiting in the open of its end", func() bool {
		return pumpAt(".(*Pipe).openEnd(")
	})
	r := openReader(t, path)
	eventually(t, "ratd opening its end of the pipe", func() bool { return portalAt().pipe.PastOpen() })
	if _, err := send.Write([]byte("begin")); err != nil {
		t.Fatal(err)
	}
	r.readUntil(5)
	eventually(t, "the pump waiting in a read of the body", func() bool {
		return pumpAt("io.(*pipe).read(")
	})
	portalAt().askClose()
	var res result
	select {
	case res = <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("the portal did not end with the close")
	}
	if res.err != errPortalClosed {
		t.Errorf("expected the portal closed, got %v", res.err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.past {
		t.Fatalf("expected a read deadline in the past, the pump holding its lock in a read, got %v", w.set)
	}
	if last := w.set[len(w.set)-1]; !last.IsZero() {
		t.Errorf("expected the read deadline lifted last, got %v set last (all: %v)", last, w.set)
	}
}
