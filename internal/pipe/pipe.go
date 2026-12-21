//go:build unix

package pipe

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Pipe is a named pipe at a path, made by the process, and the state its pump shares with whoever
// runs and leaves it.
type Pipe struct {
	path string
	// way tells whether the pump reads the pipe or writes into it, which tells how a leave looks
	// for a command (see OtherEnd)
	way Way
	// made is the pipe as made, taken from the descriptor holding it where one can be had (see
	// pin), told apart from what may take its path later
	made fs.FileInfo
	// unpin lets go of what keeps made the pipe at its path alone (see pin)
	unpin func()
	// pastOpen tells the pump opened its end while closing was not set: a command opened the pipe,
	// and the pump no longer waits in its open. seen tells a leave found a command the pump never
	// saw, by a look at the pipe (see OtherEnd). moved counts the bytes copied, read from the pipe or
	// written into it: what the command saw, or will see before the end of its input.
	pastOpen atomic.Bool
	seen     atomic.Bool
	moved    atomic.Int64
	// mu guards abandoned and the io.Reader or io.Writer, which the pump reads or writes under it
	mu sync.Mutex
	// closing tells the pump to leave: from then on it touches neither the io.Reader or io.Writer
	// nor what it reads, nor writes into the pipe. Set under mu, for the pump to look at it with
	// them; looked at without it by a write waiting for room (see writePipe).
	closing atomic.Bool
	// abandoned tells nobody waits for the pump any more, which closes its own end
	abandoned bool
}

// Way is what the pump of a pipe does with it, which a leave needs to look for a command the pump
// never saw (see OtherEnd).
type Way int

const (
	// PumpReads is a pipe its pump reads (Pump), a command writing into it.
	PumpReads Way = iota
	// PumpWrites is a pipe its pump writes into (PumpInto), a command reading it.
	PumpWrites
)

// New returns the pipe to make at path, which its pump reads or writes into as way tells, nothing
// made yet: its counters read zero, Unpin does nothing, and Make is the next step. way must be what
// the pump run on it does (Pump: PumpReads; PumpInto: PumpWrites): a leave looks for a command by
// it.
func New(path string, way Way) *Pipe {
	return &Pipe{path: path, way: way, unpin: func() {}}
}

// Path returns the path of p.
func (p *Pipe) Path() string {
	return p.path
}

// Opened tells whether a command opened p: its pump opened its end (PastOpen), or a leave found one
// by a look at the pipe (see OtherEnd and Other.Close). Final once a leave closed the other end,
// or abandoned the pump without one, or, the pump past its open, once closing is set. A command a
// leave can not see is told as none: see the doc of the package.
func (p *Pipe) Opened() bool {
	return p.pastOpen.Load() || p.seen.Load()
}

// PastOpen tells whether the pump of p opened its end while closing was not set: final once
// closing is set. False, the pump may still wait in its open, which only the other end releases
// (see OtherEnd), and a command may have opened the pipe all the same, which Opened tells.
func (p *Pipe) PastOpen() bool {
	return p.pastOpen.Load()
}

// Moved returns the bytes the pump copied, read from p or written into it: what the command saw,
// or will see before the end of its input.
func (p *Pipe) Moved() int64 {
	return p.moved.Load()
}

// Made returns the pipe Make took as made, nil where it took nothing: what tells p apart from
// whatever its path may name later, and what a caller holding p by its file (os.SameFile) holds it
// by. Taken from the descriptor of what the mkfifo made where one can be had, from a look of the
// path elsewhere (see pin), so a caller must not look the path up again for it: a look of its own
// answers about whatever the name holds by then, which may be a file p does not hold at all.
func (p *Pipe) Made() fs.FileInfo {
	return p.made
}

// Make makes p, a named pipe readable and writable by its user alone, where nothing may be, and
// takes what it made as the pipe: from the descriptor it opens of it where one can be had, from a
// look of its path elsewhere (see pin). It fails where anything is (fs.ErrExist), atomically,
// mkfifo creating the pipe or failing: no look before it. Failing otherwise, either the mkfifo
// failed and nothing was made, or taking hold of what it made failed, the pipe then at its path and
// taken as made by a look of it; the two are not told apart, and a caller that removes the pipe on
// every failure (Remove) leaves nothing either way, nothing being made for Remove to delete where
// the mkfifo is what failed. Only a look failing too leaves the pipe at its path with nothing
// naming it as made.
func (p *Pipe) Make() error {
	if err := unix.Mkfifo(p.path, 0o600); err != nil {
		return &fs.PathError{Op: "mkfifo", Path: p.path, Err: err}
	}
	// Nothing between the mkfifo and the pin: what takes the name in the one call it leaves is
	// taken for the pipe, and a look here, or a caller left to pin between two calls of its own,
	// would widen that window rather than close it, no call making a pipe and returning a
	// descriptor of it.
	if err := p.pin(); err != nil {
		// Nothing to take the pipe from but its name, and the pipe made at that name: the look
		// answers for it, as it does where no descriptor of a FIFO can be had at all, so that what
		// was made is still removed and an opening that fails leaves nothing. What the look may
		// name instead is what took the name since the mkfifo, the window a pin taken narrows.
		if made, lookErr := os.Lstat(p.path); lookErr == nil {
			p.made = made
		}
		return err
	}
	return nil
}

// Unpin lets go of what Make holds of the pipe, once it is no longer needed: a pump left behind
// (see Abandon) then touches nothing more. It does nothing where nothing is held (see pin).
func (p *Pipe) Unpin() {
	p.unpin()
}

// End is how the pump of a pipe ended: the end it opened, nil if none, which the receiver closes,
// and why. LinkErr is the io.Reader or io.Writer failing; otherwise PipeErr is the open of the pipe
// or an operation on it failing (a read, or a write, a broken pipe telling the command reading
// left), nil at the end of the source; Left tells it left because closing was set, without a File if
// its open then found no pipe, the name deleted before the pump reached it.
type End struct {
	File    *os.File
	PipeErr error
	LinkErr error
	Left    bool
	// NotMade tells the open found another file than the pipe made at its path
	NotMade bool
}

// openEnd opens the end of p for flag, blocking, as a command opening the pipe: it returns once a
// command opens the other end. What it opened is then checked to be the pipe made: a file or a link
// someone else put at its path meanwhile is not the pipe, and is left untouched, opening a file
// changing nothing of it. Another pipe put there is opened as any command would open it, the one
// thing that reaches it: a command waiting at its other end is let in, and sees it closed at once.
// It returns the end opened, or how the pump ends. An open failing once closing is set is a leave,
// not a failure of the pipe: whoever leaves deletes the name of the pipe, which a pump that had
// not reached its open yet then no longer finds.
func (p *Pipe) openEnd(flag int) (*os.File, *End) {
	file, err := os.OpenFile(p.path, flag, 0)
	if err != nil {
		// closing is set before the name is deleted: an open that missed the name sees it set
		if p.closing.Load() {
			return nil, &End{Left: true}
		}
		return nil, &End{PipeErr: err}
	}
	// what was opened may not be the pipe made (deleted, another file put there)
	if info, err := file.Stat(); err != nil || !os.SameFile(info, p.made) {
		return nil, &End{File: file, PipeErr: err, NotMade: err == nil}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing.Load() {
		return nil, &End{File: file, Left: true}
	}
	p.pastOpen.Store(true)
	return file, nil
}

// Pump opens the end of p for reading, waiting for a command to open the other for writing, then
// copies what comes into body, flushed as it comes, a small write sent at once, and hands how it
// ended on ended, unless abandoned (see Abandon). ended must have room for that end (a capacity of
// 1), for the pump to return without waiting for its receiver. Every read is followed by a look at
// closing, under the lock body is written under: once closing is set, nothing more is written, and
// the byte Other.Release wrote to release a read is never copied. p must be made.
func (p *Pipe) Pump(body io.Writer, flush func() error, ended chan<- End) {
	file, failed := p.openEnd(os.O_RDONLY)
	if failed != nil {
		p.hand(ended, *failed)
		return
	}
	buf := make([]byte, 32<<10)
	for {
		n, err := file.Read(buf)
		p.mu.Lock()
		if p.closing.Load() {
			p.mu.Unlock()
			p.hand(ended, End{File: file, Left: true})
			return
		}
		if n > 0 {
			_, writeErr := body.Write(buf[:n])
			if writeErr == nil {
				writeErr = flush()
			}
			if writeErr != nil {
				p.mu.Unlock()
				p.hand(ended, End{File: file, LinkErr: writeErr})
				return
			}
			p.moved.Add(int64(n))
		}
		p.mu.Unlock()
		switch {
		case errors.Is(err, io.EOF):
			p.hand(ended, End{File: file})
			return
		case err != nil:
			p.hand(ended, End{File: file, PipeErr: err})
			return
		}
	}
}

// PumpInto opens the end of p for writing, waiting for a command to open the other for reading,
// then copies body into the pipe, and hands how it ended on ended as Pump does. body is read under
// the lock, with a look at closing before each read, and written into the pipe out of it, a write
// waiting for room as long as the command reads slowly (see writePipe): once closing is set, body is
// read no more, SetClosing taking the lock once out of a read; what was read before, a buffer at
// most, is still written while the pipe has room for it, and the pump leaves within RoomWait once
// past its open. body is read only once a command opened the pipe: until then, nothing of it is
// taken. p must be made.
func (p *Pipe) PumpInto(body io.Reader, ended chan<- End) {
	file, failed := p.openEnd(os.O_WRONLY)
	if failed != nil {
		p.hand(ended, *failed)
		return
	}
	raw, err := file.SyscallConn()
	if err == nil {
		controlErr := raw.Control(func(fd uintptr) { err = unix.SetNonblock(int(fd), true) })
		if err == nil {
			err = controlErr
		}
	}
	if err != nil {
		p.hand(ended, End{File: file, PipeErr: &fs.PathError{Op: "write", Path: p.path, Err: err}})
		return
	}
	buf := make([]byte, 32<<10)
	for {
		p.mu.Lock()
		if p.closing.Load() {
			p.mu.Unlock()
			p.hand(ended, End{File: file, Left: true})
			return
		}
		n, err := body.Read(buf)
		p.mu.Unlock()
		if n > 0 {
			left, writeErr := p.writePipe(raw, buf[:n])
			switch {
			case writeErr != nil:
				p.hand(ended, End{File: file, PipeErr: writeErr})
				return
			case left:
				p.hand(ended, End{File: file, Left: true})
				return
			}
		}
		switch {
		case errors.Is(err, io.EOF):
			p.hand(ended, End{File: file})
			return
		case err != nil:
			p.hand(ended, End{File: file, LinkErr: err})
			return
		}
	}
}

// RoomWait bounds a wait of PumpInto for room in its pipe: the pump looks at closing that often at
// least while the command reading does not read.
const RoomWait = 20 * time.Millisecond

// writePipe writes data into p through raw, its end, non-blocking, counting the bytes written
// (moved), and returns once all of it was, or, the pipe full, once closing is set, left then true,
// or with the error of a write. The pipe full, it waits for room, RoomWait at most before looking
// at closing again: leaving never has to release a write, and never touches the pipe. So what the
// pipe holds when the pump leaves is the stream's own, the bytes after those the command read,
// which it reads then, then the end of its input: a beginning of the stream (P3), counted exactly.
// Rejected: a blocking write, released by reading the pipe through its other end, which took the
// oldest bytes out of it, those the command was to read next, the write then landing behind them,
// a hole in the stream; and closing the end under the write, which macOS does not release (see the
// doc of the package).
//
// The wait is poll(2), measured on 2026-11-25 with a FIFO, its end non-blocking: on Linux it tells
// room once a write can take some (a page), and the command reading leaving (POLLERR), the next
// write then failing with a broken pipe; on macOS it tells room once a single byte is free, where
// a write takes PIPE_BUF bytes (512) or fails, and nothing of the command leaving, the next write
// failing with a broken pipe all the same. On macOS, then, a wait may return at once with no room
// for a write: a millisecond is waited before the next one, rather than turning on the spot.
func (p *Pipe) writePipe(raw syscall.RawConn, data []byte) (left bool, err error) {
	roomTold := false
	for len(data) > 0 {
		var n int
		var writeErr error
		if err := raw.Control(func(fd uintptr) { n, writeErr = unix.Write(int(fd), data) }); err != nil {
			return false, &fs.PathError{Op: "write", Path: p.path, Err: err}
		}
		if n > 0 {
			p.moved.Add(int64(n))
			data = data[n:]
			roomTold = false
			continue
		}
		switch {
		case writeErr == nil, errors.Is(writeErr, unix.EINTR):
			continue
		case !errors.Is(writeErr, unix.EAGAIN):
			return false, &fs.PathError{Op: "write", Path: p.path, Err: writeErr}
		case p.closing.Load():
			return true, nil
		case roomTold:
			// macOS: room told for less than a write takes
			time.Sleep(time.Millisecond)
		}
		var ready int
		_ = raw.Control(func(fd uintptr) {
			ready, _ = unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}, int(RoomWait/time.Millisecond))
		})
		roomTold = ready > 0
	}
	return false, nil
}

// hand hands end on ended, the pump returning, unless it was abandoned: the pump then closes its
// own end, nobody else holding it.
func (p *Pipe) hand(ended chan<- End, end End) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.abandoned {
		if end.File != nil {
			_ = end.File.Close()
		}
		return
	}
	// buffered: the receiver reads it, or drains it as it abandons the pump
	ended <- end
}

// SetClosing tells the pump of p to leave, taking the lock the pump reads or writes its io.Reader
// or io.Writer under: once it returns, the pump touches neither any more, nor writes into the pipe.
// It waits for a read or a write of the pump in progress to return, which the caller may have to
// cut first (a deadline). A pump waiting in the open of its end, or in a read of the pipe, is not
// released: see OtherEnd.
func (p *Pipe) SetClosing() {
	p.mu.Lock()
	p.closing.Store(true)
	p.mu.Unlock()
}

// TrySetClosing does what SetClosing does if the lock is free at once, and reports whether it
// did: false, the pump may be in a read or a write of its io.Reader or io.Writer, and closing is
// not set.
func (p *Pipe) TrySetClosing() bool {
	if !p.mu.TryLock() {
		return false
	}
	p.closing.Store(true)
	p.mu.Unlock()
	return true
}

// Abandon tells the pump of p nobody waits for it any more, and returns how it ended if it had
// already, the receiver then closing its end, false otherwise: the pump then closes its own end
// once it ends. ended is the channel given to the pump.
func (p *Pipe) Abandon(ended chan End) (End, bool) {
	p.mu.Lock()
	p.abandoned = true
	p.mu.Unlock()
	select {
	case end := <-ended:
		return end, true
	default:
		return End{}, false
	}
}

// Other is the other end of a pipe, opened by OtherEnd to release a pump waiting, and, for a pipe
// its pump reads, an end watching for a command the pump never saw (see Close).
type Other struct {
	pipe *Pipe
	fd   int
	// watch is an end opened for reading without blocking, -1 if none: a pipe its pump writes into,
	// or the open failing
	watch int
}

// OtherEnd opens the other end of p, for reading and writing without blocking, which releases the
// open of the pump, and returns it, or nil if it could not reach it: only the pipe made, looked at
// by its path before it is opened, another pipe put there not being opened even for an instant (it
// would let a command waiting at it in, then end its input), and checked once opened, the path
// possibly taken in between. closing must be set. The caller closes it once the pump ended, or
// abandons a pump it can not reach (see the doc of the package).
//
// The pump not past its open, it also looks for a command the pump never saw, Opened telling it
// from then on. A pipe its pump writes into is opened for writing without blocking first, by its
// path with the same care: that open succeeds only while a command has the pipe open for reading.
// For a pipe its pump reads, an end watching it is opened for reading without blocking, which
// Close reads (see Close), and nil is not returned for that end alone failing, the look then not
// made.
func (p *Pipe) OtherEnd() *Other {
	if p.way == PumpWrites && !p.pastOpen.Load() {
		if fd, ok := p.openMade(unix.O_WRONLY); ok {
			p.seen.Store(true)
			_ = unix.Close(fd)
		}
	}
	fd, ok := p.openMade(unix.O_RDWR)
	if !ok {
		return nil
	}
	o := &Other{pipe: p, fd: fd, watch: -1}
	if p.way == PumpReads && !p.pastOpen.Load() {
		if watch, ok := p.openMade(unix.O_RDONLY); ok {
			o.watch = watch
		}
	}
	return o
}

// openMade opens p by its path for flag, without blocking, and returns the descriptor, or false if
// the path does not name the pipe made: looked at before the open, another pipe put there not being
// opened even for an instant, and checked once opened, the path possibly taken in between.
//
// That last check holds for the instant between the look and the open alone. Without it, a file
// put at the path then is taken for the other end: Release writes its byte into it, again and
// again, for as long as the pump waits for its command, and whoever leaves waits with it (measured
// on 2026-12-04, a hook between the look and the open). No test guards it: reaching that instant
// takes such a hook.
func (p *Pipe) openMade(flag int) (int, bool) {
	if info, err := os.Lstat(p.path); err != nil || !os.SameFile(info, p.made) {
		return -1, false
	}
	fd, err := unix.Open(p.path, flag|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, false
	}
	var opened unix.Stat_t
	made, ok := p.made.Sys().(*syscall.Stat_t)
	if unix.Fstat(fd, &opened) != nil || !ok || uint64(opened.Dev) != uint64(made.Dev) ||
		uint64(opened.Ino) != uint64(made.Ino) {
		_ = unix.Close(fd)
		return -1, false
	}
	return fd, true
}

// releaseEvery is how long Release waits for the pump to leave before it writes its byte again.
// Each byte is one try, which another command waiting at the pipe may win, and wins most of the
// time where it waits in a splice rather than in a read, as the cat of coreutils 9.11 does: the
// tries must come fast for a close not to take seconds. A pump alone at its pipe takes the first
// byte and leaves well within it.
const releaseEvery = 2 * time.Millisecond

// Release releases the pump of the pipe, which reads it, from a read waiting for data, and returns
// how the pump ended, received on ended, the channel given to the pump. It writes a byte into the
// pipe, which that read takes, the pump then leaving, closing set before, the byte never copied.
// The byte is written again every releaseEvery until the pump ended: another command reading the
// pipe (Q7 of What a portal promises: not prevented) may take one, and a byte written once then
// left the pump in its read, a close and a stop waiting for the command writing to write again.
// Such a command is given those bytes, which are not of the stream. A pipe full (the pump not
// waiting in a read then) takes none, and what stays in the pipe is deleted with it.
//
// It writes nothing while the pump is not past its open: the pump then leaves at its open without
// reading, and a byte would stay in the pipe, which Close would take for a command's.
func (o *Other) Release(ended <-chan End) End {
	if !o.pipe.pastOpen.Load() {
		return <-ended
	}
	again := time.NewTicker(releaseEvery)
	defer again.Stop()
	for {
		_, _ = unix.Write(o.fd, []byte{0})
		select {
		case end := <-ended:
			return end
		case <-again.C:
		}
	}
}

// Close closes o, once the pump ended or was abandoned. For a pipe its pump reads, the pump not
// past its open, it then looks at the pipe through the watching end, no writing end of the process
// left: a byte to read, or a read that would wait, tells a command wrote into the pipe, or holds it
// open for writing, Opened telling it from then on; the end of the input tells none, or one that
// left without writing.
func (o *Other) Close() {
	_ = unix.Close(o.fd)
	if o.watch < 0 {
		return
	}
	if !o.pipe.pastOpen.Load() {
		var n int
		var err error
		for {
			n, err = unix.Read(o.watch, make([]byte, 1))
			if !errors.Is(err, unix.EINTR) {
				break
			}
		}
		if n > 0 || errors.Is(err, unix.EAGAIN) {
			o.pipe.seen.Store(true)
		}
	}
	_ = unix.Close(o.watch)
}

// Remove deletes p, if its path still names the pipe Make took as made: another file put there is
// not p's to delete, and neither is anything where Make took nothing as made, a pipe nothing names
// not being deleted by its name (see Make). What took the name inside the one call Make leaves open
// is what it took as made, and is deleted here as the pipe itself. It returns the error of the
// removal, none if the pipe was already gone.
func (p *Pipe) Remove() error {
	info, err := os.Lstat(p.path)
	// nothing taken as made answers to no file: os.SameFile is false of it, whatever is at the path
	if err != nil || !os.SameFile(info, p.made) {
		return nil
	}
	if err := os.Remove(p.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
