package pipe

import (
	"io/fs"
	"syscall"

	"golang.org/x/sys/unix"
)

// Pin keeps p, made, the only file of its device and inode numbers until Unpin is called, which its
// owner does once it no longer needs the pipe. The pipe made is told from what someone else may put
// at its path by those numbers (os.SameFile), and Linux gives the numbers of a file removed to the
// next one created: a file put at the path right after the pipe was removed would pass for it, be
// copied as what the pipe gives (for ratd, the stream of a download), written a byte
// (Other.Release) and deleted (measured on ext4 under overlayfs: the same inode number three times
// out of three, and another once something held the pipe). A descriptor naming the pipe without
// opening it (O_PATH) holds it: its numbers are given to no other file meanwhile, and it is no end
// of the pipe, the opens waiting at it not seeing it. Once the pump waits in its open, or opened
// its end, that holds the pipe as well: the pin is for the instant before. Once unpinned, a pump
// left behind (see Abandon) touches nothing more. One gap is left, which nothing closes, no system
// call making a pipe and returning a descriptor of it: the path taken between the pipe being made
// and this call, which fails then with ErrTaken, what was opened not being the pipe made. Any other
// failure is the pin's own (no descriptor left), the pipe still the one made, for the caller to
// remove (Remove).
func (p *Pipe) Pin() error {
	fd, err := unix.Open(p.path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return &fs.PathError{Op: "open", Path: p.path, Err: err}
	}
	var pinned unix.Stat_t
	want, ok := p.made.Sys().(*syscall.Stat_t)
	if err := unix.Fstat(fd, &pinned); err != nil {
		_ = unix.Close(fd)
		return &fs.PathError{Op: "stat", Path: p.path, Err: err}
	}
	if !ok || pinned.Dev != want.Dev || pinned.Ino != want.Ino {
		_ = unix.Close(fd)
		return &fs.PathError{Op: "open", Path: p.path, Err: ErrTaken}
	}
	p.unpin = func() { _ = unix.Close(fd) }
	return nil
}
