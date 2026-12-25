//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sync"
	"syscall"

	"github.com/hekmon/rat/connect"
	"github.com/hekmon/rat/internal/pipe"
)

// noLocalPipes is empty on Unix, where rat makes its local pipes (see localpipe_other.go).
const noLocalPipes = ""

// pumpOpens is called as the pump of the local pipe p is about to open its end, the portal ready.
func (t *transfers) pumpOpens(p *pipe.Pipe) {
	if t.pumpOpening != nil {
		t.pumpOpening(p.Path())
	}
}

// runDownloadIntoPipe runs j, a download into a pipe rat makes at its local path, from a remote file
// or, with remote_pipe, from a pipe ratd makes at its remote path (a pipe into a pipe), and tells how
// it ended. The destination pipe goes the same way whatever the source; the source tells who closes
// ratd's side at a cancel, and the texts. The order is that of What a portal promises:
//
//   - The pipe is made first (P1), where nothing may be, refused otherwise with nothing touched and
//     ratd never asked; only then is ratd asked, a plain file download or a portal of its own. Its
//     refusal, ratd not reached, or, from a remote pipe, the opening given up after a cancel (see
//     giveUpOpening), removes the pipe made (P2): from a remote pipe, only a refusal is told to leave
//     nothing, rat knowing nothing of ratd's side otherwise. Then the job is ready (see await).
//   - The pump waits in the open of its end for a command, then copies the body into the pipe: read
//     only once a command opened the pipe, nothing of it is taken before (Q22), a cut meanwhile seen
//     as the command reads.
//   - The body ended whole, all of it written: Done, the name removed, then the end closed, the
//     command seeing the end of its input (P4). From a remote pipe, the body ends whole once the
//     command writing closed its end (Q3). The command reading leaving first: Stopped, rat then
//     cutting the link, which ratd takes as the end of its portal (a command writing into a remote
//     pipe getting a broken pipe).
//   - The link lost, ratd's trailer telling a failure (from a remote pipe: a close asked by another
//     rat, Q21, or ratd stopping), or a size that is not the one told: Broken (P5). The name is
//     removed at once (P9), the end kept open, the command seeing no end: the job does not end, it
//     holds that end, known by its paths and its server (P8), every call told it broken, until a
//     cancel closes it or rat stops.
//   - A cancel, or rat stopping (Q5), closes the side of rat at once, whatever the command does
//     (P12): the read of the body cut by ctx first, then closing set, the other end opened only if
//     the pump had not passed its open, a command it never saw then looked for (see
//     pipe.Pipe.OtherEnd), the name removed before any end is closed (P9), then the pump's end
//     awaited, then the ends closed, the command seeing the end of its input after the bytes told
//     (Q2). From a remote pipe, a cancel asks ratd to close first, then cuts ctx (see
//     closeOnCancel): ratd's trailer of that close, read before the cut, is a close too, never a
//     break.
//
// ctx is the context of the job, which a cancel and rat stopping end; it is also the context of the
// request to ratd, whose body a read then stops waiting for.
func (t *transfers) runDownloadIntoPipe(ctx context.Context, j *job) (text string, isError, canceled bool) {
	q := j.request
	p := pipe.New(t.fullPath(q.local), pipe.PumpWrites)
	if refused := t.makePipe(j, p); refused != "" {
		return refused, true, false
	}
	defer p.Unpin()
	// left is why the removal of the pipe did not clear its path, nil where it did: every ending
	// below tells its own text without saying the pipe deleted where it was not, and what was left
	// is told once at the end of whichever of them answered — the path, the reason the system gave,
	// and that a hand is what deals with whatever is there. It is appended here rather than in each
	// of those endings, which are a dozen: one answer, one telling, whichever wrote it.
	var left error
	defer func() {
		if left != nil {
			text += " " + pipe.LeftText(q.local, left)
		}
	}()
	at := t.at(q)
	download, err := connect.StartDownload(ctx, at.peer.client, at.peer.address, q.remote,
		connect.DownloadOptions{Pipe: q.remotePipe})
	if err != nil {
		left = t.removePipe(p, nil)
		if q.remotePipe {
			return t.pipeFromPipeOpeningText(j, err, left)
		}
		deleted, made := "is deleted", "is deleted: nothing is left"
		if left != nil {
			deleted, made = "could not be deleted", "could not be deleted"
		}
		if ctx.Err() != nil && j.cancelWasAsked() {
			// nothing is held on ratd's side for a file: the request cut is the whole close
			return fmt.Sprintf("Closed the portal from %s to %s before ratd answered its opening: the pipe "+
				"%s. No command had opened it.", q.remote, q.local, deleted), false, true
		}
		opening, isError, canceled := t.failureText(j, err)
		return opening + fmt.Sprintf(" The pipe made at %s %s.", q.local, made), isError, canceled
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
	// how a cancel closed ratd's side: from a remote pipe, ratd asked first, then ctx cut; from a
	// remote file, nothing is held on ratd's side, the request cut by the cancel being the whole close
	closed := func() closeAnswer { return closeAnswer{} }
	if q.remotePipe {
		closed = t.closeOnCancel(j, j.cancel)
	}
	close(j.ready)
	ended := make(chan pipe.End, 1)
	go func() {
		t.pumpOpens(p)
		p.PumpInto(movingBody{download: download, job: j}, ended)
	}()
	var end pipe.End
	reached := true
	select {
	case end = <-ended:
	case <-ctx.Done():
		end, reached, left = t.leavePipe(p, ended)
	}
	// P9: the name first, whatever the end (left by leavePipe already, or not the pipe made)
	if err := t.removePipe(p, nil); err != nil {
		// the second call of a pair answers nothing (see pipe.Pipe.Remove), so this is the removal
		// that ran, whichever of the two it was
		left = err
	}
	deleted := "is deleted"
	if left != nil {
		deleted = "could not be deleted"
	}
	j.moving()
	closeEnd := func() {
		if reached && end.File != nil {
			_ = end.File.Close()
		}
	}
	if q.remotePipe {
		return t.endPipeFromPipe(ctx, j, p, end, reached, left, closeEnd, closed)
	}
	switch {
	case ctx.Err() != nil && (!reached || end.Left || end.LinkErr != nil):
		// closed: a cancel, or rat stopping; a read of the body failing then is the cut of ctx
		closeEnd()
		return closedPipeText(j, p, "", left), false, true
	case end.LinkErr != nil:
		cause := brokenCause(end.LinkErr)
		j.brokenText = fmt.Sprintf("The portal from %s to %s is broken after %s of %s were written into the pipe. "+
			"%s The pipe %s, but a command reading it still waits, having seen no end of its input: stop it "+
			"in its shell, then call %s again with cancel to close the portal.", q.remote, q.local,
			sizeText(p.Moved()), sizeText(download.Size), cause, deleted, q.tool)
		broken := []any{"direction", q.tool, "local", q.local, "remote", q.remote, "bytes", p.Moved(),
			"error", end.LinkErr}
		if q.server != "" {
			// the server of the portal, as the line of a transfer ending names it (see run)
			broken = append(broken, "server", q.server)
		}
		t.logger.Info("portal broken", broken...)
		close(j.broken)
		// P5: the job holds the end open, the command seeing no end, until a cancel or rat stopping
		<-ctx.Done()
		closeEnd()
		return closedPipeText(j, p, cause, left), false, true
	case end.NotMade:
		closeEnd()
		return fmt.Sprintf("%s is no longer the pipe of the portal: something took its place before a command opened "+
			"it, left as it is. Nothing was written.", q.local), true, false
	case errors.Is(end.PipeErr, syscall.EPIPE):
		closeEnd()
		return fmt.Sprintf("The command reading %s left before the end of the stream, after %s of %s were written into "+
			"the pipe: read why in its shell. The pipe %s.", q.local, sizeText(p.Moved()),
			sizeText(download.Size), deleted), true, false
	case end.PipeErr != nil:
		closeEnd()
		failed := t.localFailure(end.PipeErr, "Writing the pipe", q.local) + " The pipe " + deleted + "."
		if p.Opened() {
			failed += fmt.Sprintf(" A command still reading it saw the end of its input after %s of %s, which is not "+
				"the whole stream.", sizeText(p.Moved()), sizeText(download.Size))
		}
		return failed, true, false
	}
	closeEnd()
	// Q4: delivered, not used
	return fmt.Sprintf("Delivered %s into %s (%s): all of it was written into the pipe, and the command reading it "+
		"saw the end of its input; the pipe %s. Its exit status tells what it made of it.", q.remote, q.local,
		sizeText(p.Moved()), deleted), false, false
}

// pipeFromPipeOpeningText tells the opening of j, a portal from a remote pipe into a local one,
// failing with err, no command having opened its local pipe: as failureText tells it (refused by
// ratd, ratd not reached, or the opening given up after a cancel, Q17), then what became of that
// pipe. left is why its removal did not clear the path, nil where it did (see removePipe): the pipe
// is told deleted only where it was, and nothing is told left on either side where this process
// does not know what is at its own path — what it left is told after this text, by the caller
// (pipe.LeftText). Where the removal cleared the path, nothing is left only when ratd is known to
// have made nothing.
func (t *transfers) pipeFromPipeOpeningText(j *job, err, left error) (string, bool, bool) {
	text, isError, canceled := t.failureText(j, err)
	if left != nil {
		return text + fmt.Sprintf(" The pipe made at %s could not be deleted.", j.request.local), isError, canceled
	}
	text += fmt.Sprintf(" The pipe made at %s is deleted", j.request.local)
	var refused *connect.Refusal
	if errors.As(err, &refused) || errors.Is(err, connect.ErrNoPortals) || errors.Is(err, connect.ErrNoTransfers) {
		// ratd refused, or is older than the portals: it made nothing, and only then is nothing known
		// to be left on its side
		return text + ": nothing is left.", isError, canceled
	}
	return text + ".", isError, canceled
}

// endPipeFromPipe ends j, a portal from a remote pipe into the local pipe p, once the pump of p
// ended as end tells, reached false if it was abandoned (see leavePipe), the name of p removed:
// closeEnd closes the end of the pump, and closed returns how a cancel closed ratd's side (see
// closeOnCancel), each called once here, ratd's side before this one. It tells how the portal
// ended (see pipeFromPipeText):
//
//   - Done: the body ended whole, the command writing having closed its end, and all of it was
//     written into p. It wins over a cancel asked at the same instant: the end is closed at once,
//     the command reading not kept waiting for ratd's answer to a close it no longer needs.
//   - Broken (P5): the body failed, no cancel asked, rat not stopping: ratd's trailer (closed by
//     another rat, Q21; ratd stopping; a read of its pipe failing), or the link cut. The end is kept
//     open until a cancel or rat stopping ends ctx, the job told broken meanwhile (see job.broken).
//     A failure once a cancel was asked is the close: ratd's trailer of that close, read before
//     closeOnCancel cut ctx, or the cut itself.
//   - Otherwise the end is closed once ratd's side was closed, if a cancel asked it: the command
//     reading left (Stopped), the path not the pipe made, a write of p failing, or rat stopping.
//     Returning closes the download, which cuts the link: ratd, seeing it, deletes its pipe.
//
// left is why the removal of p did not clear its path, nil where it did (see removePipe): the texts
// below say the local pipe deleted only where it was, and the caller tells what was left. Of ratd's
// pipe they say what ratd told rat and no more — its trailer where it sent one, its answer to a
// close, nothing at all where the stream simply ended: rat never sees ratd's own removal, and a
// pipe ratd could not delete is in ratd's log.
func (t *transfers) endPipeFromPipe(ctx context.Context, j *job, p *pipe.Pipe, end pipe.End, reached bool,
	left error, closeEnd func(), closed func() closeAnswer) (string, bool, bool) {
	q := j.request
	if reached && end.File != nil && !end.Left && !end.NotMade && end.PipeErr == nil && end.LinkErr == nil {
		closeEnd()
		closed()
		// Q3, Q4: delivered, not used; a command failing closes its end too. Only the local pipe
		// is told of: ratd said nothing of its own, this answer being the stream ending whole and
		// carrying no text of ratd's at all, and whether ratd's removal cleared its path is in
		// ratd's log.
		deleted := "is deleted"
		if left != nil {
			deleted = "could not be deleted"
		}
		return fmt.Sprintf("Delivered what was written into %s into %s (%s): all of it was written into the local "+
			"pipe, and the command reading it saw the end of its input; the local pipe %s. The command writing "+
			"closed its end, its exit status telling whether that was all; the exit status of the command reading "+
			"tells what it made of it.", q.remote, q.local, sizeText(p.Moved()), deleted), false, false
	}
	cause := ""
	if end.LinkErr != nil && !j.cancelWasAsked() && ctx.Err() == nil {
		cause = brokenCause(end.LinkErr)
		var refused *connect.Refusal
		if !errors.As(end.LinkErr, &refused) {
			// ratd's sentence tells what became of its pipe; a cut tells nothing of it
			cause += " " + remoteCutText(q)
		}
		deleted := "is deleted"
		if left != nil {
			deleted = "could not be deleted"
		}
		j.brokenText = fmt.Sprintf("The portal from %s to %s is broken after %s were written into the local pipe. %s "+
			"The local pipe %s %s, but a command reading it still waits, having seen no end of its input: stop "+
			"it in its shell, then call %s again with cancel to close the portal.", q.remote, q.local,
			sizeText(p.Moved()), cause, q.local, deleted, q.tool)
		broken := []any{"direction", q.tool, "local", q.local, "remote", q.remote, "bytes", p.Moved(),
			"error", end.LinkErr}
		if q.server != "" {
			// the server of the portal, as the line of a transfer ending names it (see run)
			broken = append(broken, "server", q.server)
		}
		t.logger.Info("portal broken", broken...)
		close(j.broken)
		// P5: the job holds the end open, the command seeing no end, until a cancel (which asks ratd
		// first, see closeOnCancel) or rat stopping
		<-ctx.Done()
	}
	answer := closed()
	closeEnd()
	return t.pipeFromPipeText(j, p, end, cause, left, answer)
}

// remoteCutText tells what a cut leaves of the remote pipe of q, a portal from a remote pipe: the
// pipe is ratd's and rat sees nothing of what the cut leaves of it, so the text says what the
// agent's own command meets, a broken pipe, and leaves the pipe itself to ratd's log
// (remoteRemovalRefusedText, the words portalCutText says it in too). Not that ratd deletes it as
// it sees the cut (P6, P9): that is ratd's promise and not something rat watched happen, a cut
// carrying no text of ratd's at all, and an agent reads a pipe told deleted as a path it may open a
// portal at again.
func remoteCutText(q transferRequest) string {
	return fmt.Sprintf("ratd alone sees what the cut leaves of the pipe %s, a command still writing into it getting a "+
		"broken pipe, "+remoteRemovalRefusedText+".", q.remote)
}

// pipeFromPipeText tells how j, a portal from a remote pipe into the local pipe p, ended, not done
// (see endPipeFromPipe), accounting for both commands (P11): the one writing into the remote pipe by
// ratd's sentence (its trailer, in cause, or its answer to a close) or, at a cut rat made or saw, by
// what ratd does as it sees one; the one reading p from end, how its pump ended. cause, when the
// portal was broken first, tells why. left is why the removal of p did not clear its path, nil
// where it did (see removePipe): the local pipe is told deleted only where it was, the caller
// telling what was left. answer is how a cancel closed ratd's side. Two pipes being in play, the
// local one is named before what its command saw. No size exists (Q8): bytes only.
func (t *transfers) pipeFromPipeText(j *job, p *pipe.Pipe, end pipe.End, cause string, left error,
	answer closeAnswer) (string, bool, bool) {
	q := j.request
	deleted := "is deleted"
	if left != nil {
		deleted = "could not be deleted"
	}
	local := func() string {
		if end.NotMade {
			// not rat's to delete, and no command opened the pipe made
			return fmt.Sprintf(" %s is no longer the local pipe of the portal: something took its place before a "+
				"command opened it, left as it is.", q.local)
		}
		return fmt.Sprintf(" The local pipe %s %s. %s", q.local, deleted, readingCommandText(p, end))
	}
	// returning closes the download, which cuts the link
	cut := " The link to ratd is cut: " + remoteCutText(q)
	if cause != "" {
		broken := fmt.Sprintf("The portal from %s to %s was broken after %s were written into the local pipe. %s",
			q.remote, q.local, sizeText(p.Moved()), cause)
		switch {
		case answer.failed:
			return broken + " Closed it on this side, as asked. " + answer.text + local(), true, true
		case answer.asked:
			return broken + " Closed it, as asked. " + answer.text + local(), false, true
		}
		// rat stopping, told to nobody
		return broken + " Closed it on this side as rat stopped." + local(), false, true
	}
	switch {
	case answer.failed:
		// what is left at the remote path is what rat was not told: answer says so (notToldText)
		return fmt.Sprintf("Cut the portal from %s to %s on this side. %s", q.remote, q.local, answer.text) + local(),
			true, true
	case answer.asked:
		// the close in its trailer, or the cut that followed it, or an end of the local side as it came
		return fmt.Sprintf("Closed the portal from %s to %s. %s", q.remote, q.local, answer.text) + local(), false, true
	case end.NotMade:
		return fmt.Sprintf("%s is no longer the local pipe of the portal: something took its place before a command "+
			"opened it, left as it is. Nothing was written into it.", q.local) + cut, true, false
	case errors.Is(end.PipeErr, syscall.EPIPE):
		text := fmt.Sprintf("The command reading %s left before the end of the stream, after %s were written into the "+
			"local pipe: read why in its shell. The local pipe %s.", q.local, sizeText(p.Moved()), deleted)
		return text + cut, true, false
	case end.PipeErr != nil:
		return t.localFailure(end.PipeErr, "Writing the pipe", q.local) + local() + cut, true, false
	}
	// rat stopping (Q5), told to nobody: a cancel would have asked ratd
	return fmt.Sprintf("Cut the portal from %s to %s on this side as rat stopped.", q.remote, q.local) + cut + local(),
		false, true
}

// readingCommandText tells what the command reading p, the local pipe of a portal from a remote
// pipe, saw (P11), its pump ended as end tells, the end closed: none had opened it; it had left; or
// the end of its input after the bytes written, the stream not having ended (Q2).
func readingCommandText(p *pipe.Pipe, end pipe.End) string {
	switch {
	case !p.Opened():
		return "No command had opened it."
	case errors.Is(end.PipeErr, syscall.EPIPE):
		return fmt.Sprintf("The command reading it had left before the end of the stream, after %s were written into "+
			"it: read why in its shell.", sizeText(p.Moved()))
	}
	return fmt.Sprintf("A command still reading it saw the end of its input after %s, before the end of the stream "+
		"came: stop it if it still runs, and do not trust what it made of them.", sizeText(p.Moved()))
}

// runUploadFromPipe runs j, an upload into a remote file of what a command writes into a pipe rat
// makes at its local path, and tells how it ended. For ratd it is a plain file upload, whose body
// comes as the command writes. The order is that of What a portal promises:
//
//   - The pipe is made first (P1), where nothing may be, refused otherwise with nothing touched; only
//     then is ratd asked, the stream upload sending the bits of the pipe (P7: 0600, minus the umask
//     of ratd for a new file) and the options of the remote file as asked. Its refusal, ratd not
//     reached, or a cancel or rat stopping before its go-ahead, removes the pipe made: nothing is
//     left where that removal cleared the path (P2), and the pipe stays where the removal failed
//     as well — a parent directory that kept its search bit and lost its write bit refuses the
//     unlink — told then in the answer of the job, which says no pipe deleted and what was left
//     instead, and in the warning of removePipe, which names every removal of a pipe that fails.
//   - ratd went ahead: the job is ready (see await), and only then does the pump wait in the open of
//     its end for a command: nothing of the pipe is opened before (How a portal waits). It copies
//     what the command writes into the body of the upload, through an io.Pipe, the bytes counted
//     those rat read from the pipe and handed to the upload.
//   - Then one of two ends comes first. The pump ends by itself: its command closed its end, the
//     stream whole (Q3), or a read of the pipe failed, or the path was not the pipe made, or the
//     upload stopped taking its writes. Or the upload returns while the pump still waits, in its open
//     or in a read of the pipe (a cut, ratd refusing midway, a cancel, rat stopping, each of which
//     closes the body first, taking the pump out of a write into it): the pump is left as ratd
//     leaves its own (see leaveSourcePipe), or abandoned, its pipe out of reach (Q16). A cut is
//     seen with no command writing, the body then waiting on the pump: the client of rat tells the
//     upload its connection closed (see connect.UploadStream), without which the pipe would stay,
//     told open, until a command wrote into it for nothing.
//   - Whatever the end, the name goes first (P9), then the end of the pump is closed, a command still
//     writing getting a broken pipe (P6): the destination is a file, so no end is held, and the job
//     always ends. The body ends whole only once the command closed its end, ratd then putting the
//     file in place; failed otherwise, ratd writing nothing (G3, or partly in place, G7). Then the
//     answer of ratd is awaited, as for a file upload, rat stopping cutting it.
//
// ctx is the context of the job, which a cancel and rat stopping end: the cancel of the upload,
// which cuts it unless the stream was sent whole, then waiting for ratd's answer (too late to
// cancel), while rat stopping cuts it whatever was sent (see connect.UploadStream).
func (t *transfers) runUploadFromPipe(ctx context.Context, j *job) (text string, isError, canceled bool) {
	q := j.request
	at := t.at(q)
	p := pipe.New(t.fullPath(q.local), pipe.PumpReads)
	if refused := t.makePipe(j, p); refused != "" {
		return refused, true, false
	}
	defer p.Unpin()
	// what the removal of the pipe left, told once at the end of whichever ending answered (see
	// runDownloadIntoPipe)
	var left error
	defer func() {
		if left != nil {
			text += " " + pipe.LeftText(q.local, left)
		}
	}()
	body, stream := io.Pipe()
	goAhead := make(chan struct{})
	results := make(chan uploadResult, 1)
	go func() {
		up, err := connect.UploadStream(t.ctx, ctx.Done(), at.peer.client, at.peer.address, body, 0o600, q.remote,
			connect.UploadOptions{Overwrite: q.overwrite, InPlace: q.inPlace}, func() { close(goAhead) })
		results <- uploadResult{up, err}
	}()
	var result uploadResult
	answered := false
	select {
	case result = <-results:
		answered = true
	case <-goAhead:
		// ratd answering as it went ahead (a refusal midway, the link lost): never told ready
		select {
		case result = <-results:
			answered = true
		default:
		}
	}
	if answered {
		left = t.removePipe(p, nil)
		return t.uploadOpeningText(ctx, j, result, left)
	}
	close(j.ready)
	ended := make(chan pipe.End, 1)
	go func() {
		t.pumpOpens(p)
		p.Pump(countedWriter{w: stream, job: j}, noFlush, ended)
	}()
	var end pipe.End
	reached := true
	select {
	case end = <-ended:
	case result = <-results:
		answered = true
		end, reached, left = t.leaveSourcePipe(p, ended)
	}
	// P9: the name first, whatever the end (left by leaveSourcePipe already, or not the pipe made)
	if err := t.removePipe(p, nil); err != nil {
		// the second call of a pair answers nothing (see pipe.Pipe.Remove), so this is the removal
		// that ran, whichever of the two it was
		left = err
	}
	if reached && end.File != nil {
		// P6: a command still writing gets a broken pipe
		_ = end.File.Close()
	}
	// the command closed its end: the end of the stream (Q3), which makes the body whole
	closedByCommand := reached && end.File != nil && end.PipeErr == nil && end.LinkErr == nil && !end.Left &&
		!end.NotMade
	if closedByCommand {
		_ = stream.Close()
	} else {
		// never nil, which would end the body whole: the upload fails, ratd writing nothing
		cause := errPipeLeft
		switch {
		case end.NotMade:
			cause = errNotThePipe
		case end.PipeErr != nil:
			cause = end.PipeErr
		case end.LinkErr != nil:
			cause = end.LinkErr
		}
		_ = stream.CloseWithError(cause)
	}
	if !answered {
		// nothing but rat stopping bounds it, as for a file upload waiting for ratd's answer
		result = <-results
	}
	return t.uploadFromPipeText(ctx, j, p, end, reached, closedByCommand, left, result)
}

// errPipeLeft and errNotThePipe are why rat fails the body of an upload from a local pipe whose
// pump ended before the end of the stream: left (see leaveSourcePipe), or finding at the path
// another file than the pipe made. The answer tells the end of the pump, not these.
var (
	errPipeLeft   = errors.New("the pipe of the portal was left")
	errNotThePipe = errors.New("not the pipe of the portal")
)

// noFlush is the flush of a pump into the body of an upload, an io.Pipe handing each write to the
// upload as it comes.
func noFlush() error {
	return nil
}

// uploadResult is what the upload of a job returned.
type uploadResult struct {
	up  *connect.Uploaded
	err error
}

// uploadOpeningText tells the opening of j, an upload from a local pipe, ended before ready, no
// command having opened its pipe, and what became of that pipe: closed by a cancel before ratd
// answered (or rat stopping, told to nobody); refused by ratd, or ratd not reached, as a file
// upload tells it, the pipe made deleted, nothing left (P2). left is why the removal of that pipe
// did not clear the path, nil where it did (see removePipe): the pipe is told deleted only where it
// was, and nothing is told left where this process does not know what is at its own path — what it
// left is told after this text, by the caller (pipe.LeftText).
func (t *transfers) uploadOpeningText(ctx context.Context, j *job, result uploadResult,
	left error) (string, bool, bool) {
	q := j.request
	deleted, made := "is deleted", "is deleted: nothing is left"
	if left != nil {
		deleted, made = "could not be deleted", "could not be deleted"
	}
	switch {
	case result.err == nil:
		// ratd answering the file written before its go-ahead, without asking for the body
		return fmt.Sprintf("ratd answered %s written (%s) before asking for anything: %s. No command had opened the "+
			"pipe made at %s, which %s.", q.remote, sizeText(result.up.Sent), uploadedHow(result.up),
			q.local, deleted), false, false
	case ctx.Err() != nil && errors.Is(result.err, context.Canceled):
		return fmt.Sprintf("Closed the portal from %s to %s before ratd answered its opening: the pipe %s. No "+
			"command had opened it.", q.local, q.remote, deleted), false, true
	}
	text, isError, canceled := t.failureText(j, result.err)
	return text + fmt.Sprintf(" The pipe made at %s %s.", q.local, made), isError, canceled
}

// uploadFromPipeText tells how j, an upload from the local pipe p, ended, from both facts (P11):
// what the upload returned, the remote file written or not, never told written unless ratd
// answered so; and what the command writing saw, from end, how its pump ended, reached false if it
// was abandoned, and closedByCommand, the command having closed its end. left is why the removal of
// p did not clear its path, nil where it did (see removePipe): the pipe is told deleted only where
// it was, the caller telling what was left.
func (t *transfers) uploadFromPipeText(ctx context.Context, j *job, p *pipe.Pipe, end pipe.End, reached,
	closedByCommand bool, left error, result uploadResult) (string, bool, bool) {
	q := j.request
	deleted := "is deleted"
	if left != nil {
		deleted = "could not be deleted"
	}
	switch {
	case result.err == nil:
		// Q3: a command failing closes the pipe too, the end of the stream all the same
		text := fmt.Sprintf("Uploaded what was written into %s to %s (%s): %s. The command writing closed its end of "+
			"the pipe, which %s: its exit status tells whether that was all.", q.local, q.remote,
			sizeText(result.up.Sent), uploadedHow(result.up), deleted)
		if result.up.Note != "" {
			text += " " + result.up.Note
		}
		return text, false, false
	case ctx.Err() != nil && errors.Is(result.err, context.Canceled):
		// closed: a cancel, or rat stopping, told to nobody
		return fmt.Sprintf("Closed the portal from %s to %s: the pipe %s, and %s. %s", q.local, q.remote,
			deleted, destinationText(j), writingCommandText(j, p, reached, closedByCommand, "close")), false, true
	case closedByCommand:
		// the stream whole, then ratd refusing it, or its answer lost: the command saw nothing of it
		text, isError, canceled := t.uploadFailureText(j, result.err)
		return text + " " + writingCommandText(j, p, reached, closedByCommand, "failure"), isError, canceled
	case end.NotMade:
		return fmt.Sprintf("%s is no longer the pipe of the portal: something took its place before a command opened "+
			"it, left as it is. Nothing was copied: %s.", q.local, destinationText(j)), true, false
	case end.PipeErr != nil:
		return fmt.Sprintf("%s %s. The pipe %s. %s", t.localFailure(end.PipeErr, "Reading the pipe", q.local),
			destinationText(j), deleted, writingCommandText(j, p, reached, false, "")), true, false
	}
	// cut, nothing held: the link lost, ratd refusing or failing midway, ratd stopping
	text, isError, canceled := t.uploadFailureText(j, result.err)
	return text + " The pipe " + deleted + ". " + writingCommandText(j, p, reached, false, ""), isError, canceled
}

// uploadFailureText tells j, an upload from a local pipe once ready, failing with err, as
// failureText does, a refusal of ratd followed by what it left of the remote file: its sentence
// tells why, not that.
func (t *transfers) uploadFailureText(j *job, err error) (string, bool, bool) {
	text, isError, canceled := t.failureText(j, err)
	var refused *connect.Refusal
	if errors.As(err, &refused) {
		text += " " + destinationText(j) + "."
	}
	return text, isError, canceled
}

// writingCommandText tells what the command writing into p, the pipe of j, saw (P11): none had
// opened it; it had closed its end, all it wrote taken, seeing nothing of what came after (what);
// or a broken pipe at its next write, its end closed. The pump abandoned (reached false), its pipe
// removed by someone else, rat could not release it (Q16): told so instead.
func writingCommandText(j *job, p *pipe.Pipe, reached, closedByCommand bool, what string) string {
	read := sizeText(j.moved.Load())
	switch {
	case !reached && !p.Opened():
		return "The pipe had been removed by something else before a command opened it: no command can open it any " +
			"more."
	case !reached:
		return fmt.Sprintf("The pipe had been removed by something else once a command opened it, which keeps rat from "+
			"telling that command at once: after %s read from it, it gets a broken pipe at its second write from now, "+
			"not its next, and one that writes no more keeps the pipe open as long as it lives.", read)
	case !p.Opened():
		return "No command had opened it."
	case closedByCommand:
		return fmt.Sprintf("The command writing into it had closed its end after %s, all of it taken: it saw nothing of "+
			"the %s.", read, what)
	}
	return fmt.Sprintf("The command writing into it gets a broken pipe at its next write, after %s read from it.", read)
}

// runUploadPipeToPipe runs j, a pipe into a pipe: what a command writes into a pipe rat makes at
// its local path is what a command reads from a pipe ratd makes at its remote path. For ratd it is
// an upload into a pipe whose body is a stream (see connect.StartPipeUploadStream). The order is the
// contract's:
//
//   - The pipe is made first (P1), where nothing may be, refused otherwise with nothing touched and
//     ratd never asked; only then is ratd asked to make its own. Its refusal, ratd not reached, or the
//     opening given up after a cancel (see giveUpOpening), removes the pipe made (P2): only a refusal
//     is told to leave nothing, rat knowing nothing of ratd's side otherwise.
//   - ratd answered ready: the job is ready (see await), and only then does the pump wait in the open
//     of its end for a command (How a portal waits). It copies what the command writes into the body
//     of the upload, through an io.Pipe, the bytes counted those handed to the upload.
//   - Then one of two ends comes first. The pump ends by itself: its command closed its end, the
//     stream whole (Q3), or a read of the pipe failed, or the path was not the pipe made, or the
//     upload stopped taking its writes. Or the upload returns while the pump still waits, in its open
//     or in a read of the pipe (the command reading left, ratd stopping, a cut, a close, rat
//     stopping): the pump is left as ratd leaves its own (see leaveSourcePipe), or abandoned, its
//     pipe out of reach (Q16).
//   - Whatever the end, the name goes first (P9), then the end of the pump is closed, a command still
//     writing getting a broken pipe (P6). The destination pipe is ratd's, so no end is held here, and
//     the job always ends. The body ends whole only once the command closed its end, ratd then
//     delivering the rest and ending the portal as done (P4); failed otherwise, which ratd takes as a
//     cut (P5). The end of the portal is then awaited: with the stream whole, as long as no command
//     reads the remote pipe, the portal waiting to be used or closed (a cancel or rat stopping ends
//     it).
//
// ctx is the context of the job, and of the portal: a cancel asks ratd to close first, then cuts it
// (see closeOnCancel), and rat stopping cuts it, whatever was sent.
func (t *transfers) runUploadPipeToPipe(ctx context.Context, j *job) (text string, isError, canceled bool) {
	q := j.request
	at := t.at(q)
	p := pipe.New(t.fullPath(q.local), pipe.PumpReads)
	if refused := t.makePipe(j, p); refused != "" {
		return refused, true, false
	}
	defer p.Unpin()
	// what the removal of the pipe left, told once at the end of whichever ending answered (see
	// runDownloadIntoPipe)
	var left error
	defer func() {
		if left != nil {
			text += " " + pipe.LeftText(q.local, left)
		}
	}()
	body, stream := io.Pipe()
	up, err := connect.StartPipeUploadStream(ctx, at.peer.client, at.peer.address, body, q.remote)
	if err != nil {
		left = t.removePipe(p, nil)
		opening, isError, canceled := t.failureText(j, err)
		if left != nil {
			// nothing is told left on either side: what is at the local path this process does not
			// know, and ratd answers nothing of its own pipe here
			return opening + fmt.Sprintf(" The pipe made at %s could not be deleted.", q.local), isError, canceled
		}
		opening += fmt.Sprintf(" The pipe made at %s is deleted", q.local)
		var refused *connect.Refusal
		if errors.As(err, &refused) || errors.Is(err, connect.ErrNoPortals) || errors.Is(err, connect.ErrNoTransfers) {
			// ratd refused, or is older than the portals: it made nothing, and only then is nothing
			// known to be left on its side
			return opening + ": nothing is left.", isError, canceled
		}
		return opening + ".", isError, canceled
	}
	defer up.Close()
	closed := t.closeOnCancel(j, j.cancel)
	close(j.ready)
	ended := make(chan pipe.End, 1)
	go func() {
		t.pumpOpens(p)
		p.Pump(countedWriter{w: stream, job: j}, noFlush, ended)
	}()
	waited := make(chan error, 1)
	go func() {
		_, err := up.Wait()
		waited <- err
	}()
	var end pipe.End
	reached, answered := true, false
	select {
	case end = <-ended:
	case err = <-waited:
		answered = true
		// The portal ended: nothing the pump still copies goes anywhere. Its body closed, a write of
		// the pump waiting for the upload to take it returns, for leaveSourcePipe to take the lock
		// that write holds.
		_ = body.CloseWithError(errPipeLeft)
		end, reached, left = t.leaveSourcePipe(p, ended)
	}
	// P9: the name first, whatever the end (left by leaveSourcePipe already, or not the pipe made)
	if removed := t.removePipe(p, nil); removed != nil {
		// the second call of a pair answers nothing (see pipe.Pipe.Remove), so this is the removal
		// that ran, whichever of the two it was
		left = removed
	}
	if reached && end.File != nil {
		// P6: a command still writing gets a broken pipe
		_ = end.File.Close()
	}
	// the command closed its end: the end of the stream (Q3), which makes the body whole
	closedByCommand := reached && end.File != nil && end.PipeErr == nil && end.LinkErr == nil && !end.Left &&
		!end.NotMade
	if closedByCommand {
		j.streamSent.Store(true)
		_ = stream.Close()
	} else {
		// never nil, which would end the body whole: ratd takes it as a cut
		cause := errPipeLeft
		switch {
		case end.NotMade:
			cause = errNotThePipe
		case end.PipeErr != nil:
			cause = end.PipeErr
		case end.LinkErr != nil:
			cause = end.LinkErr
		}
		_ = stream.CloseWithError(cause)
	}
	if !answered {
		// the stream whole, as long as no command reads the remote pipe: a cancel or rat stopping
		// bounds it
		err = <-waited
	}
	answer := closed()
	return t.pipeToPipeText(j, p, end, reached, closedByCommand, left, err, answer)
}

// pipeToPipeText tells how j, a portal from the local pipe p into a remote pipe, ended, accounting
// for both commands (P11): the one reading the remote pipe by ratd's sentence (its trailer, or its
// answer to a close) or by the cut rat saw; the one writing into p from end, how its pump ended,
// reached false if it was abandoned, and closedByCommand, the command having closed its end. left
// is why the removal of p did not clear its path, nil where it did (see removePipe): the local pipe
// is told deleted only where it was, the caller telling what was left. Of the remote pipe they say
// what ratd told rat and no more — its trailer, its answer to a close, nothing at all where the
// upload simply ended — rat never seeing ratd's own removal, whose failure is in ratd's log. err is
// what the portal returned, answer how a cancel closed it. Two pipes being in play, the local one is
// named before what its command saw.
func (t *transfers) pipeToPipeText(j *job, p *pipe.Pipe, end pipe.End, reached, closedByCommand bool, left,
	err error, answer closeAnswer) (string, bool, bool) {
	q := j.request
	deleted := "is deleted"
	if left != nil {
		deleted = "could not be deleted"
	}
	local := func(what string) string {
		if end.NotMade {
			// not rat's to delete, and no command opened the pipe made
			return fmt.Sprintf(" %s is no longer the local pipe of the portal: something took its place before a "+
				"command opened it, left as it is.", q.local)
		}
		return fmt.Sprintf(" The local pipe %s %s. %s", q.local, deleted, writingCommandText(j, p, reached,
			closedByCommand, what))
	}
	switch {
	case err == nil:
		// Q3, Q4: delivered, not used; a command failing closes its end too. Only the local pipe is
		// told of: the upload ended whole and its answer carries no text of ratd's, so rat saw
		// nothing of ratd's own removal, which ratd's log tells.
		return fmt.Sprintf("Delivered what was written into %s into %s (%s): all of it was written into the pipe "+
			"there, and the command reading it saw the end of its input; the local pipe %s. The command writing "+
			"closed its end, its exit status telling whether that was all; the exit status of the command reading "+
			"tells what it made of it.", q.local, q.remote, sizeText(j.moved.Load()), deleted), false, false
	case answer.asked:
		// the close in its trailer, or the cut that followed it
		text, isError, canceled := closedText(j, answer)
		return text + local("close"), isError, canceled
	case end.NotMade:
		return fmt.Sprintf("%s is no longer the pipe of the portal: something took its place before a command opened "+
			"it, left as it is. Nothing was sent. %s", q.local, portalCutText(j)), true, false
	case end.PipeErr != nil:
		return fmt.Sprintf("%s The portal from %s to %s is cut after %s sent. %s", t.localFailure(end.PipeErr,
			"Reading the pipe", q.local), q.local, q.remote, sentText(j), portalCutText(j)) + local(""), true, false
	case t.ctx.Err() != nil:
		// rat stopping, told to nobody
		return fmt.Sprintf("Cut the portal from %s to %s on this side as rat stopped, after %s sent. %s", q.local,
			q.remote, sentText(j), portalCutText(j)) + local("cut"), false, true
	}
	// the command reading left, closed by another rat, ratd stopping, the link cut
	text, isError, canceled := t.failureText(j, err)
	return text + local("failure"), isError, canceled
}

// leaveSourcePipe leaves the pump of p, a source pipe, the upload it writes into having returned,
// its body closed, which takes the pump out of a write into it: closing set, the other end opened,
// which releases the pump waiting in its open, the name removed, then the pump released from a
// read of the pipe waiting and its end awaited (see pipe.Other.Release, which another command
// reading the pipe does not defeat), and the other end closed, which looks for a command the pump
// never saw (see pipe.Other.Close), as ratd leaves its own (see leave in cmd/ratd/portals.go). It returns how the pump ended, the caller closing its end; or, the other
// end out of reach (the pipe removed by someone else, Q16), the pump abandoned, closing its own end
// once it ends, false then unless it had ended already: a cancel and a stop never wait for a
// command. Last, it returns why the removal did not clear the path, nil where it did: the removal
// happens here, and the answer of the job is written by its caller, which has nothing else of it.
func (t *transfers) leaveSourcePipe(p *pipe.Pipe, ended chan pipe.End) (pipe.End, bool, error) {
	p.SetClosing()
	other := p.OtherEnd()
	left := t.removePipe(p, nil)
	if other == nil {
		t.logger.Warn("the pipe of a portal could not be reached to end its wait: left to its command", "path",
			p.Path())
		end, reached := p.Abandon(ended)
		return end, reached, left
	}
	end := other.Release(ended)
	other.Close()
	return end, true, left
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

// makePipe makes p, the pipe of the portal of j, where nothing may be, telling why it could not:
// something there, refused, nothing touched (Q9: a pipe left by a rat killed too, rat deleting no
// pipe it did not make, but for the one name a pipe nothing names is removed by); anything else as
// the system tells it, the pipe made then removed, taking hold of it being what failed then — and
// where that removal did not clear the path, what it left is told with the reason, nothing removing
// it later (Q9 again, a live rat leaving a pipe too).
//
// Nothing at a path tells two states apart, and the sentence names the one that happened: the
// directory of the pipe missing, where the mkfifo is what failed and no directory is made for a
// pipe (P1), and the pipe's own name gone, where the mkfifo made it and the hold found nothing
// there. The second is not a path the agent prepares, and the directory sentence would send it to
// make a directory that is already there.
//
// The pipe made is the claim of the portal on its local path, recorded so that another job reaching
// that file under another name finds it (see claims.go).
func (t *transfers) makePipe(j *job, p *pipe.Pipe) string {
	local := j.request.local
	if err := p.Make(); err != nil {
		switch {
		case errors.Is(err, fs.ErrExist):
			return t.pipeExistsText(j)
		case errors.Is(err, fs.ErrNotExist):
			text := t.localFailure(err, "Making the pipe", local)
			var notHeld *pipe.NotHeld
			if errors.As(err, &notHeld) {
				// The mkfifo made the pipe and the hold found nothing at its path: the directory
				// was there, the mkfifo needing it, and what went is the pipe itself, taken away
				// inside the one call Make leaves open. The directory sentence names a cause this
				// state does not have and sends the agent to make a directory that is there. No
				// removal is attempted either, this branch returning before one: nothing of the
				// pipe was found to remove, so no hand is asked to deal with anything.
				return text + fmt.Sprintf(" The pipe was made and its name was gone before rat took hold of it: "+
					"nothing was removed, and that name is left with whatever is at it. Call %s again.", j.request.tool)
			}
			return text + " Its directory must exist: none is made for a pipe."
		}
		// Anything else: the pipe was made and taking hold of it is what failed, so what was made
		// is removed — by what the look of it named, or by its name alone where that look failed
		// too — a portal that could not open leaving nothing where the path is clear again.
		// Removing is nothing where nothing was made. A removal that failed leaves what no rat
		// removes later: the agent holding the path is told to have it removed by hand.
		text := t.localFailure(err, "Making the pipe", local)
		if left := t.removePipe(p, err); left != nil {
			text += " " + pipe.LeftText(local, left)
		}
		return text
	}
	// The claim holds what the pipe holds (pipe.Made), taken from the descriptor of what its mkfifo
	// made where one can be had, so a file that took the name since is never what this claim
	// answers about. A look of the path here would be that second identity: it answers about
	// whatever the name holds now, which a file put there would make this claim refuse another name
	// of, while the portal opens nothing of it (its pump finds another file than the pipe made,
	// pipe.End.NotMade).
	t.hold(&claim{job: j, path: p.Path(), info: p.Made()}, nil)
	return ""
}

// pipeExistsText refuses the portal of j, something being at the path its pipe is made at: a job of
// this rat holding or reading that file is named, so that the agent knows which of its own calls to
// cancel, and nothing tells it to remove by hand what may be its own live pipe or the file its own
// upload is sending. Where nothing of this rat is there — a file of the user's, a pipe a killed rat
// left, a pipe an opening of a live one made and could not remove (see makePipe) — the sentence
// says what rat did and did not do, with the name the directory holds for the file when the call
// gave another.
func (t *transfers) pipeExistsText(j *job) string {
	local := j.request.local
	spelling := ""
	if info, err := os.Lstat(t.fullPath(local)); err == nil {
		if holder := t.claimOn(info, j, true); holder != nil {
			return heldText(j.request, holder)
		}
		if stored := t.spellingHeld(local, info); stored != "" {
			spelling = spellingText(local, stored) + " "
		}
	}
	return spelling + fmt.Sprintf("%s exists: rat makes the pipe of a portal itself, at a path where nothing is, and "+
		"touched nothing there. A pipe left there by a rat that was killed is removed by hand. A pipe an opening "+
		"could not remove is left behind too, and removed by hand.", local)
}

// removePipe deletes p, if its path still names it, or by its name alone where nothing names what
// was made (see pipe.Pipe.Remove): another file put there is not rat's to delete. made is what
// making the pipe failed with, nil where it was made and held, and names in the warning of a
// removal that failed what each step before it failed with, the whole reason the path may not be
// clear. It returns the error of the removal, for the caller to tell (pipe.LeftText).
func (t *transfers) removePipe(p *pipe.Pipe, made error) error {
	err := p.Remove()
	if err == nil {
		return nil
	}
	attrs := []any{"path", p.Path()}
	var notHeld *pipe.NotHeld
	if errors.As(made, &notHeld) {
		attrs = append(attrs, "hold", notHeld.Hold)
		if notHeld.Look != nil {
			attrs = append(attrs, "look", notHeld.Look)
		}
	}
	t.logger.Warn("failed to delete the pipe of a portal", append(attrs, "error", err)...)
	return err
}

// leavePipe leaves the pump of p, the context of its request ended, a read of the body then
// returning: closing set, the other end opened if the pump had not passed its open, which releases
// the pump waiting in its open and looks for a command it never saw (see pipe.Pipe.OtherEnd), the
// name removed, then the pump's end awaited and the other end closed.
// It returns how the pump ended, the caller closing its end; or, the other end out of reach (the
// pipe removed by someone else, Q16), the pump abandoned, closing its own end once it ends, false
// then unless it had ended already: a cancel and a stop never wait for a command. Last, it returns
// why the removal did not clear the path, nil where it did: the removal happens here, and the
// answer of the job is written by its caller, which has nothing else of it.
func (t *transfers) leavePipe(p *pipe.Pipe, ended chan pipe.End) (pipe.End, bool, error) {
	p.SetClosing()
	// closing set, past its open is final: the pump sets it only while closing is not
	var other *pipe.Other
	if !p.PastOpen() {
		if other = p.OtherEnd(); other == nil {
			left := t.removePipe(p, nil)
			t.logger.Warn("the pipe of a portal could not be reached to end its wait: left to its command", "path",
				p.Path())
			end, reached := p.Abandon(ended)
			return end, reached, left
		}
	}
	left := t.removePipe(p, nil)
	// past its open, the pump leaves within pipe.RoomWait (see pipe.Pipe.PumpInto)
	end := <-ended
	if other != nil {
		other.Close()
	}
	return end, true, left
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
// nobody): what became of its pipe, and what the command reading saw (P11), none having opened it,
// or the end of its input after the bytes written, a stream that was not whole unless all of the
// file was written (Q2). cause, when the portal was broken first, tells why, the cut told with the
// close. left is why the removal of p did not clear its path, nil where it did (see removePipe):
// the pipe is told deleted only where it was, the caller telling what was left.
func closedPipeText(j *job, p *pipe.Pipe, cause string, left error) string {
	q := j.request
	moved, size := p.Moved(), j.size.Load()
	deleted := "is deleted"
	if left != nil {
		deleted = "could not be deleted"
	}
	text := fmt.Sprintf("Closed the portal from %s to %s: the pipe %s.", q.remote, q.local, deleted)
	if cause != "" {
		text = fmt.Sprintf("The portal from %s to %s was broken after %s of %s were written into the pipe. %s Closed "+
			"it, as asked: the pipe %s.", q.remote, q.local, sizeText(moved), sizeText(size), cause, deleted)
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
