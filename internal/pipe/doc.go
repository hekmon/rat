// Package pipe serves a named pipe from a process, an end of a portal (see Portals in
// cmd/ratd/README.md): it makes the pipe at a path where nothing may be, waits in the open of its
// end for a command to open the other, then copies what comes between the pipe and an io.Reader or
// an io.Writer, until the end of the source, or until whoever runs it leaves. It holds the
// mechanics of the pipe, and the pitfalls measured on Linux and macOS behind them, in one place for
// whoever holds such an end: nothing of what is around a portal, no HTTP, no registry, no time
// limit, nothing told to an agent. It is Unix only: built for Windows, where every package but
// those of ratd and tmux is vetted, it is empty.
//
// A Pipe is made (Make) at its path, where nothing may be, mkfifo failing where anything is, and is
// told from what may take its path later, deleted by someone else (rm in a terminal) or replaced,
// by the device and inode numbers it had once made (os.SameFile). Those numbers are taken from a
// descriptor of the pipe where one can be had, not from a look of its path, which answers about
// whatever the name holds by then — what took the name since the mkfifo included; that descriptor
// also holds the pipe, Linux giving the numbers of a file removed to the next file created, until
// its owner lets go of it (Unpin). Where no descriptor of a FIFO can be had, a look answers
// instead, with the window that leaves (see pin). Every operation by its path checks that
// the path names the pipe made, and a file or a link someone else put there is left untouched:
// opening the other end and removing it look before; the open of an end, blocking, can only look at
// what it opened (see openEnd).
//
// A pump (Pump, a command writing into the pipe; PumpInto, a command reading it) waits in the plain
// blocking open of its end, which returns once a command opens the other one: until then nothing
// flows, nothing is read, and no byte is written into a pipe nobody reads (rejected: taking its end
// at once, then looking for a command, which loses the end of a stream). It then copies what
// comes, until the end of the source, and hands how it ended (End) on a channel. Whoever runs it
// leaves it by setting closing (SetClosing), which the pump looks at under the lock it reads or
// writes the io.Reader or io.Writer under: from then on, it touches neither. A pump writing into
// the pipe may still write there what it had read before, a buffer at most, while the pipe has
// room for it: bytes of the stream, in order.
//
// Leaving the wait of a pump takes the other end of the pipe, opened by the package itself
// (OtherEnd): open for reading and writing without blocking, one descriptor holding both ends, it
// releases an open waiting for the other side, whichever of the two ran first, with no race on
// whether the open had begun while the name of the pipe is there; whoever leaves then deletes that
// name, and a pump reaching its open only after finds no pipe, which is a leave too, closing being
// set (see End.Left); where that removal was refused the name is there still and such an open may
// reach the pipe, the same look at closing making it a leave. A byte written on it (Other.Release),
// the pump past its open, releases a read waiting for data, a byte never copied, the pump looking
// at closing, set before, after every read; it is written again until the pump left, another
// command reading the pipe (not prevented) possibly taking one, which written once would leave a
// close and a stop waiting for the command writing to write again. A pump writing into the pipe
// (PumpInto) needs it only for its open: past it, it writes into the pipe without blocking, waiting
// for room a bounded time, and leaves by itself once closing is set (see writePipe), nothing read
// out of the pipe, which keeps what the command is to read next. Closing the file of the pump would
// not do: on macOS, where Go keeps a FIFO out of its poller (kqueue misses the close of its last
// writer), a read or a write waiting holds the descriptor, and Close returns while it waits on
// (measured on macOS with Go 1.27, as poll(2) missing the close of the writer is); Linux releases
// it, but one mechanism serves both. The other end is opened by the name of the pipe, once checked
// to be the pipe made: a name deleted by someone else (rm in a terminal), or another file in its
// place, can not be reached. The pump is then left to end by itself (Abandon), closing its own end
// once its command closes or reads, whoever ran it returning meanwhile: a stop is never delayed, at
// the price of a goroutine and a descriptor left while that command holds the pipe, or forever for
// an open that waits for a command at a pipe nobody can name any more.
//
// A command may open the pipe and the pump not see it: its goroutine not rescheduled yet out of the
// open as closing is set, or the command let in by the other end itself as the pump leaves. Told
// as none, a command that read the end of its input, or whose bytes were dropped, would go
// unaccounted for. So whether the pump passed its open (PastOpen), which decides whether the other
// end is needed, is told apart from whether a command opened the pipe (Opened), which a leave also
// finds by a look at the pipe, the pump not past its open. Each direction has its own look, by what
// was measured on Linux and macOS while a pump waits in its open:
//
//   - A pipe the pump writes into (PumpWrites): before the other end is opened, an open of the pipe
//     for writing without blocking succeeds while a command has it open for reading, and fails
//     (ENXIO) otherwise, the open of the pump waiting not counting as a reader. Looking at the end
//     the pump holds instead would not do: on macOS nothing on a writing end tells whether a reader
//     is left (poll and kqueue tell the same with and without one).
//   - A pipe the pump reads (PumpReads): an end opened for reading without blocking along with the
//     other end is read once the other end is closed, no writing end of the process left: a byte
//     tells a command wrote (its byte, Other.Release writing none then), a read that would wait
//     tells a command holds the pipe open for writing, the end of the input tells none. The look of
//     the other direction would not do here: on Linux, an open for reading that waits counts as a
//     reader, the pump's own among them.
//
// Two commands are still told as none: for a pipe the pump writes into, one arriving between the
// look and the deletion of the name, let in by the other end, which sees the end of its input (a
// few system calls here, up to a few hundred microseconds for the open of that command on macOS);
// for a pipe the pump reads, one that opened it and left without writing, whose open leaves
// nothing to read.
package pipe
