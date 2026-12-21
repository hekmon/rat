//go:build darwin

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// pinFile holds the file at path open. macOS has no O_PATH: an ordinary open is the pin, with the
// two flags the files a claim may be on need. O_SYMLINK opens a symbolic link itself rather than
// what it leads to, which the placeholder of a download needs — it leads nowhere, and a plain open
// of it fails "too many levels of symbolic links" (measured) — and O_NONBLOCK keeps the open of a
// FIFO from waiting for the other end, which a portal's pipe would make it do.
//
// What an ordinary open can not do is open a file its owner has no permission to read (measured: a
// file of mode 0 in a writable directory, which os.Rename over succeeds all the same) or a Unix
// socket at all. A claim is then left unpinned rather than refused (see holdOpen).
func pinFile(path string) (pinnedFile, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_SYMLINK|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return filePin{file: file}, nil
}

// filePin is a descriptor the os package wraps, whose identity os.SameFile answers for directly.
type filePin struct {
	file *os.File
}

func (p filePin) sameFile(info os.FileInfo) bool {
	held, err := p.file.Stat()
	return err == nil && os.SameFile(info, held)
}

func (p filePin) release() {
	_ = p.file.Close()
}
