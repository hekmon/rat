package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/hekmon/rat/connect"
	"github.com/hekmon/rat/internal/pipe"
	"github.com/hekmon/rat/internal/version"
	"github.com/hekmon/rat/mtls"
)

// A portal is a transfer with a named pipe at its remote end, where a file transfer has a file
// (see Portals in the README, and package connect for the wire). Its model: it opens, ratd making
// its pipe at the path asked, where nothing may be; the answer's headers tell it ready; a command
// of the agent, in a terminal, uses the pipe; it closes, ratd packing up: the pipe deleted first,
// then its end closed. ratd adds nothing to that model: no time limit, no heartbeat, no look for
// a command at the pipe, nor at the client while nothing is asked of it.
//
// One request is the portal, served by downloadPipe for a download, where a command writes into
// the pipe and what it writes is the body, and by uploadPipe for an upload, where the body is what
// ratd writes into the pipe for a command to read. The pipe itself, made, pumped and left, is
// package pipe's, which holds its mechanics and the pitfalls behind them. Either way the portal
// waits in the plain blocking open of its end, which returns once a command opens the other one:
// until then nothing flows, nothing is read, and no byte is written into a pipe nobody reads. The
// pump then copies what comes, until the end of the source, the portal closing by itself: the
// command writing closed its end, or the body of the upload ended, all of it written into the pipe.
//
// Three events end it otherwise, while it waits in the open or while it copies: the link lost (the
// client gone, or a write or a read of the body failing), a close asked (DELETE, which a cancel
// sends), ratd stopping. The pipe is deleted first, for a command coming later to be told there is
// no such file rather than left waiting at a pipe nobody serves, then its end closed: a command
// writing gets a broken pipe from the system at its next write; a command reading sees the end of
// its input, which a close asked means (Q2), the answer telling it the stream was not whole.
//
// Two of them must not end the input of a command reading (P5): the link lost, which nobody asked
// for, and ratd stopping, whose terminals stop after the door, the command with them — unless the
// end of the pipe, closed once they stopped, reaches it first, which nothing orders (Q5). The
// portal is then held instead (see hold): its name deleted, its pipe kept open by the end of its
// pump, and known by its path in the registry, another portal there refused, until a close asked,
// or the release once the terminals stopped, packs it up; the request returns meanwhile. A link
// lost is seen as the connection tells it, when the portal has something to do with it: an upload
// reads its body only once a command opened the pipe, so a client gone before is seen then. What
// it sent before leaving is read all the same, from the connection: a body cut midway is seen as
// cut, the portal held, its command seeing no end; a body the client had sent whole, its file
// small enough for the buffers of the connection, is read whole, the command served all of it and
// then the end of its input, as a portal done, which the client, gone, is not told.
//
// Leaving the wait of a download, or of an upload in the open of its end, takes the other end of
// the pipe (pipe.Pipe.OtherEnd), which releases it: closing the end of the pump would not do on
// macOS (see package pipe). A pipe whose other end can not be reached is left to its command, its
// pump abandoned (pipe.Pipe.Abandon), the request returning meanwhile: a stop is never delayed.

// portals are the claims of the transfers under way, by path: every portal open and every upload
// putting a new file in place holds one, so that a second transfer meeting the same file is
// refused rather than served beside it (see claim). A close finds a portal by its path and session,
// and a pipe made where a portal still holds a path (its own pipe deleted by someone else, or a
// portal held) is refused, the portal being known by its path until closed. One instant aside
// (Q16): a pipe deleted before its pump reached the open of its end, which then finds none, the
// portal ending by itself and its path freed.
//
// A claim is answered on either of two comparisons, which is why the registry holds a path and a
// file: the cleaned absolute string of the path, for a name nothing has created yet (an upload
// creates nothing at its destination until it places its file, a portal nothing between add and
// its mkfifo), and the identity of the file a claim holds, for the paths that name one file
// without being one string (another case or Unicode spelling of it where the file system folds
// them, a path through a symbolic link among its directories, a hard link). Neither can make a
// pair less refused than the other leaves it: the first reaches a name before anything is there,
// the second every spelling once something is.
//
// What it does not arbitrate: a human at a terminal, a command an agent started, another program,
// or a second ratd of another tenant writing the same path. The entries are in memory and nothing
// is taken on the file system, which is what fileLocks already says of the writes in place it
// serialises.
type portals struct {
	mu sync.Mutex
	// open holds the claims of each path: one, but for the two uploads writing in place that add
	// lets share a path, both holding an entry of their own so that the path stays held for as
	// long as either of them runs
	open map[string][]*claim
	// releasing is closed by release, once the terminals stopped: the held portals pack up
	releasing chan struct{}
	released  bool
	// held counts the held portals not packed up yet, which release waits for
	held sync.WaitGroup
}

// claim is what one transfer of ratd holds at a remote path while it runs: a portal, whose pipe is
// the file it holds, or a plain upload, which creates nothing at the path until it puts its file
// there. A plain download holds none, reading its file as any reader does: two downloads of one
// file are two transfers and both are served.
type claim struct {
	// path is the cleaned absolute path claimed, the key of the registry; session the client
	// holding it, which a refusal names: a cancel of another session reaches neither a portal of
	// this one nor its uploads
	path, session string
	// portal is the portal of the claim, nil for an upload: a close finds a portal alone (see find)
	portal *portal
	// made is the file the claim holds, by which a path naming it under another spelling is told
	// (os.SameFile): the pipe of a portal as made, nil until mkfifo made it, and nil for an upload
	// for as long as it has created nothing. Read and written under mu.
	made fs.FileInfo
	// inPlace tells an upload writing into the file at path rather than putting a new one there
	// (see uploadInPlace), which fileLocks serialises
	inPlace bool
}

// add registers c, unless a claim holds its path already, which it returns. Two uploads writing in
// place into one file are not such a pair: fileLocks serialises them by the identity of the file,
// which leaves it whole and which an upload canceled, its handler still writing the bytes already
// sent, needs (see fileLocks). They are exempt from the answer and not from the claim: both are
// registered, so a third transfer of any kind arriving at that path meets one of them and is
// refused, where an entry for the first alone leaves the path free the moment that one ends —
// measured, a third upload then replacing the file the second was still writing into, both of them
// answered as done.
func (ps *portals) add(c *claim) (holder *claim) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.open == nil {
		ps.open = map[string][]*claim{}
	}
	for _, holder := range ps.open[c.path] {
		if !c.inPlace || !holder.inPlace {
			return holder
		}
	}
	ps.open[c.path] = append(ps.open[c.path], c)
	return nil
}

// remove forgets c, once its transfer ended: a portal once it packed up, an upload once its answer
// is decided. A claim add did not register (see add) is left alone.
func (ps *portals) remove(c *claim) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	held := ps.open[c.path]
	for i, other := range held {
		if other == c {
			held = append(held[:i], held[i+1:]...)
			break
		}
	}
	// the path is held until the last of its claims goes: the pair of uploads writing in place
	// leaves two, and whichever ends first leaves the other holding it
	if len(held) == 0 {
		delete(ps.open, c.path)
		return
	}
	ps.open[c.path] = held
}

// pipeMade records info, the pipe of the portal of c as its own Make took it: from then on a path
// naming that pipe under another spelling meets the claim too (see holding), where until then its
// string alone answered. A pipe holding nothing records nothing, and the claim keeps its string
// alone, as it was between add and here (see holding).
func (ps *portals) pipeMade(c *claim, info fs.FileInfo) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	c.made = info
}

// holding returns the claim holding the file info describes, nil without one: the identity half of
// the registry (os.SameFile against the file a claim holds), which answers where the string does
// not — the path naming one file under another spelling. It answers for a portal whose pipe is
// made and for nothing else: an upload has created nothing at its path, so there is no file of its
// to be asked about, and a path no job has created yet is the string's to answer. One file is held
// by one claim, a pipe being made where nothing is.
func (ps *portals) holding(info fs.FileInfo) *claim {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, held := range ps.open {
		for _, c := range held {
			if c.made != nil && os.SameFile(c.made, info) {
				return c
			}
		}
	}
	return nil
}

// find returns the portal open at path for session, nil without one. The path alone names it,
// whichever way it goes (P8): one path holds one pipe, and an agent coming back to a portal closes
// it with either tool. A portal of another session is none, a client reaching its own session alone,
// and so is the claim of an upload: a close closes portals.
func (ps *portals) find(path, session string) *portal {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	for _, c := range ps.open[path] {
		if c.portal != nil && c.session == session {
			return c.portal
		}
	}
	return nil
}

// heldText tells a transfer arriving at path that holder, a transfer of this ratd under way, holds
// the file it met: what holds it, whose session it is — a cancel of another session reaches
// neither (see find) — and the path to act on, the holder's own where the two differ, which is
// then the spelling the directory holds (a portal makes its pipe under its own name). act names
// what the arriving call was about to do there, for the advice to read as its next step.
func heldText(path string, holder *claim, session, act string) string {
	switch {
	case holder.portal != nil && holder.session != session:
		// its cancel would find none: a session closes its own portals alone
		return fmt.Sprintf("%s is held by a portal of another session, which alone can close it: use another path.",
			path)
	case holder.portal != nil && holder.path == path:
		return fmt.Sprintf("A portal is open at %s: close it with cancel before %s there.", path, act)
	case holder.portal != nil:
		return fmt.Sprintf("%s is the pipe of the portal open at %s: close it with cancel before %s there.", path,
			holder.path, act)
	case holder.session != session:
		return fmt.Sprintf("%s is held by an upload of another session: wait for it to end, or use another path.", path)
	default:
		// a cancel cuts it, which rat's tools take beside the paths; it is told as a wait first,
		// an upload under way ending by itself
		return fmt.Sprintf("An upload to %s is under way: wait for it to end, or cancel it, before using that path.",
			holder.path)
	}
}

// hold keeps p, held, until a close is asked or release is called, then packs it up with pack, in
// a goroutine of its own: the request of p returns meanwhile. Held once released (ratd stopping,
// handlers still running past the grace), it packs up at once.
func (ps *portals) hold(p *portal, pack func()) {
	ps.mu.Lock()
	if ps.released {
		ps.mu.Unlock()
		pack()
		return
	}
	if ps.releasing == nil {
		ps.releasing = make(chan struct{})
	}
	releasing := ps.releasing
	ps.held.Add(1)
	ps.mu.Unlock()
	go func() {
		defer ps.held.Done()
		select {
		case <-p.closeAsked:
		case <-releasing:
		}
		pack()
	}()
}

// release packs up the held portals, and returns once they did. ratd calls it once its terminals
// stopped (see run): a command reading the pipe of a portal held while ratd stops is killed with
// its terminal, or handed the end of its input by this close, which reached it under a millisecond
// after they stopped in half the runs where that was measured, nothing ordering the two (Q5).
func (ps *portals) release() {
	ps.mu.Lock()
	if !ps.released && ps.releasing != nil {
		close(ps.releasing)
	}
	ps.released = true
	ps.mu.Unlock()
	ps.held.Wait()
}

// portal is a portal open, served by one request, or held once it returned.
type portal struct {
	way           direction
	path, session string
	// claim is the entry of the portal in the registry, its own from the start: the portal holds
	// its path before its pipe exists, and until it packed up (see portals)
	claim *claim
	// pipe is the pipe of the portal at path, made by openPortal; its counters (Opened and Moved)
	// tell what the command saw, or will see before the end of its input, for the answer to a close
	pipe *pipe.Pipe
	// closeAsked is closed once a close is asked (askClose)
	closeAsked chan struct{}
	askOnce    sync.Once
	// packed is closed once the portal packed up, ending and the counters of pipe final
	packed chan struct{}
	// ending is how the portal ended, once packed
	ending portalEnding
	// left is why the removal of the pipe did not clear its path, nil where it did (see
	// removePipe, which writes it, and pipe.Pipe.Remove): the answer of the portal says what it
	// left rather than the pipe deleted, and never says it twice, one pipe being removed once.
	// Kept here because the answer to a close is written in another request than the removal
	// (closeText, called by closePortal), which has nothing else of it: written before packed is
	// closed, as ending is, and read after it.
	left error
}

// newPortal returns a portal of way at path for session, not registered yet.
func newPortal(way direction, path, session string) *portal {
	// a download is read from the pipe by its pump, an upload written into it
	pumpWay := pipe.PumpReads
	if way == upload {
		pumpWay = pipe.PumpWrites
	}
	p := &portal{way: way, path: path, session: session, pipe: pipe.New(path, pumpWay),
		closeAsked: make(chan struct{}), packed: make(chan struct{}), ending: endedOtherwise}
	p.claim = &claim{path: path, session: session, portal: p}
	return p
}

// portalEnding is how a portal ended.
type portalEnding int

const (
	// endedWhole: the end of its source, all of it delivered (a download: its command closed the
	// pipe; an upload: its body ended, all of it written into the pipe)
	endedWhole portalEnding = iota
	// endedClosed: a close was asked
	endedClosed
	// endedStopped: the command reading the pipe of an upload left before the end
	endedStopped
	// endedOtherwise: cut, failed or ratd stopping
	endedOtherwise
)

// finish ends p, packed up: what pinned its pipe is let go, and those waiting for it are told.
func (p *portal) finish() {
	p.pipe.Unpin()
	close(p.packed)
}

// askClose asks p to close; closeText tells, once it packed up, what its command saw.
func (p *portal) askClose() {
	p.askOnce.Do(func() { close(p.closeAsked) })
}

// endsClosing is called with the path of a portal as its ends are about to be closed, once the
// request or the hold no longer needs them: a hook for tests, which look then for its name, gone
// first (P9).
var endsClosing = func(string) {}

// pumpOpening is called with the path of a portal as its pump is about to open its end: a hook
// for tests, which hold it there, the portal then closing before the open begins.
var pumpOpening = func(string) {}

// pump runs the pump of the pipe of p, a download (see pipe.Pipe.Pump), calling pumpOpening first,
// at the instant it is about to open its end.
func (p *portal) pump(body io.Writer, flush func() error, ended chan<- pipe.End) {
	pumpOpening(p.path)
	p.pipe.Pump(body, flush, ended)
}

// pumpInto runs the pump of the pipe of p, an upload (see pipe.Pipe.PumpInto), calling pumpOpening
// first, at the instant it is about to open its end. The body is read only once a command opened
// the pipe: until then, it waits, sent by the client as far as the connection holds it.
func (p *portal) pumpInto(body io.Reader, ended chan<- pipe.End) {
	pumpOpening(p.path)
	p.pipe.PumpInto(body, ended)
}

// leave packs p, a download, up while its pump waits, in the open of its end, in a read, or in a
// write of the body, and returns how the pump ended, once it did; or, abandoning a pump it can not
// reach (see pipe.Pipe.OtherEnd), false. The name goes first, then the ends are closed, the end of
// the pump by the caller. link tells the link is the cause: no trailer will be read, and a write of
// the body may stay cut. A write of the body under way is cut, its connection lost with it, and a
// pump in a write its client does not take is left after 5 seconds, not at once (Q24).
func (d *daemon) leave(p *portal, controller *http.ResponseController, ended chan pipe.End, link bool) (pipe.End,
	bool) {
	// Out of a write of the body first: the lock is the pump's while it writes, and nothing else
	// ends a write a client does not take. The deadline falls on whatever write is under way, taken
	// or not (a stream flowing steadily is in one, one close in two or three), and a write it cuts
	// fails the connection: no trailer goes, the client is told by its connection failing, and the
	// answer to the close alone tells the outcome (Q24). net/http then closes that connection under
	// the write, the lock still the pump's: the close alert of TLS waits 5 seconds for a client
	// taking nothing, and closing is set only then. Rejected: closing the TCP connection under TLS
	// instead, as the stop does (see links), which a pump found out of a write must be spared, its
	// trailer still to go; and giving a write under way a moment to end before cutting it, a wait
	// in every close, its length to choose. Both are a mechanism more, for a wait that is bounded
	// and an outcome the answer to the close tells anyway. Once closing is set, the pump writes
	// nothing more, and the deadline is lifted for the trailer to go, when no write was cut. ratd
	// stopping, lifting it holds nothing: the connection is cut, closed, whatever its deadlines
	// (see links).
	_ = controller.SetWriteDeadline(time.Now())
	p.pipe.SetClosing()
	if !link {
		_ = controller.SetWriteDeadline(time.Time{})
	}
	other := p.pipe.OtherEnd()
	d.removePipe(p, nil)
	if other == nil {
		d.logger.Warn("the pipe of a portal could not be reached to end its wait: left to its command", "path",
			p.path)
		return p.pipe.Abandon(ended)
	}
	end := other.Release(ended)
	endsClosing(p.path)
	other.Close()
	return end, true
}

// stopBodyRead sets closing on p, an upload, its pump out of a read of the body, which it reads
// under the lock: a read waiting for the client (a link stalled, a client reading its file slowly)
// is cut by a read deadline first, then lifted, for the rest of the body to be read once the
// handler returns (net/http reads up to 256 KiB of it, then closes the connection gracefully,
// sending the answer first). ratd stopping, that read holds nothing: the connection is cut, closed,
// whatever its deadlines (see links). Once closing is set, the pump reads the body no more: it
// never touches it once the request returned. A deadline is set only when the lock is taken, the
// pump then possibly in a read: a read cut makes the body fail for good, the connection then
// closed at once once the handler returns, which may lose the trailer.
func (d *daemon) stopBodyRead(p *portal, controller *http.ResponseController) {
	if p.pipe.TrySetClosing() {
		return
	}
	_ = controller.SetReadDeadline(time.Now())
	p.pipe.SetClosing()
	_ = controller.SetReadDeadline(time.Time{})
}

// removePipe deletes the pipe of p, if its path still names it, or by its name alone where nothing
// names what was made (see pipe.Pipe.Remove): another file put there is not ratd's to delete. made
// is what making the pipe failed with, nil where it was made and held, and names in the warning of
// a removal that failed what each step before it failed with: an operator reading the journal then
// has every reason the path may not be clear, as the agent has the last of them (pipe.LeftText).
//
// It records the outcome on p (left) and returns it: the endings of the two handlers read the
// field, which the answer to a close, written in another request, has nothing else of. One portal
// is removed once, the branches of each handler being exclusive, so the field is the outcome of
// that one removal and not of a last one among several.
func (d *daemon) removePipe(p *portal, made error) error {
	err := p.pipe.Remove()
	p.left = err
	if err == nil {
		return nil
	}
	attrs := []any{"path", p.path}
	var notHeld *pipe.NotHeld
	if errors.As(made, &notHeld) {
		attrs = append(attrs, "hold", notHeld.Hold)
		if notHeld.Look != nil {
			attrs = append(attrs, "look", notHeld.Look)
		}
	}
	d.logger.Warn("failed to delete the pipe of a portal", append(attrs, "error", err)...)
	return err
}

// stoppingText tells the portal at path ended by ratd stopping, in the trailer of its answer, left
// being why the removal of its pipe did not clear the path, nil where it did (see removePipe): the
// pipe is told deleted only where it was. It tells no portal closed: one a command reads is held
// until the terminals stopped (Q5), after this answer.
func stoppingText(path string, left error) string {
	deleted := "deleted"
	if left != nil {
		// what was left is told after this sentence, in the same answer (pipe.LeftText): the
		// reason belongs there, with the path and the hand that deals with it
		deleted = "not deleted"
	}
	return fmt.Sprintf("ratd is stopping: the portal at %s ends with it, its pipe %s.", path, deleted)
}

// errPortalClosed is the error of a portal closed as asked.
var errPortalClosed = errors.New("portal closed as asked")

// errLinkLost is the error of a portal whose client left.
var errLinkLost = errors.New("cut: the client left")

// openPortal opens the portal of way req asks, its pipe made at the path it names, where nothing
// may be, and returns it, registered: the caller removes it once packed. Every answer echoes
// Rat-Pipe, for rat to tell a ratd older than the portals. No directory is created for a pipe: an
// opening that fails removes the pipe it made, and leaves nothing where that removal cleared its
// path, its refusal saying what it could not remove otherwise, nothing removing it later; the
// refusal is answered and returned. A path naming a directory by its form is refused whichever way
// the portal goes, the pipe being made there: a download would otherwise make it at the path
// cleaned, where an upload refuses.
func (d *daemon) openPortal(w http.ResponseWriter, req *http.Request, way direction) (*portal, []any, *result) {
	path, refused := transferPath(req, true)
	if refused != nil {
		r := refuse(w, http.StatusBadRequest, *refused)
		return nil, nil, &r
	}
	attrs := []any{"path", path, "pipe", true}
	p := newPortal(way, path, mtls.PeerName(*req.TLS))
	// Registered before the pipe is made: a portal whose pipe someone else deleted still holds its
	// path, until closed (see portals for the one instant it does not). A close finding it before its
	// pipe is made waits for it to pack up.
	if holder := d.portals.add(p.claim); holder != nil {
		r := refuse(w, http.StatusConflict, result{err: fs.ErrExist, attrs: attrs,
			text: heldText(path, holder, p.session, "opening another")})
		return nil, nil, &r
	}
	failed := func(status int, r result) (*portal, []any, *result) {
		d.portals.remove(p.claim)
		p.finish()
		r = refuse(w, status, r)
		return nil, nil, &r
	}
	// The pipe is made where nothing is, or nothing is made: no look before it. Which spellings of
	// one path reach it is the file system's answer: where it folds case or Unicode normalisation,
	// a second portal spelling its path otherwise is refused here rather than by the registry; a
	// path through a symbolic link among its directories, or another name of one file, is refused
	// here on every file system.
	if err := p.pipe.Make(); err != nil {
		if errors.Is(err, fs.ErrExist) {
			// Two causes of something at that path are the portals' own, and the sentence names
			// both: the pipe of a portal still open, which cancel closes, and the pipe an opening
			// made and could not remove, which cancel reaches not at all — the opening that left it
			// gave its claim back before refusing (failed), so no portal of this ratd holds that
			// path — and which a hand alone removes (Q9).
			r := result{err: err, attrs: attrs, text: fmt.Sprintf("%s exists: a portal makes its pipe itself, at a "+
				"path where nothing is. If it is the pipe of a portal still open, close it with cancel. A pipe an "+
				"opening could not remove is left behind too, and removed by hand.", path)}
			// One look at what is there, which only a refusal pays for: the pipe of a portal still
			// open, which the registry names along with the path to close — a true sentence where
			// this one only says something exists — or, without a claim of this ratd, the name the
			// directory holds for it (see spellingText).
			if info, lookErr := os.Lstat(path); lookErr == nil {
				if holder := d.portals.holding(info); holder != nil {
					r.text = heldText(path, holder, p.session, "opening another")
				} else if other := spellingOnDisk(path, info); other != "" {
					r.text += " " + spellingText(other)
				}
			}
			return failed(http.StatusConflict, r)
		}
		// Anything else: either the mkfifo failed, nothing made, or the pipe was made and taking
		// hold of it is what failed (pipe.NotHeld: no descriptor left, a directory that stopped
		// allowing what it allowed an instant before), so the pipe made is removed — by what the
		// look of it named, or by its name alone where that look failed too — and the reason of the
		// system told. Removing is nothing where nothing was made. A removal that did not clear the
		// path is told with it: nothing of ratd removes what is left there later, so the agent
		// holding the path is told to have it removed (P2).
		what := "Making the pipe " + path
		r := d.fileFailure(err, what, written, false)
		// The mkfifo of a NotHeld wrote the path, so the permission sentence fileFailure gives a
		// path it could not write is false of it: a pipe is there, and ratd made it. The hold being
		// refused is told as the making of the pipe failing instead, with the reason the system
		// gave, as every other failure of it is told (failureText).
		var notHeld *pipe.NotHeld
		var hold *fs.PathError
		if errors.As(err, &notHeld) && errors.As(notHeld.Hold, &hold) {
			r.text = failureText(what, hold.Err)
		}
		if left := d.removePipe(p, err); left != nil {
			r.text += " " + pipe.LeftText(path, left)
		}
		return failed(transferStatus(err), withAttrs(r, attrs))
	}
	// The claim holds what the pipe holds (pipe.Made) from now on, taken from the descriptor of what
	// the mkfifo made where one can be had, so that a file which took the name since is never what
	// this claim answers about. A look of the path here would be that second identity: it answers
	// about whatever the name holds now, which a file put there would make this claim refuse
	// another name of, while the portal itself opens nothing of it, the open of its end finding
	// another file than the pipe made (End.NotMade).
	d.portals.pipeMade(p.claim, p.pipe.Made())
	return p, attrs, nil
}

// downloadPipe serves a download from a pipe (connect.HeaderPipe): it makes a named pipe at the
// path req names, answers its headers at once, telling the portal ready, then waits for a command
// to open the pipe for writing, and sends what it writes as the body, flushed as it comes. The
// body ends cleanly once the command closed its end, the end of the source, all of it sent: the
// pipe is deleted, then its end closed. A close asked, ratd stopping, or the link lost end it
// otherwise, packing up alike, the first two telling why in the Rat-Error trailer, unless the close
// cut a write of the body, the connection lost with it (Q24), as a read of the pipe failing is told
// (see the doc of the portals). HEAD is refused, a portal opening by GET
// alone. The answer carries no Rat-Size nor Rat-Mode: a pipe has no size, and a file made
// from one takes 0600 on the side of the client (P7), whatever the bits of the pipe.
func (d *daemon) downloadPipe(w http.ResponseWriter, req *http.Request) result {
	w.Header().Set(connect.HeaderPipe, "true")
	if req.Method == http.MethodHead {
		return refuse(w, http.StatusBadRequest, result{err: connect.ErrHeader,
			text: "HEAD with Rat-Pipe: a portal is opened by GET alone, its headers telling it ready."})
	}
	p, attrs, refused := d.openPortal(w, req, download)
	if refused != nil {
		return *refused
	}
	path := p.path
	defer d.portals.remove(p.claim)
	defer p.finish()
	header := w.Header()
	header.Set("Content-Type", connect.OctetStream)
	header.Set("Trailer", connect.HeaderError)
	w.WriteHeader(http.StatusOK)
	attrs = append(attrs, "status", http.StatusOK)
	controller := http.NewResponseController(w)
	// ready: the pipe exists, nothing flowed
	if err := controller.Flush(); err != nil {
		d.removePipe(p, nil)
		return result{outcome: failed, err: d.cutError(err), attrs: append(attrs, "bytes", 0, "opened", false)}
	}
	ended := make(chan pipe.End, 1)
	go p.pump(w, controller.Flush, ended)
	var end pipe.End
	var cause error
	reached := true
	select {
	case end = <-ended:
	case <-req.Context().Done():
		cause = errLinkLost
	case <-p.closeAsked:
		cause = errPortalClosed
	case <-d.stopping:
		cause = errStopping
	}
	if cause != nil {
		end, reached = d.leave(p, controller, ended, cause == errLinkLost)
	} else {
		d.removePipe(p, nil)
	}
	if reached && end.File != nil {
		endsClosing(p.path)
		_ = end.File.Close()
	}
	attrs = append(attrs, "bytes", p.pipe.Moved(), "opened", p.pipe.Opened())
	// The pipe is told deleted only where the removal cleared its path: what it left is told
	// instead, after whichever text this ending writes (below).
	deleted := "is deleted"
	if p.left != nil {
		deleted = "could not be deleted"
	}
	var failure result
	switch {
	case cause == errPortalClosed:
		p.ending = endedClosed
		failure = result{err: cause, text: fmt.Sprintf("The portal at %s was closed, as asked: its pipe %s.",
			path, deleted)}
	case cause == errStopping:
		failure = result{err: cause, text: stoppingText(path, p.left)}
	case cause != nil:
		return result{outcome: failed, err: d.cutError(cause), attrs: attrs}
	case end.LinkErr != nil:
		// the client left, or ratd stops (see links): nobody reads a trailer
		return result{outcome: failed, err: d.cutError(end.LinkErr), attrs: attrs}
	case end.NotMade:
		failure = result{err: errors.New("pipe replaced"), text: fmt.Sprintf("%s is no longer the pipe of the portal: "+
			"something took its place before a command opened it. Nothing was copied.", path)}
	case end.PipeErr != nil:
		failure = d.fileFailure(end.PipeErr, "Reading the pipe "+path, read, false)
	default:
		p.ending = endedWhole
		return result{attrs: attrs}
	}
	if p.left != nil {
		// nothing of ratd removes it later, and no answer of this portal says it twice: one pipe,
		// one removal, one telling (pipe.Pipe.Remove)
		failure.text += " " + pipe.LeftText(path, p.left)
	}
	header.Set(connect.HeaderError, connect.EncodeError(failure.text))
	failure.outcome, failure.attrs = failed, append(failure.attrs, attrs...)
	return failure
}

// uploadPipe serves an upload into a pipe (connect.HeaderPipe): it makes a named pipe at the path
// req names, answers its headers at once, before reading any byte of the body, telling the portal
// ready, then waits for a command to open the pipe for reading, and writes the body into it as it
// comes. Its outcome is told after, in the Rat-Error trailer, the status being sent by then: none
// once the body ended cleanly and all of it was written into the pipe, the end of the source, the
// pipe then deleted and its end closed, the command seeing the end of its input; the command
// leaving before the end (a write failing with a broken pipe), a close asked, ratd stopping, a
// write of the pipe failing, otherwise. A body cut (the client gone, or failing its body on purpose, its file having
// changed) once a command opened the pipe, and ratd stopping then, hold the portal (see hold): the
// command sees no end of the cut (P5); at the stop it is killed with its terminal, or handed the
// end of its input as the release closes the pipe, nothing ordering the two (Q5). Rat-Overwrite,
// Rat-In-Place and Rat-Mode mean nothing for a pipe, made where nothing is with its own bits: they
// are not read.
func (d *daemon) uploadPipe(w http.ResponseWriter, req *http.Request) result {
	w.Header().Set(connect.HeaderPipe, "true")
	if refused := octetStreamRefusal(req); refused != nil {
		return refuse(w, http.StatusUnsupportedMediaType, *refused)
	}
	p, attrs, refused := d.openPortal(w, req, upload)
	if refused != nil {
		return *refused
	}
	path := p.path
	held := false
	defer func() {
		if !held {
			d.portals.remove(p.claim)
			p.finish()
		}
	}()
	controller := http.NewResponseController(w)
	// The answer starts before the body is read: the headers say ready, the body waits for a
	// command, as a download says ready and its body waits. Go's HTTP/1 server does not let a
	// handler answer while the body is unread, unless both directions are enabled: answering, it
	// disposes of the body first (measured with Go 1.27 over TLS: a body the client holds until the
	// headers came, the flush of the headers waits for it, and the exchange hangs; a body sent at
	// once is closed under the handler, whose reads fail, "invalid Read on closed Body"). With it,
	// over TLS, the headers reach the client in milliseconds, no byte of the body taken by then,
	// and 8 MiB sent afterwards arrive whole, the trailer telling the outcome. Rejected: an interim answer
	// saying ready (100 Continue or 102), the final one at the end, the common path, which gives an
	// upload and a download two ways to say ready. The limit (Q13): a proxy between rat and ratd
	// may hold this answer until the body ended; a portal is promised on a direct connection.
	if err := controller.EnableFullDuplex(); err != nil {
		left := d.removePipe(p, nil)
		text := "The portal can not be opened: this connection can not answer before its body is read."
		if left != nil {
			text += " " + pipe.LeftText(path, left)
		}
		return refuse(w, http.StatusInternalServerError, result{err: err, attrs: attrs, text: text})
	}
	w.Header().Set("Trailer", connect.HeaderError)
	w.WriteHeader(http.StatusOK)
	attrs = append(attrs, "status", http.StatusOK)
	// ready: the pipe exists, nothing flowed, no byte of the body read
	if err := controller.Flush(); err != nil {
		d.removePipe(p, nil)
		return result{outcome: failed, err: d.cutError(err), attrs: append(attrs, "bytes", 0, "opened", false)}
	}
	ended := make(chan pipe.End, 1)
	go p.pumpInto(req.Body, ended)
	var end pipe.End
	var cause error
	// The context of the request is not looked at: the body unread, net/http does not read the
	// connection, and sees the client gone only as the pump reads the body, which tells it.
	select {
	case end = <-ended:
	case <-p.closeAsked:
		cause = errPortalClosed
	case <-d.stopping:
		cause = errStopping
	}
	reached := true
	if cause != nil {
		// closing set, past its open is final: the pump sets it only while closing is not
		d.stopBodyRead(p, controller)
		var other *pipe.Other
		if !p.pipe.PastOpen() {
			// the pump may wait in the open of its end, which only the other end releases
			other = p.pipe.OtherEnd()
			reached = other != nil
		}
		d.removePipe(p, nil)
		if reached {
			// past the open, the pump leaves within pipe.RoomWait (see pipe.Pipe.PumpInto)
			end = <-ended
		} else {
			d.logger.Warn("the pipe of a portal could not be reached to end its wait: left to its command", "path",
				p.path)
			end, reached = p.pipe.Abandon(ended)
		}
		if other != nil {
			endsClosing(p.path)
			other.Close()
		}
		// a command found by the look of the other end too (see pipe.Pipe.OtherEnd), made by now;
		// without an end of the pump (it found no pipe, or was abandoned), nothing is there to hold
		if cause == errStopping && p.pipe.Opened() && end.File != nil {
			// Q5: the command reading stops with its terminal, after the door, the end of the pump
			// kept open until then — or is handed the end of its input as the release closes it,
			// nothing ordering its death against that close (see release). One arriving after the
			// look of the other end is not seen, nor held (Q23).
			held = true
			d.hold(p, end.File)
			stopping := stoppingText(path, p.left)
			if p.left != nil {
				stopping += " " + pipe.LeftText(path, p.left)
			}
			w.Header().Set(connect.HeaderError, connect.EncodeError(stopping))
			return result{outcome: failed, err: cause, attrs: append(attrs, "bytes", p.pipe.Moved(), "opened", true,
				"held", true)}
		}
	} else if end.LinkErr != nil {
		// The body cut: the client gone, or failing its body on purpose. It is read only once a
		// command opened the pipe, whose input the end of the pump keeps open (P5).
		d.removePipe(p, nil)
		held = true
		d.hold(p, end.File)
		return result{outcome: failed, err: d.cutError(end.LinkErr), attrs: append(attrs, "bytes", p.pipe.Moved(),
			"opened", p.pipe.Opened(), "held", true)}
	} else {
		d.removePipe(p, nil)
	}
	if reached && end.File != nil {
		endsClosing(p.path)
		_ = end.File.Close()
	}
	attrs = append(attrs, "bytes", p.pipe.Moved(), "opened", p.pipe.Opened())
	// as a download tells it (see downloadPipe): the pipe deleted only where the removal cleared
	// its path, what it left after the text of the ending
	deleted := "is deleted"
	if p.left != nil {
		deleted = "could not be deleted"
	}
	var failure result
	switch {
	case cause == errPortalClosed:
		p.ending = endedClosed
		failure = result{err: cause, text: closeText(p)}
	case cause == errStopping:
		// The answer is cut by the stop (see links), most often: told in the trailer all the
		// same, an answer ending cleanly without one being a portal done, which a client reading it
		// before the cut would take a stop for.
		failure = result{err: cause, text: stoppingText(path, p.left)}
	case end.NotMade:
		failure = result{err: errors.New("pipe replaced"), text: fmt.Sprintf("%s is no longer the pipe of the portal: "+
			"something took its place before a command opened it. Nothing was written.", path)}
	case errors.Is(end.PipeErr, syscall.EPIPE):
		p.ending = endedStopped
		failure = result{err: end.PipeErr, text: fmt.Sprintf("The command reading %s left before the end of the "+
			"stream, after %s were written into the pipe: read why in its terminal. The pipe %s.", path,
			sizeText(int(p.pipe.Moved())), deleted)}
	case end.PipeErr != nil:
		failure = d.fileFailure(end.PipeErr, "Writing the pipe "+path, written, false)
	default:
		p.ending = endedWhole
		return result{attrs: attrs}
	}
	if p.left != nil {
		// as a download tells it (see downloadPipe): once, after the text of the ending
		failure.text += " " + pipe.LeftText(path, p.left)
	}
	w.Header().Set(connect.HeaderError, connect.EncodeError(failure.text))
	failure.outcome, failure.attrs = failed, append(failure.attrs, attrs...)
	return failure
}

// hold keeps p, an upload whose request returns, held (see the doc of the portals): its name
// deleted already, its pipe kept open by file, the end of its pump, which returned, until a close
// asked or the release packs it up: file is closed, the command reading then reading what the pipe
// still holds, then the end of its input.
func (d *daemon) hold(p *portal, file *os.File) {
	d.portals.hold(p, func() {
		select {
		case <-p.closeAsked:
			p.ending = endedClosed
		default:
		}
		if file != nil {
			endsClosing(p.path)
			_ = file.Close()
		}
		d.portals.remove(p.claim)
		p.finish()
		d.logger.Info("held portal packed up", "path", p.path, "session", p.session, "closed", p.ending == endedClosed,
			"bytes", p.pipe.Moved())
	})
}

// closePortal closes the portal the request names by its path (connect.HeaderPath), for the session
// of its client certificate, and answers once it packed up, telling what its command saw: 200 when
// it closed one, 404 with none there for that session, nothing to close. It serves the endpoint of
// way, and closes the portal at the path whichever way that one goes, the path alone naming it (see
// find). The path is read as an opening reads it (see openPortal), on either endpoint: one naming
// a directory by its form names no pipe. Every answer carries the version of ratd, the 404 of none
// told apart from the one of a ratd older than the transfers; and each close is logged in one line.
func (d *daemon) closePortal(way direction) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set(connect.HeaderVersion, version.Module())
		var session string
		if req.TLS != nil {
			session = mtls.PeerName(*req.TLS)
		}
		if session == "" {
			http.Error(w, "A client certificate naming the session is required.", http.StatusBadRequest)
			return
		}
		d.status.see(session, time.Now())
		path, refused := transferPath(req, true)
		attrs := []any{"session", session, "remote", req.RemoteAddr, "direction", way}
		if refused != nil {
			http.Error(w, refused.text, http.StatusBadRequest)
			d.logger.Info("portal close", append(attrs, "outcome", "error", "error", refused.err)...)
			return
		}
		attrs = append(attrs, "path", path)
		p := d.portals.find(path, session)
		if p == nil {
			http.Error(w, fmt.Sprintf("No portal is open at %s: nothing to close.", path), http.StatusNotFound)
			d.logger.Info("portal close", append(attrs, "outcome", "message", "closed", false)...)
			return
		}
		p.askClose()
		select {
		case <-p.packed:
		case <-req.Context().Done():
			// the client left: the portal packs up all the same, nobody reads the answer
			d.logger.Info("portal close", append(attrs, "outcome", "error", "error", errLinkLost)...)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		text := closeText(p)
		if p.left != nil {
			// the close an agent asked for tells what it left, as the portal's own answer does
			text += " " + pipe.LeftText(p.path, p.left)
		}
		_, _ = io.WriteString(w, text)
		d.logger.Info("portal close", append(attrs, "outcome", "ok", "closed", true, "bytes", p.pipe.Moved(),
			"opened", p.pipe.Opened())...)
	})
}

// closeText tells what the command at the pipe of p, packed up, saw: for a download, a broken pipe
// at its next write after the bytes copied; for an upload, the end of its input after the bytes it
// saw, a stream that was not whole; or nothing, none having opened it; or that the portal had
// ended before the close took it, the end of its source or cut, or the command reading left. It
// tells the pipe deleted only where its removal cleared the path (p.left), whichever request
// writes this sentence: what was left is told after it, by the caller, pipe.LeftText carrying the
// path and the reason.
func closeText(p *portal) string {
	moved := sizeText(int(p.pipe.Moved()))
	deleted := "is deleted"
	if p.left != nil {
		deleted = "could not be deleted"
	}
	if p.way == upload {
		switch {
		case p.ending == endedWhole:
			return fmt.Sprintf("The portal at %s had ended: all of it was written into the pipe, after %s, and the "+
				"command reading it saw the end of its input. The pipe %s.", p.path, moved, deleted)
		case p.ending == endedStopped:
			return fmt.Sprintf("The portal at %s had ended: the command reading it left before the end of the stream, "+
				"after %s were written into the pipe. The pipe %s.", p.path, moved, deleted)
		case p.ending != endedClosed:
			return fmt.Sprintf("The portal at %s had ended before the close, cut after %s: the pipe %s.", p.path,
				moved, deleted)
		case !p.pipe.Opened():
			return fmt.Sprintf("Closed the portal at %s: the pipe %s. No command had opened it.", p.path, deleted)
		default:
			return fmt.Sprintf("Closed the portal at %s: the pipe %s. A command still reading it saw the end of "+
				"its input after %s, which is not the whole stream: stop it if it still runs, and do not trust what it "+
				"made of them.", p.path, deleted, sizeText(int(p.pipe.Moved())))
		}
	}
	switch {
	case p.ending == endedWhole:
		return fmt.Sprintf("The portal at %s had ended: the command writing into it closed the pipe after %s, all of "+
			"it sent. The pipe %s.", p.path, moved, deleted)
	case p.ending != endedClosed:
		return fmt.Sprintf("The portal at %s had ended before the close, cut after %s: the pipe %s.", p.path,
			moved, deleted)
	case !p.pipe.Opened():
		return fmt.Sprintf("Closed the portal at %s: the pipe %s. No command had opened it.", p.path, deleted)
	default:
		return fmt.Sprintf("Closed the portal at %s after %s: the pipe %s, and the command writing into it "+
			"gets a broken pipe at its next write.", p.path, moved, deleted)
	}
}
