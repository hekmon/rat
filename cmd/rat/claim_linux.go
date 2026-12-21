//go:build linux

package main

import (
	"io/fs"
	"syscall"

	"golang.org/x/sys/unix"
)

// pinFile holds the file at path open, without opening any end of it: O_PATH names a file and
// nothing more, needs no permission on it and blocks on nothing, which a FIFO would. O_NOFOLLOW is
// not optional — the placeholder of a download is a symbolic link leading nowhere, which O_PATH
// alone resolves and fails ENOENT for — and these are the flags internal/pipe already pins the pipe
// of a portal with (see pin there), so a claim is held the way a pipe already is.
func pinFile(path string) (pinnedFile, error) {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	return pathPin{fd: fd}, nil
}

// pathPin is a descriptor opened with O_PATH, which is no *os.File: the os package can not stat
// what it can not wrap, so the two numbers os.SameFile compares are read and compared here, as
// internal/pipe reads and compares them of its own pin.
type pathPin struct {
	fd int
}

func (p pathPin) sameFile(info fs.FileInfo) bool {
	var held unix.Stat_t
	want, ok := info.Sys().(*syscall.Stat_t)
	if !ok || unix.Fstat(p.fd, &held) != nil {
		return false
	}
	return held.Dev == want.Dev && held.Ino == want.Ino
}

// holdsLink reads the link the descriptor holds, through the descriptor and not through the path:
// readlinkat with an empty path answers about the link an O_PATH|O_NOFOLLOW descriptor names, which
// is the one way to ask what the create made rather than what is at the name now. A descriptor
// holding anything else answers nothing — a regular file gives EINVAL — so what took the name as
// this descriptor was being taken is told from the placeholder rat made, which names itself.
//
// The buffer is one byte longer than the target: readlinkat truncates silently, so a link leading
// somewhere longer would otherwise pass for one leading exactly to target.
func (p pathPin) holdsLink(target string) bool {
	read := make([]byte, len(target)+1)
	n, err := unix.Readlinkat(p.fd, "", read)
	return err == nil && string(read[:n]) == target
}

func (p pathPin) release() {
	_ = unix.Close(p.fd)
}
