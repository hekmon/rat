//go:build unix && !linux

package pipe

import "os"

// pin takes the pipe just made as made, from a look of its path, and pins nothing: no descriptor of
// a FIFO can be had here without changing what the pipe is — an ordinary open of one blocks until a
// command opens the other end (measured on macOS: 1.5 s and still waiting, where O_NONBLOCK returns
// at once), and what O_NONBLOCK opens is a read end, which a portal does not have — so a pipe has
// nothing but its name to be told by. The file systems of these systems (APFS on macOS) give the
// inode number of a file removed to no other file, so the pipe made is told from what takes its
// path by its numbers alone, which is what Linux needs a descriptor for (see pin_linux.go). The
// look has a window of its own, which no platform spares here: a file that took the name between
// the mkfifo and this call is taken for the pipe made, where Linux leaves only the instant of its
// open.
func (p *Pipe) pin() error {
	made, err := os.Lstat(p.path)
	if err != nil {
		return err
	}
	p.made = made
	return nil
}
