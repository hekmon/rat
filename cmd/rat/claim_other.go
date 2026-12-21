//go:build !linux && !darwin

package main

import (
	"os"
)

// pinFile holds the file at path open, with an ordinary open: the systems left are those with
// neither Linux's O_PATH nor the flags of macOS, Windows among them, where no test of rat runs at
// all. An open that refuses the file leaves the claim unpinned rather than refusing the transfer
// (see takeClaim), which is what keeps a download working wherever the kinds of file a claim is
// taken on can not be opened.
func pinFile(path string) (pinnedFile, error) {
	file, err := os.Open(path)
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

// holdsLink is true: these systems read no link through a descriptor either, and Windows, where the
// open resolves the placeholder instead of holding it, takes no descriptor at all. What the
// descriptor holds is told from the look of the path beside it, which answers about whatever is at
// the name, a file that took it inside the open included.
func (p filePin) holdsLink(string) bool { return true }

func (p filePin) release() {
	_ = p.file.Close()
}
