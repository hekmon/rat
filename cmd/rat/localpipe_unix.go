//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"syscall"

	"github.com/hekmon/rat/connect"
	"github.com/hekmon/rat/internal/pipe"
)

// noLocalPipes is empty on Unix, where rat makes its local pipes (see localpipe_other.go).
const noLocalPipes = ""

// runDownloadIntoPipe runs j, a download of a remote file into a pipe rat makes at its local path,
// and tells how it ended. The order is the contract's:
//
//   - The pipe is made first (P1), where nothing may be, refused otherwise with nothing touched; only
//     then is ratd asked, a plain file download, its refusal, or ratd not reached, removing the pipe
//     made: an opening that fails leaves nothing (P2). Then the job is ready (see await).
//   - The pump waits in the open of its end for a command, then copies the body into the pipe: read
//     only once a command opened the pipe, nothing of it is taken before (Q22), a cut meanwhile seen
//     as the command reads.
//   - The body ended whole, all of it written: Done, the name removed, then the end closed, the
//     command seeing the end of its input (P4). The command leaving first: Stopped.
//   - The link lost, ratd's trailer telling a failure, or a size that is not the one told: Broken
//     (P5). The name is removed at once (P9), the end kept open, the command seeing no end: the job
//     does not end, it holds that end, known by its paths (P8), every call told it broken, until a
//     cancel closes it or rat stops.
//   - A cancel, or rat stopping (Q5), closes the side of rat at once, whatever the command does
//     (P12): the read of the body cut by ctx first, then closing set, the other end opened only if
//     no command had, the name removed before any end is closed (P9), then the pump's end awaited,
//     then the ends closed, the command seeing the end of its input after the bytes told (Q2).
//
// ctx is the context of the job, which a cancel and rat stopping end; it is also the context of the
// request to ratd, whose body a read then stops waiting for.
func (t *transfers) runDownloadIntoPipe(ctx context.Context, j *job) (string, bool, bool) {
	q := j.request
	p := pipe.New(t.fullPath(q.local))
	if refused := t.makePipe(p, q.local); refused != "" {
		return refused, true, false
	}
	defer p.Unpin()
	download, err := connect.StartDownload(ctx, t.client, t.server, q.remote, connect.DownloadOptions{})
	if err != nil {
		t.removePipe(p)
		if ctx.Err() != nil && j.cancelWasAsked() {
			// nothing is held on ratd's side for a file: the request cut is the whole close
			return fmt.Sprintf("Closed the portal from %s to %s before ratd answered its opening: the pipe is "+
				"deleted. No command had opened it.", q.remote, q.local), false, true
		}
		text, isError, canceled := t.failureText(j, err)
		return text + fmt.Sprintf(" The pipe made at %s is deleted: nothing is left.", q.local), isError, canceled
	}
	defer download.Close()
	j.size.Store(download.Size)
	// moved follows the bytes written into the pipe, the pump counting them (P11), not those read
	// from ratd: brought up to date at each read of the body, past the write of the read before,
	// and as a call looks (see syncMoved)
	var movingMu sync.Mutex
	j.moving = func() {
		movingMu.Lock()
		defer movingMu.Unlock()
		if n := p.Moved() - j.moved.Load(); n > 0 {
			j.count(int(n))
		}
	}
	close(j.ready)
	ended := make(chan pipe.End, 1)
	go p.PumpInto(movingBody{download: download, job: j}, ended)
	var end pipe.End
	reached := true
	select {
	case end = <-ended:
	case <-ctx.Done():
		end, reached = t.leavePipe(p, ended)
	}
	// P9: the name first, whatever the end (left by leavePipe already, or not the pipe made)
	t.removePipe(p)
	j.moving()
	closeEnd := func() {
		if reached && end.File != nil {
			_ = end.File.Close()
		}
	}
	switch {
	case ctx.Err() != nil && (!reached || end.Left || end.LinkErr != nil):
		// closed: a cancel, or rat stopping; a read of the body failing then is the cut of ctx
		closeEnd()
		return closedPipeText(j, p, ""), false, true
	case end.LinkErr != nil:
		cause := brokenCause(end.LinkErr)
		j.brokenText = fmt.Sprintf("The portal from %s to %s is broken after %s of %s were written into the pipe. "+
			"%s The pipe is deleted, but a command reading it still waits, having seen no end of its input: stop it "+
			"in its shell, then call %s again with cancel to close the portal.", q.remote, q.local,
			sizeText(p.Moved()), sizeText(download.Size), cause, q.tool)
		t.logger.Info("portal broken", "direction", q.tool, "local", q.local, "remote", q.remote, "bytes", p.Moved(),
			"error", end.LinkErr)
		close(j.broken)
		// P5: the job holds the end open, the command seeing no end, until a cancel or rat stopping
		<-ctx.Done()
		closeEnd()
		return closedPipeText(j, p, cause), false, true
	case end.NotMade:
		closeEnd()
		return fmt.Sprintf("%s is no longer the pipe of the portal: something took its place before a command opened "+
			"it, left as it is. Nothing was written.", q.local), true, false
	case errors.Is(end.PipeErr, syscall.EPIPE):
		closeEnd()
		return fmt.Sprintf("The command reading %s left before the end of the stream, after %s of %s were written into "+
			"the pipe: read why in its shell. The pipe is deleted.", q.local, sizeText(p.Moved()),
			sizeText(download.Size)), true, false
	case end.PipeErr != nil:
		closeEnd()
		text := t.localFailure(end.PipeErr, "Writing the pipe", q.local) + " The pipe is deleted."
		if p.Opened() {
			text += fmt.Sprintf(" A command still reading it saw the end of its input after %s of %s, which is not "+
				"the whole stream.", sizeText(p.Moved()), sizeText(download.Size))
		}
		return text, true, false
	}
	closeEnd()
	// Q4: delivered, not used
	return fmt.Sprintf("Delivered %s into %s (%s): all of it was written into the pipe, and the command reading it "+
		"saw the end of its input; the pipe is deleted. Its exit status tells what it made of it.", q.remote, q.local,
		sizeText(p.Moved())), false, false
}

// movingBody is the body of a download into a local pipe, read by the pump, bringing the bytes
// moved of its job up to date at each read (see runDownloadIntoPipe).
type movingBody struct {
	download *connect.Download
	job      *job
}

func (b movingBody) Read(p []byte) (int, error) {
	b.job.moving()
	return b.download.Read(p)
}

// makePipe makes p, the pipe of a portal at local, where nothing may be, and pins it, telling why
// it could not: something there, refused, nothing touched (Q9: a pipe left by a rat killed too, rat
// deleting no pipe it did not make); the path taken between the pipe made and its pin, left as it
// is, not the pipe made; anything else as the system tells it, the pipe made then removed. No
// directory is made for a pipe (P1).
func (t *transfers) makePipe(p *pipe.Pipe, local string) string {
	if err := p.Make(); err != nil {
		switch {
		case errors.Is(err, fs.ErrExist):
			return fmt.Sprintf("%s exists: rat makes the pipe of a portal itself, at a path where nothing is, and "+
				"touched nothing there. A pipe left there by a rat that was killed is removed by hand.", local)
		case errors.Is(err, fs.ErrNotExist):
			return t.localFailure(err, "Making the pipe", local) + " Its directory must exist: none is made for a pipe."
		}
		return t.localFailure(err, "Making the pipe", local)
	}
	err := p.Pin()
	switch {
	case errors.Is(err, pipe.ErrTaken):
		// not removed: what is there now is not the pipe made
		return fmt.Sprintf("%s was taken by something else as rat made its pipe there: nothing was opened.", local)
	case err != nil:
		t.removePipe(p)
		return t.localFailure(err, "Making the pipe", local)
	}
	return ""
}

// removePipe deletes p, if its path still names it: another file put there is not rat's to delete.
func (t *transfers) removePipe(p *pipe.Pipe) {
	if err := p.Remove(); err != nil {
		t.logger.Warn("failed to delete the pipe of a portal", "path", p.Path(), "error", err)
	}
}

// leavePipe leaves the pump of p, the context of its request ended, a read of the body then
// returning: closing set, the other end opened if no command had opened the pipe, which releases the
// pump waiting in its open, the name removed, then the pump's end awaited and the other end closed.
// It returns how the pump ended, the caller closing its end; or, the other end out of reach (the
// pipe removed by someone else, Q16), the pump abandoned, closing its own end once it ends, false
// then unless it had ended already: a cancel and a stop never wait for a command.
func (t *transfers) leavePipe(p *pipe.Pipe, ended chan pipe.End) (pipe.End, bool) {
	p.SetClosing()
	// closing set, opened is final: the pump sets it only while closing is not
	var other *pipe.Other
	if !p.Opened() {
		if other = p.OtherEnd(); other == nil {
			t.removePipe(p)
			t.logger.Warn("the pipe of a portal could not be reached to end its wait: left to its command", "path",
				p.Path())
			return p.Abandon(ended)
		}
	}
	t.removePipe(p)
	// past its open, the pump leaves within pipe.RoomWait (see pipe.Pipe.PumpInto)
	end := <-ended
	if other != nil {
		other.Close()
	}
	return end, true
}

// brokenCause tells why a download into a local pipe broke, err being how the read of its body
// failed: ratd's sentence from its trailer (the file changed, a read failing, ratd stopping), the
// link cut, or the body shorter than the size told.
func brokenCause(err error) string {
	var refused *connect.Refusal
	var failed *connect.TransferError
	switch {
	case errors.As(err, &refused):
		return refused.Text
	case errors.As(err, &failed):
		return fmt.Sprintf("The copy was cut: %s.", sentence(failed.Reason))
	}
	return sentence(err) + "."
}

// closedPipeText tells the portal of j into p closed, a cancel asked (or rat stopping, told to
// nobody): its pipe deleted, and what the command reading saw (P11), none having opened it, or the
// end of its input after the bytes written, a stream that was not whole unless all of the file was
// written (Q2). cause, when the portal was broken first, tells why, the cut told with the close.
func closedPipeText(j *job, p *pipe.Pipe, cause string) string {
	q := j.request
	moved, size := p.Moved(), j.size.Load()
	text := fmt.Sprintf("Closed the portal from %s to %s: the pipe is deleted.", q.remote, q.local)
	if cause != "" {
		text = fmt.Sprintf("The portal from %s to %s was broken after %s of %s were written into the pipe. %s Closed "+
			"it, as asked: the pipe is deleted.", q.remote, q.local, sizeText(moved), sizeText(size), cause)
	}
	switch {
	case !p.Opened():
		return text + " No command had opened it."
	case moved < size:
		return text + fmt.Sprintf(" A command still reading it saw the end of its input after %s of %s, which is not "+
			"the whole stream: stop it if it still runs, and do not trust what it made of them.", sizeText(moved),
			sizeText(size))
	}
	return text + fmt.Sprintf(" A command still reading it saw the end of its input after all %s of the file, "+
		"before ratd told it complete: check what it made of it.", sizeText(size))
}
