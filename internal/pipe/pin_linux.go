package pipe

import (
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// pin takes the pipe just made as made, from the descriptor it opens of it, and keeps it the only
// file of its device and inode numbers until Unpin is called, which its owner does once it no
// longer needs the pipe. A look of the path would answer about whatever the name holds by then, so
// a file that took the name since the mkfifo would be taken for the pipe made, held as it, copied
// as it and deleted with it, every later check agreeing with itself; the descriptor answers about
// the file it holds. What is left is the one call between the mkfifo and this open, in which such
// a file is taken for the pipe all the same: nothing closes it, no system call making a pipe and
// returning a descriptor of it, and a FIFO carrying nothing naming itself to be read back through
// the descriptor (where a symbolic link names itself). O_NOFOLLOW makes that descriptor the link
// itself where a symbolic link took the name, which is then what was taken as made: the open of an
// end follows it and finds another file (see openEnd), and a removal deletes the link.
//
// The pipe made is told from what someone else may put at its path by those numbers (os.SameFile),
// and Linux gives the numbers of a file removed to the next one created: a file put at the path
// right after the pipe was removed would pass for it, be copied as what the pipe gives (for ratd,
// the stream of a download), written a byte (Other.Release) and deleted (measured on ext4 under
// overlayfs: the same inode number three times out of three, and another once something held the
// pipe). A descriptor naming the pipe without opening it (O_PATH) holds it: its numbers are given
// to no other file meanwhile, and it is no end of the pipe, the opens waiting at it not seeing it.
// Once the pump waits in its open, or opened its end, that holds the pipe as well: the pin is for
// the instant before. Once unpinned, a pump left behind (see Abandon) touches nothing more.
//
// Failing, it leaves no descriptor and takes nothing as made: the pipe is still the one made, at
// its path, which Make then names by a look of it for the caller to remove (Remove), or, where
// that look fails too, by its name alone, nothing else naming it any more.
func (p *Pipe) pin() error {
	fd, err := unix.Open(p.path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return &fs.PathError{Op: "open", Path: p.path, Err: err}
	}
	// An os.File of the descriptor is what gives the fs.FileInfo os.SameFile compares everywhere
	// else: its Stat is an fstat of the descriptor, which answers about the file it holds whatever
	// its name holds or no longer holds (measured on linux/arm64, the name removed: the numbers of
	// the pipe, nlink 0). Closing that file is closing the descriptor, and twice is no error,
	// where closing the descriptor itself twice could reach another file's.
	held := os.NewFile(uintptr(fd), p.path)
	made, err := held.Stat()
	if err != nil {
		_ = held.Close()
		return &fs.PathError{Op: "stat", Path: p.path, Err: err}
	}
	p.made = made
	p.unpin = func() { _ = held.Close() }
	return nil
}
