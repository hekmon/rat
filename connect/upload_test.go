package connect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRatd serves handler over TLS as a ratd would, until the test ends, and returns its address
// and a client of it built as HTTPClient builds one: from the default transport, waiting for the
// go-ahead of a server however long before sending a body. Its connections are not watched, as
// those of HTTPClient are: the tests check what an upload does by itself (closing its source as it
// is cut), which the watch would do in its place, those of the watch asking for it (see
// fakeRatdTransport).
func fakeRatd(t *testing.T, handler http.HandlerFunc) (string, *http.Client) {
	t.Helper()
	server, transport := fakeRatdTransport(t, handler)
	return server, &http.Client{Transport: transport}
}

// fakeRatdTransport is fakeRatd returning the transport of its client, for a test to have its
// connections watched (watchConnections).
func fakeRatdTransport(t *testing.T, handler http.HandlerFunc) (string, *http.Transport) {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	transport.ExpectContinueTimeout = goAheadWait
	return srv.Listener.Addr().String(), transport
}

// hangUp closes the connection of the request w answers, with no answer: the connection lost.
func hangUp(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	_ = conn.Close()
}

// stopOnAnswer calls stop once the answer to its request came, before the client returns it, as a
// stop coming right after ratd answered: the stop running its course meanwhile, in a goroutine of
// its own (context.AfterFunc), for which it waits a little.
type stopOnAnswer struct {
	inner http.RoundTripper
	stop  func()
}

func (s stopOnAnswer) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := s.inner.RoundTrip(req)
	s.stop()
	time.Sleep(100 * time.Millisecond)
	return resp, err
}

// testFile is a file to upload: content, or size zero bytes without it. grows tells it grew once
// read to its end, its stamp then changing; fails, when set, fails its reads once half of it was
// read, as a disk failing; lookFails, when set, fails its looks once it was read to its end.
type testFile struct {
	content   []byte
	size      int
	mode      fs.FileMode
	grows     bool
	fails     error
	lookFails error
	// mu guards off, the bytes read
	mu  sync.Mutex
	off int
}

// length returns the size of the file.
func (f *testFile) length() int {
	if f.content != nil {
		return len(f.content)
	}
	return f.size
}

func (f *testFile) Read(p []byte) (int, error) {
	off := f.taken()
	if f.fails != nil && off >= f.length()/2 {
		return 0, f.fails
	}
	if off == f.length() {
		return 0, io.EOF
	}
	n := min(len(p), f.length()-off)
	if f.content != nil {
		copy(p, f.content[off:off+n])
	} else {
		clear(p[:n])
	}
	f.mu.Lock()
	f.off += n
	f.mu.Unlock()
	return n, nil
}

func (f *testFile) Stat() (fs.FileInfo, error) {
	if f.lookFails != nil && f.taken() == f.length() {
		return nil, f.lookFails
	}
	size := int64(f.length())
	if f.grows && f.taken() == f.length() {
		size++
	}
	return testInfo{size: size, mode: f.mode}, nil
}

func (f *testFile) Close() error {
	return nil
}

// taken returns the bytes read from the file.
func (f *testFile) taken() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.off
}

// testInfo describes a testFile.
type testInfo struct {
	size int64
	mode fs.FileMode
}

func (i testInfo) Name() string       { return "test.bin" }
func (i testInfo) Size() int64        { return i.size }
func (i testInfo) Mode() fs.FileMode  { return i.mode }
func (i testInfo) ModTime() time.Time { return time.Time{} }
func (i testInfo) IsDir() bool        { return false }
func (i testInfo) Sys() any           { return nil }

// TestUpload guards an upload as ratd expects it: a POST of UploadPath, chunked, with the path
// encoded, the permission bits of the file, overwrite and in place as asked, and the bytes of the
// file whole; and what ratd answered: a file created with its mode and the note of ratd (201), or
// replaced (204).
func TestUpload(t *testing.T) {
	content := bytes.Repeat([]byte("data\n"), 100_000)
	// the in place of each upload, as the fake received it
	var mu sync.Mutex
	var inPlace []string
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inPlace = append(inPlace, r.Header.Get(HeaderInPlace))
		mu.Unlock()
		path, err := DecodePath(r.Header.Get(HeaderPath))
		if r.Method != http.MethodPost || r.URL.Path != UploadPath || r.Header.Get("Content-Type") != OctetStream ||
			len(r.TransferEncoding) != 1 || r.TransferEncoding[0] != "chunked" || err != nil || path != "~/my dir/app.bin" ||
			r.Header.Get(HeaderMode) != "0750" {
			t.Errorf("unexpected request: %s %s, path %q (%v), %v, %v", r.Method, r.URL.Path, path, err, r.TransferEncoding, r.Header)
		}
		if body, err := io.ReadAll(r.Body); err != nil || !bytes.Equal(body, content) {
			t.Errorf("expected the file whole, got %d bytes, %v", len(body), err)
		}
		if r.Header.Get(HeaderOverwrite) == "true" {
			w.Header().Set(HeaderMode, "0600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set(HeaderMode, "0640")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "Missing directories created: /x.\n")
	})
	up, err := Upload(context.Background(), nil, client, server, &testFile{content: content, mode: 0o750},
		"~/my dir/app.bin", UploadOptions{})
	if err != nil || *up != (Uploaded{Mode: 0o640, ModeTold: true, Sent: int64(len(content)),
		Note: "Missing directories created: /x."}) {
		t.Errorf("expected the file created, got %+v, %v", up, err)
	}
	up, err = Upload(context.Background(), nil, client, server, &testFile{content: content, mode: 0o750},
		"~/my dir/app.bin", UploadOptions{Overwrite: true})
	if err != nil || *up != (Uploaded{Replaced: true, Mode: 0o600, ModeTold: true, Sent: int64(len(content))}) {
		t.Errorf("expected the file replaced, got %+v, %v", up, err)
	}
	up, err = Upload(context.Background(), nil, client, server, &testFile{content: content, mode: 0o750},
		"~/my dir/app.bin", UploadOptions{Overwrite: true, InPlace: true})
	if err != nil || *up != (Uploaded{Replaced: true, Mode: 0o600, ModeTold: true, Sent: int64(len(content))}) {
		t.Errorf("expected the file replaced in place, got %+v, %v", up, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(inPlace, " ") != "false false true" {
		t.Errorf("expected Rat-In-Place false, false, then true, got %q", inPlace)
	}
}

// TestUploadModeUnreadable guards an answer telling the file written (201, 204) whose mode can not
// be read, missing or not octal: the upload written all the same, as its status tells, the mode not
// told, rather than failing, which a caller would tell as the file not written.
func TestUploadModeUnreadable(t *testing.T) {
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Header.Get(HeaderOverwrite) == "true" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set(HeaderMode, "rw-r--r--")
		w.WriteHeader(http.StatusCreated)
	})
	content := []byte("data")
	for _, options := range []UploadOptions{{}, {Overwrite: true}} {
		up, err := Upload(context.Background(), nil, client, server, &testFile{content: content, mode: 0o644}, "/x",
			options)
		if err != nil || *up != (Uploaded{Replaced: options.Overwrite, Sent: int64(len(content))}) {
			t.Errorf("overwrite %v: expected the file written, its mode not told, got %+v, %v", options.Overwrite, up,
				err)
		}
	}
}

// TestUploadNote guards the note of an upload: read from Rat-Note when ratd sends one, decoded, the
// answer of a file replaced (204) carrying no body; from the body otherwise, as for a file created
// (201), whose note names the directories created.
func TestUploadNote(t *testing.T) {
	const replaced = "The file replaced had the setuid bit, which a file written loses: set it again if it needs " +
		"it (chmod u+s)."
	const created = "Missing directories created: /d. Check the path if you did not mean them."
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set(HeaderMode, "0755")
		if r.Header.Get(HeaderOverwrite) == "true" {
			w.Header().Set(HeaderNote, EncodeError(replaced))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, created)
	})
	for options, expected := range map[UploadOptions]string{{}: created, {Overwrite: true}: replaced} {
		up, err := Upload(context.Background(), nil, client, server, &testFile{content: []byte("data"), mode: 0o644},
			"/d/x", options)
		if err != nil || up.Note != expected {
			t.Errorf("overwrite %v: expected the note %q, got %+v, %v", options.Overwrite, expected, up, err)
		}
	}
}

// TestUploadInPlaceTold guards how an upload tells its file written into: from Rat-In-Place in the
// answer of ratd to a file replaced, rather than from what was asked, ratd putting a new file in
// place of one that appeared meanwhile; never for a file created, nor from a value that is not
// true.
func TestUploadInPlaceTold(t *testing.T) {
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set(HeaderMode, "0644")
		status := http.StatusNoContent
		switch r.Header.Get(HeaderPath) {
		case "/into":
			w.Header().Set(HeaderInPlace, "true")
		case "/unreadable":
			w.Header().Set(HeaderInPlace, "yes")
		case "/created":
			w.Header().Set(HeaderInPlace, "true")
			status = http.StatusCreated
		}
		w.WriteHeader(status)
	})
	for path, inPlace := range map[string]bool{"/into": true, "/new": false, "/unreadable": false, "/created": false} {
		up, err := Upload(context.Background(), nil, client, server, &testFile{content: []byte("data"), mode: 0o644},
			path, UploadOptions{Overwrite: true, InPlace: true})
		if err != nil || up.InPlace != inPlace {
			t.Errorf("%s: expected in place %v, got %+v, %v", path, inPlace, up, err)
		}
	}
}

// TestUploadRefused guards the refusals of ratd: from the headers alone, before any byte of the
// file is read, as a Refusal with the sentence of ratd; a 404 without the version of ratd telling
// a ratd older than the transfers, one with it a refusal like the others.
func TestUploadRefused(t *testing.T) {
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get(HeaderPath) {
		case "/old":
			http.NotFound(w, r)
		case "/missing":
			w.Header().Set(HeaderVersion, "v1")
			http.Error(w, "/missing does not exist.", http.StatusNotFound)
		default:
			w.Header().Set(HeaderVersion, "v1")
			http.Error(w, "/x exists: set overwrite to replace it.", http.StatusPreconditionFailed)
		}
	})
	file := &testFile{content: bytes.Repeat([]byte("x"), 1<<20), mode: 0o644}
	_, err := Upload(context.Background(), nil, client, server, file, "/x", UploadOptions{})
	var refused *Refusal
	if !errors.As(err, &refused) || !errors.Is(err, ErrRefused) || refused.Status != http.StatusPreconditionFailed ||
		refused.Text != "/x exists: set overwrite to replace it." {
		t.Errorf("expected a refusal with the sentence of ratd, got %v", err)
	}
	if taken := file.taken(); taken != 0 {
		t.Errorf("expected the refusal before any byte was read, %d were", taken)
	}
	if _, err = Upload(context.Background(), nil, client, server, file, "/old", UploadOptions{}); !errors.Is(err, ErrNoTransfers) {
		t.Errorf("a 404 without the version: expected ErrNoTransfers, got %v", err)
	}
	if _, err = Upload(context.Background(), nil, client, server, file, "/missing", UploadOptions{}); !errors.As(err, &refused) ||
		refused.Status != http.StatusNotFound {
		t.Errorf("a 404 with the version: expected a refusal, got %v", err)
	}
}

// TestUploadCut guards an upload whose connection is lost: once ratd gave its go-ahead, before the
// end of the file, a TransferError of kind ErrCut, ratd writing nothing; once the file was sent
// whole, of kind ErrAnswerLost, ratd possibly writing it; both with the reason the system gave
// rather than the request; with no go-ahead of ratd, the error as net/http gives it.
func TestUploadCut(t *testing.T) {
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		switch path, _ := DecodePath(r.Header.Get(HeaderPath)); path {
		case "/go-ahead":
			// reading the body sends the go-ahead
			_, _ = io.ReadFull(r.Body, make([]byte, 1024))
		case "/whole":
			_, _ = io.Copy(io.Discard, r.Body)
		}
		hangUp(t, w)
	})
	for _, tc := range []struct {
		path string
		// size is the size of the file: beyond what the buffers of a connection hold, the
		// connection is lost before its end
		size int
		// kind is the kind of TransferError expected, nil for the error of net/http alone
		kind error
	}{
		{"/go-ahead", 64 << 20, ErrCut},
		{"/none", 64 << 20, nil},
		{"/whole", 1024, ErrAnswerLost},
	} {
		file := &testFile{size: tc.size, mode: 0o644}
		_, err := Upload(context.Background(), nil, client, server, file, tc.path, UploadOptions{})
		var failed *TransferError
		switch {
		case err == nil:
			t.Errorf("%s: expected the upload to fail", tc.path)
		case tc.kind == nil && errors.As(err, &failed):
			t.Errorf("%s: expected the error of net/http alone, got %v", tc.path, err)
		case tc.kind != nil && !errors.Is(err, tc.kind):
			t.Errorf("%s: expected %v, got %v", tc.path, tc.kind, err)
		case tc.kind != nil && (!errors.As(err, &failed) || strings.Contains(failed.Reason.Error(), server)):
			t.Errorf("%s: expected the reason alone, rather than the request, got %v", tc.path, err)
		}
	}
}

// TestUploadChanged guards a file changing while it is uploaded: the body ends with an error
// instead of its end, so that ratd sees it cut, and Upload fails with ErrChanged.
func TestUploadChanged(t *testing.T) {
	cut := make(chan error, 1)
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, r.Body)
		cut <- err
	})
	file := &testFile{content: bytes.Repeat([]byte("x"), 64<<10), mode: 0o644, grows: true}
	if _, err := Upload(context.Background(), nil, client, server, file, "/x", UploadOptions{}); !errors.Is(err, ErrChanged) {
		t.Errorf("expected ErrChanged, got %v", err)
	}
	if err := <-cut; err == nil {
		t.Error("expected ratd to see the body cut")
	}
}

// growingFile is a file a command writes faster than it is read, as a dump still written: opened
// bytes when opened, then never an end, until stopped.
type growingFile struct {
	opened int64
	// mu guards the fields below
	mu      sync.Mutex
	read    int64
	stopped bool
}

func (f *growingFile) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopped {
		return 0, io.EOF
	}
	clear(p)
	f.read += int64(len(p))
	return len(p), nil
}

func (f *growingFile) Stat() (fs.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return testInfo{size: max(f.opened, f.read), mode: 0o644}, nil
}

func (f *growingFile) Close() error {
	return nil
}

// taken returns the bytes read from the file, and stops it growing with stop.
func (f *growingFile) taken(stop bool) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = f.stopped || stop
	return f.read
}

// TestUploadGrowing guards a file growing past its size when opened, written faster than it is
// sent (a dump still written): Upload fails with ErrChanged as soon as it read past that size,
// rather than sending whatever the file grows to for as long as it grows, ratd writing it all to
// its temporary file.
func TestUploadGrowing(t *testing.T) {
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
	})
	file := &growingFile{opened: 1 << 20}
	done := make(chan error, 1)
	go func() {
		_, err := Upload(context.Background(), nil, client, server, file, "/x", UploadOptions{})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrChanged) {
			t.Errorf("expected ErrChanged, got %v", err)
		}
		if read := file.taken(false); read > 2<<20 {
			t.Errorf("expected the upload stopped past the size when opened (1 MiB), %d bytes were read", read)
		}
	case <-time.After(10 * time.Second):
		read := file.taken(true)
		<-done
		t.Errorf("a file of 1 MiB when opened, growing: still uploading after 10 s, %d MiB read", read>>20)
	}
}

// TestUploadReadFailed guards a file failing to read while it is uploaded (a disk failing), or to
// be looked at once read: the body ends with an error instead of its end, so that ratd sees it
// cut, and Upload fails with a TransferError of kind ErrRead, its reason the error of the read or
// of the look, for the caller to tell its own side failing rather than the connection or ratd, and
// a look failing rather than a change the file may not have.
func TestUploadReadFailed(t *testing.T) {
	cut := make(chan error, 1)
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, r.Body)
		cut <- err
	})
	content := bytes.Repeat([]byte("x"), 64<<10)
	reading := &fs.PathError{Op: "read", Path: "test.bin", Err: errors.New("input/output error")}
	looking := &fs.PathError{Op: "fstat", Path: "test.bin", Err: errors.New("input/output error")}
	for _, tc := range []struct {
		what    string
		file    *testFile
		failing error
	}{
		{"read", &testFile{content: content, mode: 0o644, fails: reading}, reading},
		{"look once read", &testFile{content: content, mode: 0o644, lookFails: looking}, looking},
	} {
		_, err := Upload(context.Background(), nil, client, server, tc.file, "/x", UploadOptions{})
		var failed *TransferError
		if !errors.Is(err, ErrRead) || !errors.As(err, &failed) || failed.Reason != tc.failing {
			t.Errorf("%s failing: expected ErrRead, its reason that error, got %v", tc.what, err)
		}
		if err := <-cut; err == nil {
			t.Errorf("%s failing: expected ratd to see the body cut", tc.what)
		}
	}
}

// TestUploadCancelled guards the two signals stopping an upload. A cancel (its channel closed),
// before the end of the file is sent, cuts the upload at once, even while its connection stalls
// (ratd reading nothing more), and ratd sees it cut; once the whole file is sent, ratd may be
// writing it, and Upload waits for its answer and returns it, rather than leave unknown whether
// the file was written. Its context cuts it whatever was sent, nobody waiting for that answer, a
// cancel having come first or not: a cancel waiting for the answer leaves the context to stop it.
// A stop coming once ratd answered the file written is too late: that answer is returned.
func TestUploadCancelled(t *testing.T) {
	t.Run("before the end", func(t *testing.T) {
		started, release, cut := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.ReadFull(r.Body, make([]byte, 1024)); err != nil {
				t.Error(err)
			}
			close(started)
			// nothing more read: the buffers of the connection fill, and the client blocks writing
			<-release
			_, err := io.Copy(io.Discard, r.Body)
			cut <- err
		})
		// more than the buffers of a connection hold
		file := &testFile{size: 256 << 20, mode: 0o644}
		cancel := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := Upload(context.Background(), cancel, client, server, file, "/x", UploadOptions{})
			done <- err
		}()
		<-started
		close(cancel)
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("expected the upload canceled, got %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the cancel did not cut the upload at once")
		}
		close(release)
		if err := <-cut; err == nil {
			t.Error("expected ratd to see the body cut")
		}
	})
	t.Run("after the end", func(t *testing.T) {
		received, answer := make(chan struct{}), make(chan struct{})
		server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
			}
			close(received)
			<-answer
			w.Header().Set(HeaderMode, "0644")
			w.WriteHeader(http.StatusCreated)
		})
		cancel := make(chan struct{})
		type outcome struct {
			up  *Uploaded
			err error
		}
		done := make(chan outcome, 1)
		go func() {
			up, err := Upload(context.Background(), cancel, client, server, &testFile{content: []byte("whole"),
				mode: 0o644}, "/x", UploadOptions{})
			done <- outcome{up, err}
		}()
		<-received
		close(cancel)
		close(answer)
		if o := <-done; o.err != nil || o.up.Replaced || o.up.Sent != 5 {
			t.Errorf("expected the answer of ratd once the file was sent whole, got %+v, %v", o.up, o.err)
		}
	})
	for _, canceled := range []bool{false, true} {
		name := "stopped after the end"
		if canceled {
			name = "canceled, then stopped, after the end"
		}
		t.Run(name, func(t *testing.T) {
			received, answer := make(chan struct{}), make(chan struct{})
			server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error(err)
				}
				close(received)
				// slow to answer, as a ratd writing on a file system that does not answer
				select {
				case <-answer:
				case <-r.Context().Done():
				}
			})
			t.Cleanup(func() { close(answer) })
			ctx, stop := context.WithCancelCause(context.Background())
			cancel := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				_, err := Upload(ctx, cancel, client, server, &testFile{content: []byte("whole"), mode: 0o644}, "/x",
					UploadOptions{})
				done <- err
			}()
			<-received
			if canceled {
				close(cancel)
				select {
				case err := <-done:
					t.Fatalf("canceled once sent whole: expected the upload to wait for the answer, got %v", err)
				case <-time.After(200 * time.Millisecond):
				}
			}
			stopping := errors.New("client stopping")
			stop(stopping)
			select {
			case err := <-done:
				if !errors.Is(err, stopping) {
					t.Errorf("expected the upload stopped, the cause of its context, got %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("stopped once sent whole: the upload still waits for the answer of ratd")
			}
		})
	}
	t.Run("stopped once answered", func(t *testing.T) {
		server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
			}
			w.Header().Set(HeaderMode, "0644")
			w.WriteHeader(http.StatusCreated)
		})
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		client.Transport = stopOnAnswer{inner: client.Transport, stop: stop}
		up, err := Upload(ctx, nil, client, server, &testFile{content: []byte("whole"), mode: 0o644}, "/x", UploadOptions{})
		if err != nil || up.Replaced || up.Sent != 5 {
			t.Errorf("stopped once ratd answered the file written: expected that answer, too late to stop, got %+v, %v",
				up, err)
		}
	})
}

// testStream is a stream to upload, what a command writes into a pipe: the reader of an io.Pipe,
// which the test writes into, recording its reads and its close, and whether a read came before
// the go-ahead its goAhead records.
type testStream struct {
	r *io.PipeReader
	// ahead tells goAhead was called, and how many times
	ahead atomic.Int32
	// mu guards the fields below
	mu        sync.Mutex
	reads     int
	readEarly bool
	closed    bool
}

// newTestStream returns a stream to upload, and the writer of its pipe.
func newTestStream() (*testStream, *io.PipeWriter) {
	r, w := io.Pipe()
	return &testStream{r: r}, w
}

func (s *testStream) Read(p []byte) (int, error) {
	s.mu.Lock()
	s.reads++
	s.readEarly = s.readEarly || s.ahead.Load() == 0
	s.mu.Unlock()
	return s.r.Read(p)
}

func (s *testStream) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return s.r.Close()
}

// goAhead is the goAhead of an upload of s.
func (s *testStream) goAhead() {
	s.ahead.Add(1)
}

// state returns the reads of s, whether one came before the go-ahead, and whether s was closed.
func (s *testStream) state() (reads int, early, closed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads, s.readEarly, s.closed
}

// uploadOutcome is what an upload returned.
type uploadOutcome struct {
	up  *Uploaded
	err error
}

// startStream uploads s to path in the background, with ctx and cancel, and returns its outcome
// once it returned.
func startStream(ctx context.Context, cancel <-chan struct{}, client *http.Client, server string, s *testStream,
	path string) <-chan uploadOutcome {
	done := make(chan uploadOutcome, 1)
	go func() {
		up, err := UploadStream(ctx, cancel, client, server, s, 0o600, path, UploadOptions{}, s.goAhead)
		done <- uploadOutcome{up, err}
	}()
	return done
}

// outcomeSoon returns the outcome of an upload, failing the test unless it comes within a bound.
func outcomeSoon(t *testing.T, done <-chan uploadOutcome) uploadOutcome {
	t.Helper()
	select {
	case o := <-done:
		return o
	case <-time.After(10 * time.Second):
		t.Fatal("the upload did not return")
		return uploadOutcome{}
	}
}

// writeAll writes data into w, then closes it with end (its end of stream when nil), in the
// background, the returned channel telling the error of the writes.
func writeAll(w *io.PipeWriter, data []byte, end error) <-chan error {
	written := make(chan error, 1)
	go func() {
		_, err := w.Write(data)
		_ = w.CloseWithError(end)
		written <- err
	}()
	return written
}

// TestUploadStream guards an upload of a stream as ratd expects it: the request of a file upload,
// the permission bits given, the stream whole once its source ended, Sent telling its bytes; goAhead
// called once, once ratd went ahead (its first read of the body), and before any read of the
// stream; the stream closed once the upload returned. An empty stream is an empty file.
func TestUploadStream(t *testing.T) {
	content := bytes.Repeat([]byte("stream\n"), 200_000)
	var aheadAtFirstRead atomic.Int32
	var current atomic.Pointer[testStream]
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		path, _ := DecodePath(r.Header.Get(HeaderPath))
		if r.Method != http.MethodPost || r.URL.Path != UploadPath || len(r.TransferEncoding) != 1 ||
			r.TransferEncoding[0] != "chunked" || r.Header.Get(HeaderMode) != "0600" ||
			r.Header.Get(HeaderOverwrite) != "true" && path == "/x" {
			t.Errorf("unexpected request: %s %s, %v, %v", r.Method, r.URL.Path, r.TransferEncoding, r.Header)
		}
		// slow to go ahead: a goAhead called before would show
		time.Sleep(50 * time.Millisecond)
		aheadAtFirstRead.Store(current.Load().ahead.Load())
		body, err := io.ReadAll(r.Body)
		expected := content
		if path == "/empty" {
			expected = nil
		}
		if err != nil || !bytes.Equal(body, expected) {
			t.Errorf("%s: expected the stream whole, got %d bytes, %v", path, len(body), err)
		}
		w.Header().Set(HeaderMode, "0600")
		w.WriteHeader(http.StatusCreated)
	})
	for _, tc := range []struct {
		path string
		data []byte
	}{
		{"/x", content},
		{"/empty", nil},
	} {
		s, w := newTestStream()
		current.Store(s)
		written := writeAll(w, tc.data, nil)
		done := make(chan uploadOutcome, 1)
		go func() {
			up, err := UploadStream(context.Background(), nil, client, server, s, 0o600, tc.path,
				UploadOptions{Overwrite: tc.path == "/x"}, s.goAhead)
			done <- uploadOutcome{up, err}
		}()
		o := outcomeSoon(t, done)
		if o.err != nil || *o.up != (Uploaded{Mode: 0o600, ModeTold: true, Sent: int64(len(tc.data))}) {
			t.Errorf("%s: expected the file created, got %+v, %v", tc.path, o.up, o.err)
		}
		if err := <-written; err != nil {
			t.Errorf("%s: expected the stream taken whole, got %v", tc.path, err)
		}
		reads, early, closed := s.state()
		if aheadAtFirstRead.Load() != 0 || s.ahead.Load() != 1 || early || reads == 0 || !closed {
			t.Errorf("%s: expected goAhead once, after ratd went ahead and before any read of the stream, then the "+
				"stream closed: goAhead before ratd read %d, calls %d, reads %d, a read before %v, closed %v", tc.path,
				aheadAtFirstRead.Load(), s.ahead.Load(), reads, early, closed)
		}
	}
}

// TestUploadStreamRefused guards a refusal of ratd from the headers alone, before its go-ahead: a
// Refusal with its sentence, goAhead never called, the stream never read, and closed.
func TestUploadStreamRefused(t *testing.T) {
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(HeaderVersion, "v1")
		http.Error(w, "/x exists: set overwrite to replace it.", http.StatusPreconditionFailed)
	})
	s, _ := newTestStream()
	o := outcomeSoon(t, startStream(context.Background(), nil, client, server, s, "/x"))
	var refused *Refusal
	if !errors.As(o.err, &refused) || refused.Text != "/x exists: set overwrite to replace it." {
		t.Errorf("expected the refusal of ratd, got %v", o.err)
	}
	if reads, _, closed := s.state(); s.ahead.Load() != 0 || reads != 0 || !closed {
		t.Errorf("expected no goAhead, the stream never read, and closed: goAhead %d, reads %d, closed %v",
			s.ahead.Load(), reads, closed)
	}
}

// TestUploadStreamFailing guards a stream whose source fails (its writer closing it with an error):
// the body ends with that error instead of its end, ratd seeing it cut, and UploadStream fails with
// a TransferError of kind ErrRead, its reason that error.
func TestUploadStreamFailing(t *testing.T) {
	cut := make(chan error, 1)
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, r.Body)
		cut <- err
	})
	s, w := newTestStream()
	failing := errors.New("the pipe failed")
	writeAll(w, bytes.Repeat([]byte("x"), 64<<10), failing)
	o := outcomeSoon(t, startStream(context.Background(), nil, client, server, s, "/x"))
	var failed *TransferError
	if !errors.Is(o.err, ErrRead) || !errors.As(o.err, &failed) || failed.Reason != failing {
		t.Errorf("expected ErrRead, its reason the error of the stream, got %v", o.err)
	}
	select {
	case err := <-cut:
		if err == nil {
			t.Error("expected ratd to see the body cut")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ratd never saw the end of the body")
	}
}

// TestUploadStreamCancelled guards the two signals on a stream. A cancel while a read of the stream
// waits for its writer returns at once, context.Canceled rather than the error of that read, the
// stream closed (its writer told so), ratd seeing the body cut; ctx ending then returns at once
// too, its cause, the stream closed. Once the stream ended whole, a cancel waits for the answer of
// ratd and returns it, while ctx cuts it, returning its cause.
func TestUploadStreamCancelled(t *testing.T) {
	t.Run("while a read waits", func(t *testing.T) {
		reading, cut := make(chan struct{}), make(chan error, 1)
		server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
			close(reading)
			_, err := io.Copy(io.Discard, r.Body)
			cut <- err
		})
		s, w := newTestStream()
		cancel := make(chan struct{})
		done := startStream(context.Background(), cancel, client, server, s, "/x")
		returnedSoon(t, "the go-ahead", reading)
		waitFor(t, "a read of the stream", func() bool { reads, _, _ := s.state(); return reads > 0 })
		close(cancel)
		if o := outcomeSoon(t, done); !errors.Is(o.err, context.Canceled) {
			t.Errorf("expected the upload canceled, got %v", o.err)
		}
		if _, _, closed := s.state(); !closed {
			t.Error("expected the stream closed")
		}
		if _, err := w.Write([]byte("late")); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("expected the writer of the stream told it closed, got %v", err)
		}
		select {
		case err := <-cut:
			if err == nil {
				t.Error("expected ratd to see the body cut")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("ratd never saw the end of the body")
		}
	})
	t.Run("stopped while a read waits", func(t *testing.T) {
		reading := make(chan struct{})
		server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
			close(reading)
			_, _ = io.Copy(io.Discard, r.Body)
		})
		s, w := newTestStream()
		ctx, stop := context.WithCancelCause(context.Background())
		defer stop(nil)
		done := startStream(ctx, nil, client, server, s, "/x")
		returnedSoon(t, "the go-ahead", reading)
		waitFor(t, "a read of the stream", func() bool { reads, _, _ := s.state(); return reads > 0 })
		stopping := errors.New("client stopping")
		stop(stopping)
		if o := outcomeSoon(t, done); !errors.Is(o.err, stopping) {
			t.Errorf("expected the upload stopped, the cause of its context, got %v", o.err)
		}
		if _, err := w.Write([]byte("late")); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("expected the writer of the stream told it closed, got %v", err)
		}
	})
	t.Run("once whole", func(t *testing.T) {
		received, answer := make(chan struct{}), make(chan struct{})
		server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			close(received)
			select {
			case <-answer:
			case <-r.Context().Done():
				return
			}
			w.Header().Set(HeaderMode, "0600")
			w.WriteHeader(http.StatusCreated)
		})
		s, w := newTestStream()
		writeAll(w, []byte("whole"), nil)
		cancel := make(chan struct{})
		done := startStream(context.Background(), cancel, client, server, s, "/x")
		returnedSoon(t, "the stream received", received)
		close(cancel)
		select {
		case o := <-done:
			t.Fatalf("canceled once whole: expected the upload to wait for the answer, got %+v, %v", o.up, o.err)
		case <-time.After(200 * time.Millisecond):
		}
		close(answer)
		if o := outcomeSoon(t, done); o.err != nil || o.up.Sent != 5 {
			t.Errorf("expected the answer of ratd once the stream was whole, got %+v, %v", o.up, o.err)
		}
	})
	t.Run("stopped once whole", func(t *testing.T) {
		received := make(chan struct{})
		server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			close(received)
			<-r.Context().Done()
		})
		s, w := newTestStream()
		writeAll(w, []byte("whole"), nil)
		ctx, stop := context.WithCancelCause(context.Background())
		defer stop(nil)
		done := startStream(ctx, nil, client, server, s, "/x")
		returnedSoon(t, "the stream received", received)
		stopping := errors.New("client stopping")
		stop(stopping)
		if o := outcomeSoon(t, done); !errors.Is(o.err, stopping) {
			t.Errorf("expected the upload stopped, the cause of its context, got %v", o.err)
		}
	})
}

// TestUploadStreamCut guards a stream whose connection is lost: once ratd gave its go-ahead, before
// the end of the stream, a TransferError of kind ErrCut, the stream closed, its writer told; once
// the stream was whole, of kind ErrAnswerLost.
func TestUploadStreamCut(t *testing.T) {
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		path, _ := DecodePath(r.Header.Get(HeaderPath))
		if path == "/whole" {
			_, _ = io.Copy(io.Discard, r.Body)
		} else {
			_, _ = io.ReadFull(r.Body, make([]byte, 1024))
		}
		hangUp(t, w)
	})
	s, w := newTestStream()
	// more than the buffers of a connection hold, written until the stream is closed
	written := make(chan error, 1)
	go func() {
		chunk := make([]byte, 64<<10)
		for range 1024 {
			if _, err := w.Write(chunk); err != nil {
				written <- err
				return
			}
		}
		written <- w.Close()
	}()
	if o := outcomeSoon(t, startStream(context.Background(), nil, client, server, s, "/go-ahead")); !errors.Is(o.err, ErrCut) {
		t.Errorf("cut once ratd went ahead: expected ErrCut, got %v", o.err)
	}
	select {
	case err := <-written:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("expected the writer of the stream told it closed, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the writer of the stream was never told")
	}
	s, w = newTestStream()
	writeAll(w, []byte("whole"), nil)
	if o := outcomeSoon(t, startStream(context.Background(), nil, client, server, s, "/whole")); !errors.Is(o.err, ErrAnswerLost) {
		t.Errorf("lost once whole: expected ErrAnswerLost, got %v", o.err)
	}
}

// TestUploadStreamConnectionLost guards the connection of a stream lost once ratd went ahead while
// nobody writes into it, a read of the stream waiting. With a client whose connections are watched,
// as those of HTTPClient are, the upload returns at once, of kind ErrCut, the stream closed, its
// writer told at its next write. With another client, net/http holds the upload for as long as
// that read waits, which is why the connections are watched: it returns only once the writer
// writes. Should that part fail, net/http no longer holding the upload, the watch has no reason
// left.
func TestUploadStreamConnectionLost(t *testing.T) {
	// start starts an upload of a stream to a ratd giving its go-ahead, then closing the connection
	// once a read of the stream waits
	start := func(t *testing.T, watched bool) (*io.PipeWriter, *testStream, <-chan uploadOutcome) {
		hang := make(chan struct{})
		server, transport := fakeRatdTransport(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusContinue)
			<-hang
			hangUp(t, w)
		})
		// before the fake stops, which waits for its handler
		release := sync.OnceFunc(func() { close(hang) })
		t.Cleanup(release)
		if watched {
			watchConnections(transport)
		}
		s, w := newTestStream()
		done := startStream(context.Background(), nil, &http.Client{Transport: transport}, server, s, "/dst")
		waitFor(t, "a read of the stream", func() bool { reads, _, _ := s.state(); return reads == 1 })
		release()
		return w, s, done
	}
	t.Run("watched", func(t *testing.T) {
		w, s, done := start(t, true)
		if o := outcomeSoon(t, done); !errors.Is(o.err, ErrCut) {
			t.Errorf("expected ErrCut, got %v", o.err)
		}
		if _, _, closed := s.state(); !closed {
			t.Error("expected the stream closed")
		}
		if _, err := w.Write([]byte("late")); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("expected the writer of the stream told it closed, got %v", err)
		}
	})
	t.Run("another client", func(t *testing.T) {
		w, _, done := start(t, false)
		select {
		case o := <-done:
			t.Fatalf("expected the upload held until the read of its stream returns, it returned %v", o.err)
		case <-time.After(300 * time.Millisecond):
		}
		go func() { _, _ = w.Write([]byte("late")) }()
		if o := outcomeSoon(t, done); !errors.Is(o.err, ErrCut) {
			t.Errorf("expected ErrCut once the writer wrote, got %v", o.err)
		}
	})
}

// returnedSoon fails the test unless done is closed within a bound.
func returnedSoon(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: never came", what)
	}
}

// waitFor fails the test unless condition comes true within a bound.
func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !condition(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: never came", what)
		}
	}
}

// TestUploadStreamRefusedMidway guards ratd refusing a stream midway (a disk full) while its writer
// writes nothing more: the refusal is told at once, rather than once the writer wrote again. Go's
// server answers a request that asked for a go-ahead without reading more of its body, where it
// first reads up to 256 KiB more of another (see startPipeUpload): a stream whose writer waits
// would hold the answer for as long.
func TestUploadStreamRefusedMidway(t *testing.T) {
	server, client := fakeRatd(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadFull(r.Body, make([]byte, 1000))
		w.Header().Set(HeaderVersion, "v1")
		http.Error(w, "Writing /dst failed: no space left on device.", http.StatusInsufficientStorage)
	})
	s, w := newTestStream()
	done := startStream(context.Background(), nil, client, server, s, "/dst")
	if _, err := w.Write(make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	var refused *Refusal
	if o := outcomeSoon(t, done); !errors.As(o.err, &refused) || refused.Status != http.StatusInsufficientStorage {
		t.Errorf("expected the refusal of ratd, got %v", o.err)
	}
	if _, err := w.Write([]byte("late")); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("expected the writer of the stream told it closed, got %v", err)
	}
}
