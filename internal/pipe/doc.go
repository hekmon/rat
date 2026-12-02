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
// by the device and inode numbers it had once made (os.SameFile). Linux reuses those numbers: the
// pipe is pinned (Pin) for as long as its owner needs it. Every operation by its path (opening an
// end, opening the other end, removing it) first checks the path still names the pipe made, and a
// file or a link someone else put there is left untouched.
//
// A pump (Pump, a command writing into the pipe; PumpInto, a command reading it) waits in the plain
// blocking open of its end, which returns once a command opens the other one: until then nothing
// flows, nothing is read, and no byte is written into a pipe nobody reads (rejected: taking its end
// at once, then looking for a command, which loses the end of a stream). It then copies what
// comes, until the end of the source, and hands how it ended (End) on a channel. Whoever runs it
// leaves it by setting closing (SetClosing), which the pump looks at under the lock it reads or
// writes the io.Reader or io.Writer under: from then on, it touches neither, nor writes into the
// pipe.
//
// Leaving the wait of a pump takes the other end of the pipe, opened by the package itself
// (OtherEnd): open for reading and writing without blocking, one descriptor holding both ends, it
// releases an open waiting for the other side, whichever of the two ran first, with no race on
// whether the open had begun while the name of the pipe is there; whoever leaves then deletes that
// name, and a pump reaching its open only after finds no pipe, which is a leave too, closing being
// set (see End.Left). A byte written on it (Other.Release) releases a read waiting for
// data, a byte never copied, the pump looking at closing, set before, after every read. A pump
// writing into the pipe (PumpInto) needs it only for its open: past it, it writes into the pipe
// without blocking, waiting for room a bounded time, and leaves by itself once closing is set (see
// writePipe), nothing read out of the pipe, which keeps what the command is to read next. Closing
// the file of the pump would not do: on macOS, where Go keeps a FIFO out of its poller (kqueue
// misses the close of its last writer), a read or a write waiting holds the descriptor, and Close
// returns while it waits on (measured on macOS with Go 1.27, as poll(2) missing the close of the
// writer is); Linux releases it, but one mechanism serves both. The other end is opened by the name
// of the pipe, once checked to be the pipe made: a name deleted by someone else (rm in a terminal),
// or another file in its place, can not be reached. The pump is then left to end by itself
// (Abandon), closing its own end once its command closes or reads, whoever ran it returning
// meanwhile: a stop is never delayed, at the price of a goroutine and a descriptor left while that
// command holds the pipe, or forever for an open that waits for a command at a pipe nobody can name
// any more.
package pipe
