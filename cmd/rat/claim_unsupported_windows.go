package main

import (
	"errors"
	"syscall"
)

// errorPrivilegeNotHeld is ERROR_PRIVILEGE_NOT_HELD, which CreateSymbolicLinkW, behind os.Symlink,
// gives a process that does not hold SeCreateSymbolicLinkPrivilege: an administrator holds it, and
// so does any user with developer mode on, where an ordinary user does not. It is the answer of the
// system and not of the file system, and it is read here as the same thing all the same — this
// machine holds no placeholder — because what the download does about it is what it does on a file
// system that holds none: it copies, unclaimed, rather than being withdrawn where it works.
const errorPrivilegeNotHeld = syscall.Errno(1314)

// claimUnsupported tells whether err, of the create of a placeholder, is a system or a file system
// that can hold none: ERROR_PRIVILEGE_NOT_HELD above, and ERROR_NOT_SUPPORTED or
// ERROR_CALL_NOT_IMPLEMENTED, which errors.ErrUnsupported tells, as link_windows.go reads them of a
// hard link. None of the Unix values is one of them, Go's syscall.EPERM being a value of its own
// here (see claim_unsupported_other.go), so none is asked about.
//
// Windows runs no test of rat (see AGENTS.md): what this reads is the value the system documents,
// unverified by a run.
func claimUnsupported(err error) bool {
	return errors.Is(err, errorPrivilegeNotHeld) || errors.Is(err, errors.ErrUnsupported)
}
