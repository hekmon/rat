package connect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/hekmon/rat/internal/stamp"
)

// Uploaded is what ratd answered an upload it wrote.
type Uploaded struct {
	// Replaced tells an existing file was replaced (204), rather than created (201).
	Replaced bool
	// InPlace tells ratd wrote into the file replaced ([HeaderInPlace] in its answer), rather than
	// put a new file in its place.
	InPlace bool
	// Mode is the permission bits of the file as written: those sent minus the umask of ratd for
	// a file created, the nine of the file it replaced otherwise; nothing unless ModeTold.
	Mode fs.FileMode
	// ModeTold tells ratd told Mode ([HeaderMode]): an answer whose mode can not be read is still
	// the file written, which its status tells, rather than a failure of the upload.
	ModeTold bool
	// Sent is the size of the file sent, in bytes.
	Sent int64
	// Note is what ratd tells the agent of the file it wrote, often nothing: for a file created,
	// the directories it created for it (the body of its 201); for a file replaced, the setuid or
	// setgid bit it had and lost ([HeaderNote]).
	Note string
}

// UploadOptions are how an upload writes its file: the zero value refuses an existing file.
type UploadOptions struct {
	// Overwrite replaces an existing file ([HeaderOverwrite]).
	Overwrite bool
	// InPlace writes into the file it replaces, rather than put a new file in its place
	// ([HeaderInPlace]): it keeps the hard links, owner and extended attributes of the file, and
	// needs no write permission on its directory, the file's own deciding instead, but a body cut
	// short leaves it partly written. It applies to a file replaced only, with Overwrite: a missing
	// file is created all or nothing.
	InPlace bool
}

// Upload copies src, a regular file the caller opened, to path on the machine of the ratd at
// server, HOST:PORT, through client (see [HTTPClient]), replacing an existing file with overwrite
// only, as options tell, and returns what ratd wrote. The permission bits of src are sent; its
// bytes are counted by its own reads, for a caller wrapping it to tell progress.
//
// It is all or nothing on ratd's side, unless options.InPlace writes into a file it replaces: ratd
// writes the file once received whole, and writes nothing of an upload cut before its end, where
// one in place leaves the file partly written. What its headers alone refuse is refused before any
// byte is sent, client waiting for the go-ahead of ratd ([HTTPClient] waits for it however long
// ratd takes). A refusal or failure of ratd is a [Refusal], with the sentence ratd wrote for the
// agent; [ErrNoTransfers] tells a ratd older than the transfers; a [TransferError] of kind
// [ErrCut] the connection lost once ratd gave its go-ahead, before the end of the file; of kind
// [ErrAnswerLost] lost once the file was sent whole, before ratd answered, ratd then possibly
// writing it.
//
// src is stamped when opened and once read (see package stamp): a file that changed meanwhile (a
// log still written, a build output) ends the body with an error instead of its end, and Upload
// fails with [ErrChanged], the upload cut. A file read past its size when opened fails so
// at once, rather than once it stops growing: one written faster than the link would otherwise be
// sent for as long as it grows, filling the disk of ratd. A read of src failing, or the look at it
// once read, ends it so too, Upload failing with a [TransferError] of kind [ErrRead], its reason
// that error.
//
// Two signals stop an upload. Closing cancel (unless nil), as an agent cancels, cuts it, Upload
// returning [context.Canceled], unless the whole file was sent: from then on, ratd may be writing
// it, and Upload waits for its answer and returns it, so that a cancel never leaves unknown
// whether the file was written. The choice is made at one point, when the end of the file is about
// to be sent. Cancelling ctx cuts the upload whatever was sent, a cancel having come first or not,
// returning its cause: nobody waits for the answer any more (a client stopping); once ratd
// answered the file written, it is too late, and Upload returns that answer. One signal would not
// do: a context is done once, and a cancel waiting for the answer would leave a stop coming next
// unseen. Either cuts the connection at once, even stalled, but net/http returns from a request
// only once the read of its body under way returns: a read of src blocked (a file system not
// answering) delays it.
func Upload(ctx context.Context, cancel <-chan struct{}, client *http.Client, server string, src fs.File,
	path string, options UploadOptions) (*Uploaded, error) {
	info, err := src.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("upload of %s: not a regular file", info.Name())
	}
	return upload(ctx, cancel, client, server, fileBody(src, info), info.Mode(), path, options, nil)
}

// UploadStream copies src, a stream with no size (what a command writes into a pipe), to path on
// the machine of the ratd at server, as [Upload] copies a file: the same request, the same
// outcomes and errors, the same two signals with the same meaning, mode being the permission bits
// sent, those a new file gets minus the umask of ratd. The end of src (io.EOF) is the end of the
// stream, which makes it whole: there is no size to check it against, nor a stamp, a stream
// having neither. Any other error of a read of src fails the body, UploadStream failing with a
// [TransferError] of kind [ErrRead], its reason that error; ratd then writes nothing, or leaves a
// file written in place partly written.
//
// goAhead, unless nil, is called once ratd gave its go-ahead, before any byte of src is read: src
// is not read before it, nor at all when ratd refuses the upload from its headers, client waiting
// for that go-ahead as [HTTPClient] does (one sending the body without it reads src at once, and
// never calls goAhead). It is called from the transport, and must return at once.
//
// src is closed by UploadStream, by the time it returns, whatever the outcome; and, when cancel or
// ctx cuts the upload, as soon as the body was failed with the cause, so that a read of src under
// way returns: net/http returns from a request only once the read of its body under way returns,
// which a stream waiting for its writer would otherwise hold for as long as nobody writes. A read of
// src under way must therefore return once src is closed (as one of an io.Pipe does); UploadStream
// then returns the cause of the cut, [context.Canceled] for a cancel, never the error of that read.
//
// The connection lost is seen the same way, nobody writing into src: with a client of [HTTPClient],
// whose connections tell when they are closed, src is closed as soon as the one of the upload is,
// and UploadStream returns as it does for any connection lost ([ErrCut], [ErrAnswerLost]). With
// another client, it is seen only once the read of src under way returns: once its writer writes,
// or ends.
func UploadStream(ctx context.Context, cancel <-chan struct{}, client *http.Client, server string, src io.ReadCloser,
	mode fs.FileMode, path string, options UploadOptions, goAhead func()) (*Uploaded, error) {
	body := &uploadBody{src: src, size: -1, closer: src}
	return upload(ctx, cancel, client, server, body, mode, path, options, goAhead)
}

// upload runs the upload of body to path, mode being the permission bits sent, as Upload and
// UploadStream tell it, calling goAhead, unless nil, once ratd gave its go-ahead. The source of
// body is closed (see uploadBody.closeSource) once a cancel or ctx failed it, and on return.
func upload(ctx context.Context, cancel <-chan struct{}, client *http.Client, server string, body *uploadBody,
	mode fs.FileMode, path string, options UploadOptions, goAhead func()) (*Uploaded, error) {
	defer body.closeSource()
	// The request is cut at once by ctx, whatever was sent, and by cancel unless the file was sent
	// whole (see uploadBody.cancel): a write blocked on a stalled connection never sees a cancel in
	// the body. It is cut by these alone, once they failed the body with why, rather than by ctx
	// itself: Upload then tells why (a cancel, a stop), rather than a connection lost. The source is
	// closed in between, for a read of it waiting to return, the request not returning before it.
	requestCtx, cut := context.WithCancel(context.WithoutCancel(ctx))
	defer cut()
	stop := context.AfterFunc(ctx, func() {
		body.cancel(context.Cause(ctx), true)
		body.closeSource()
		cut()
	})
	defer stop()
	stopCancel := afterClosed(cancel, func() {
		if body.cancel(context.Canceled, false) {
			body.closeSource()
			cut()
		}
	})
	defer stopCancel()
	// the go-ahead of ratd (100): the connection lost after it cuts the transfer ratd answered. net/http
	// calls the trace before it writes any byte of the body, so goAhead comes before the first read.
	var answered atomic.Bool
	traced := httptrace.WithClientTrace(body.watched(requestCtx), &httptrace.ClientTrace{
		Got100Continue: func() {
			answered.Store(true)
			if goAhead != nil {
				goAhead()
			}
		},
	})
	req, err := http.NewRequestWithContext(traced, http.MethodPost, transferURL(server, UploadPath), body)
	if err != nil {
		return nil, err
	}
	// chunked: its end is told by the last chunk alone, which a failing body never sends
	req.ContentLength = -1
	req.Header.Set("Content-Type", OctetStream)
	req.Header.Set("Expect", "100-continue")
	req.Header.Set(HeaderPath, EncodePath(path))
	req.Header.Set(HeaderMode, FormatMode(mode))
	req.Header.Set(HeaderOverwrite, strconv.FormatBool(options.Overwrite))
	req.Header.Set(HeaderInPlace, strconv.FormatBool(options.InPlace))
	resp, err := client.Do(req)
	// a stop coming once ratd answered the file written is too late: that answer is returned, the
	// stop cutting at most the read of its note
	done := err == nil && (resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusNoContent)
	if failure := body.failure(); failure != nil && !done {
		if err == nil {
			_ = resp.Body.Close()
		}
		return nil, failure
	}
	switch {
	case err != nil && body.whole():
		// lost once the file was sent whole: ratd may be writing it, which only its answer would
		// have told
		return nil, &TransferError{Kind: ErrAnswerLost, Reason: innermost(err)}
	case err != nil && answered.Load():
		// lost once ratd gave its go-ahead, before the end of the file: cut, ratd writing nothing,
		// or part of the file in place
		return nil, &TransferError{Kind: ErrCut, Reason: innermost(err)}
	case err != nil:
		// ratd not reached, or lost before its go-ahead
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return nil, refusal(resp)
	}
	// the file is written, which its status tells: a mode that can not be read is not a failure,
	// which a caller would tell as the file not written (canceled, ratd unreachable)
	written, modeErr := ParseMode(resp.Header.Get(HeaderMode))
	note := readText(resp.Body)
	if value := resp.Header.Get(HeaderNote); value != "" {
		note = DecodeError(value)
	}
	// an answer that can not be read tells nothing, the side of a new file
	inPlace, _ := ParseInPlace(resp.Header.Get(HeaderInPlace))
	replaced := resp.StatusCode == http.StatusNoContent
	return &Uploaded{Replaced: replaced, InPlace: replaced && inPlace, Mode: written, ModeTold: modeErr == nil,
		Sent: body.read(), Note: note}, nil
}

// errConnectionClosed fails the body of an upload whose connection was closed under it (see
// uploadBody.watched), and is the reason of the cut then told, unless net/http tells its own first.
var errConnectionClosed = errors.New("the connection was closed")

// afterClosed calls f in a goroutine of its own once c is closed, unless stop is called first: a
// nil c never closes.
func afterClosed(c <-chan struct{}, f func()) (stop func()) {
	if c == nil {
		return func() {}
	}
	stopped := make(chan struct{})
	go func() {
		select {
		case <-c:
			f()
		case <-stopped:
		}
	}()
	return func() { close(stopped) }
}

// uploadBody is the body of an upload: src, read to its end, whose end is told only if atEnd
// finds nothing wrong (a file as it was when opened), and the upload not cancelled. Otherwise the
// body ends with the error telling why, and ratd, seeing it cut, writes nothing, or leaves a file
// written in place partly written. Once its end is told, the whole file is sent: a cancel cuts the
// upload no more, its context still does (see Upload).
type uploadBody struct {
	src io.Reader
	// atEnd, unless nil, looks at src once read to its end, and returns why its end is not to be
	// told: nil for a stream, which has nothing to look at
	atEnd func() error
	// size is the size of src when opened: read past it, src grew; none for a stream (negative)
	size int64
	// closer, unless nil, is closed by closeSource, once: the source of a stream, which the upload
	// closes (see UploadStream); a file is its caller's to close
	closer    io.Closer
	closeOnce sync.Once
	// mu guards the fields below
	mu sync.Mutex
	// n counts the bytes read from src
	n int64
	// ended tells the end of the file was told: the whole file is sent
	ended bool
	// err is why the body failed: the file changed or could not be read, the upload was cancelled,
	// or its connection closed under it (errConnectionClosed)
	err error
}

// fileBody returns the body of an upload of src, a regular file looked at as info when opened: its
// end told only if it is still as it was then (see package stamp), and never read past its size.
func fileBody(src fs.File, info fs.FileInfo) *uploadBody {
	opened := stamp.Of(info)
	return &uploadBody{src: src, size: info.Size(), atEnd: func() error {
		// a look failing is a read failing, rather than a change the file may not have
		now, err := src.Stat()
		switch {
		case err != nil:
			return &TransferError{Kind: ErrRead, Reason: err}
		case !stamp.Of(now).Equal(opened):
			return ErrChanged
		}
		return nil
	}}
}

func (b *uploadBody) Read(p []byte) (n int, err error) {
	b.mu.Lock()
	err = b.err
	b.mu.Unlock()
	if err != nil {
		return 0, err
	}
	// Not under the lock: a read may block (a slow disk, a stream waiting for its writer), and a
	// cancel must not wait for it.
	n, err = b.src.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.n += int64(n)
	switch {
	case b.err != nil:
		// cancelled while reading: the error of the read, a source closed among them, is not why
		return 0, b.err
	case b.size >= 0 && b.n > b.size:
		// grown: changed, told at once rather than once it stops growing, which a file written
		// faster than the link never does
		b.err = ErrChanged
		return 0, b.err
	case err == io.EOF:
		if b.atEnd != nil {
			if b.err = b.atEnd(); b.err != nil {
				return 0, b.err
			}
		}
		b.ended = true
		return n, io.EOF
	case err != nil:
		b.err = &TransferError{Kind: ErrRead, Reason: err}
		return 0, b.err
	}
	return n, nil
}

// watched returns ctx, the context of the request b is the body of, tracing the connection of that
// request: once it is closed under the request (see watchedConn), b is failed and its source closed,
// as a cut by the upload does, for a read of a stream waiting for its writer to return, and with
// it the request, which net/http returns only then. One connection is watched, net/http trying no
// other: the body of an upload can not be sent twice. The watch ends with ctx, which the upload
// cuts by the time it returns. A connection that is not watched (a client HTTPClient did not
// build) tells nothing.
func (b *uploadBody) watched(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			closed := connectionClosed(info.Conn)
			go func() {
				select {
				case <-closed:
					b.cancel(errConnectionClosed, false)
					b.closeSource()
				case <-ctx.Done():
				}
			}()
		},
	})
}

// closeSource closes the source of b if it is its to close (closer), once.
func (b *uploadBody) closeSource() {
	if b.closer != nil {
		b.closeOnce.Do(func() { _ = b.closer.Close() })
	}
}

// cancel fails the upload with err, and tells whether it did: unless the whole file was sent,
// ratd then writing it, but with evenWhole: stopped by the context of the upload, nobody waiting
// for the answer.
func (b *uploadBody) cancel(err error, evenWhole bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ended && !evenWhole {
		return false
	}
	if b.err == nil {
		b.err = err
	}
	return true
}

// failure returns why the body failed, or nil: by itself, or cut by its upload. Its connection
// closed under it (errConnectionClosed) is no outcome of its own, and is not told here: what
// net/http returned of the request tells it, the answer ratd sent before closing, or the error of a
// connection lost, told by what was sent.
func (b *uploadBody) failure() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == errConnectionClosed {
		return nil
	}
	return b.err
}

// read returns the bytes read from src.
func (b *uploadBody) read() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.n
}

// whole tells whether the end of the file was told: the file sent whole.
func (b *uploadBody) whole() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ended
}
