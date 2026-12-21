//go:build !windows

package main

import (
	"errors"
	"syscall"
)

// claimUnsupported tells whether err, of the create of a placeholder, is a file system that can
// hold none: FAT refuses a symbolic link with EPERM (measured, as it refuses a pipe), and others
// with ENOTSUP, EOPNOTSUPP or ENOSYS, which errors.ErrUnsupported tells. Windows gives none of
// those values and refuses the kind for a reason of its own (see claim_unsupported_windows.go), as
// link_windows.go says of os.Link.
//
// EPERM is read here as "the file system can not" and not as "this process may not", and what makes
// that reading safe is where the claim is taken: the temporary file of this download was created in
// the same directory a moment earlier, so a directory the process may not write in has already
// failed, under the same name and with the same sentence. What is left for EPERM to mean by the
// time the placeholder is attempted is the kind of file being refused.
//
// Not os.Link's linkUnsupported (link_other.go, link_windows.go): that one is about a hard link,
// carries EMLINK, which says nothing of a symbolic link, and is reached where no temporary file has
// vouched for the directory.
func claimUnsupported(err error) bool {
	return errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EPERM)
}
