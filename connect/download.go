package connect

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strconv"
)

// Download is a download under way, from [StartDownload]: the file as ratd opened it, or the
// pipe of a portal ratd made, whose bytes are still to be read, written to a writer
// ([Download.WriteTo]) or read ([Download.Read]), one or the other. It must be closed.
type Download struct {
	// Pipe tells the remote end is the pipe of a portal ([DownloadOptions]): what a command writes
	// into it, of no size known.
	Pipe bool
	// Mode is the permission bits of the file, for the caller to create the file it writes with;
	// for a pipe, 0600, those ratd makes its pipe with: a new file takes the bits of its source, as
	// from a file, what comes through a pipe made for ratd's user alone being for the caller alone
	// until it says otherwise. Rejected: 0666, as a shell redirection creates a file, a rule of
	// its own where the one of the files serves.
	Mode fs.FileMode
	// Size is the size of the file when ratd opened it: what a complete download writes; -1 for a
	// pipe, which has no size.
	Size int64
	resp *http.Response
	// body is the body of resp, keeping the error the connection failed with, told apart from how
	// the stream ended (see Read)
	body *readErrors
	// received counts the bytes read of the body; ended is the error Read returned at the end of
	// the stream, io.EOF or how it failed, returned again by every Read after it
	received int64
	ended    error
}

// DownloadOptions are what a download reads: the zero value reads a file.
type DownloadOptions struct {
	// Pipe opens a portal ([HeaderPipe]): ratd makes a named pipe at the path, where nothing may
	// be, and the download is what a command writes into it, until that command closes it.
	Pipe bool
}

// StartDownload asks the ratd at server, HOST:PORT, through client (see [HTTPClient]), for the
// file at path on its machine, and returns the download once ratd answered with the file's
// headers, before its bytes: the caller learns the permission bits to create its own file with.
// A refusal or failure of ratd is a [Refusal], with the sentence ratd wrote for the agent;
// [ErrNoTransfers] tells a ratd older than the transfers. Cancelling ctx cuts the download, until
// the download is closed.
//
// With options.Pipe, it opens a portal instead: ratd makes a named pipe at path, and its answer,
// returned here, tells the portal ready, the pipe existing and nothing having flowed yet; the body
// then carries what a command writes into the pipe, as it comes, until that command closes it.
// The answer must echo [HeaderPipe]: one without it, from a ratd older than the portals which took
// the request for a file transfer, fails with [ErrNoPortals], whatever it answered, a file sent
// from that path or a refusal. Closing the download, or cancelling ctx, cuts the link, which ratd
// takes as the end of the portal, deleting its pipe; where the system refuses that removal the pipe
// is left at its name, which ratd's log alone tells, a cut being answered by nothing.
func StartDownload(ctx context.Context, client *http.Client, server, path string, options DownloadOptions) (
	*Download, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, transferURL(server, DownloadPath), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(HeaderPath, EncodePath(path))
	if options.Pipe {
		req.Header.Set(HeaderPipe, "true")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	// Before the status: a refusal of an older ratd (no such file at the path of the pipe to make)
	// would read as the refusal of a portal. Without the version, the answer comes from a ratd
	// older than the transfers, or from its checks of the client, told as they are by refusal.
	if options.Pipe && resp.Header.Get(HeaderVersion) != "" && resp.Header.Get(HeaderPipe) != "true" {
		_ = resp.Body.Close()
		return nil, ErrNoPortals
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, refusal(resp)
	}
	if options.Pipe {
		return &Download{Pipe: true, Mode: 0o600, Size: -1, resp: resp, body: &readErrors{r: resp.Body}}, nil
	}
	mode, err := ParseMode(resp.Header.Get(HeaderMode))
	if err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	size, err := strconv.ParseInt(resp.Header.Get(HeaderSize), 10, 64)
	if err != nil || size < 0 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w %s %q: expected a size in bytes", ErrHeader, HeaderSize, resp.Header.Get(HeaderSize))
	}
	return &Download{Mode: mode, Size: size, resp: resp, body: &readErrors{r: resp.Body}}, nil
}

// WriteTo writes the file to w, and returns the bytes written, failing unless they are the whole
// file as ratd opened it: a body cut short fails with a [TransferError] of kind [ErrCut], telling
// why; a file ratd found changed while reading it, could not read, or whose size was not that of
// its content, with a [Refusal] (status 200) telling why, from the trailer of the body; a write
// failing with the error of w. What was written is then partial, for the caller to drop.
//
// From a pipe, it writes what comes as it comes, and succeeds once the command writing into the
// pipe closed it, ratd then ending the body cleanly: there is no size to check. Any other end
// fails as above: a portal closed (a cancel) or ratd stopping is told in the trailer, a
// [Refusal], unless the connection is cut first, a [TransferError] of kind [ErrCut].
func (d *Download) WriteTo(w io.Writer) (int64, error) {
	// Read alone: io.Copy given d itself would call this WriteTo back
	n, err := io.Copy(w, struct{ io.Reader }{d})
	if d.body.err != nil {
		// the connection failing is told first, whatever a write did with the bytes it brought
		return n, d.ended
	}
	return n, err
}

// Read reads the file into p, as an io.Reader, ending as WriteTo does: io.EOF once the whole file
// came as ratd opened it, from a pipe once the command writing closed it; otherwise the errors
// WriteTo fails with, a [TransferError] of kind [ErrCut] for a body cut short or shorter than the
// size told, a [Refusal] (status 200) for the trailer telling a failure. Every Read after the end
// returns the same error again. It lets a caller take the file at its own pace (a reader of a pipe,
// reading only once a command opened it), where WriteTo takes it as it comes.
func (d *Download) Read(p []byte) (int, error) {
	if d.ended != nil {
		return 0, d.ended
	}
	n, err := d.body.Read(p)
	d.received += int64(n)
	switch {
	case err == io.EOF:
		err = d.end()
	case err != nil:
		err = &TransferError{Kind: ErrCut, Reason: innermost(err)}
	}
	if err != nil {
		d.ended = err
	}
	return n, err
}

// end returns how the body, read to its end, ended: io.EOF when whole, without a trailer telling a
// failure, and of the size told for a file.
func (d *Download) end() error {
	// the trailer is read with the end of the body
	if text := d.resp.Trailer.Get(HeaderError); text != "" {
		return &Refusal{Status: d.resp.StatusCode, Text: DecodeError(text)}
	}
	if !d.Pipe && d.received != d.Size {
		return &TransferError{Kind: ErrCut, Reason: fmt.Errorf("%d bytes received of %d", d.received, d.Size)}
	}
	return io.EOF
}

// Close ends the download, cutting it if its body was not read whole.
func (d *Download) Close() error {
	return d.resp.Body.Close()
}
