//go:build unix && !linux

package pipe

// Pin does nothing but on Linux (see pin_linux.go): the file systems of the others (APFS on macOS)
// give the inode number of a file removed to no other file, and the pipe made is told from what
// takes its path by its numbers alone.
func (p *Pipe) Pin() error {
	return nil
}
