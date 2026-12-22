//go:build linux

package pipe

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// TestRemoveTellsThePipeItNamedAndCouldNotDelete guards the other way a pipe is left on disk: the
// hold fails, the look of the path succeeds all the same, and the removal of what it named is
// refused. The removal is then by identity rather than by name, and the sentence the caller appends
// is the same one, keyed on what the removal did and never on what the look did.
//
// Only Linux reaches that pair. The hold there is an open (pin), which runs out of descriptors
// where a look never does, so the two are told apart by RLIMIT_NOFILE alone; elsewhere the hold is
// the look, the same lstat of the same path, and a cause failing one fails the other. The directory
// of the pipe keeps its search bit and loses its write bit (0500), where a look of what it holds
// succeeds and an unlink of it is refused — the one mode that separates the two.
//
// What it asserts is what the file system answered, never a model of privilege: the removal's own
// outcome says which state this run reached, and both are asserted. A run the modes do not bind
// (uid 0 with CAP_DAC_OVERRIDE, as a container runs) deletes the pipe all the same, and the path is
// then clear, with nothing to tell.
func TestRemoveTellsThePipeItNamedAndCouldNotDelete(t *testing.T) {
	held := filepath.Join(t.TempDir(), "held")
	if err := os.Mkdir(held, 0o700); err != nil {
		t.Fatal(err)
	}
	allow := func() {
		if err := os.Chmod(held, 0o700); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(allow)
	path := filepath.Join(held, "out.pipe")
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	Making = func(string) {
		// read and search, and no write: the look of the pipe is let through and the unlink of it
		// is refused, which no other mode of the directory does
		if err := os.Chmod(held, 0o500); err != nil {
			t.Error(err)
		}
		// no descriptor left for the open the hold takes, which is what fails it where the look
		// succeeds: the mechanism TestPortalPinFailing drives through ratd
		none := limit
		none.Cur = 0
		if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &none); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { Making = func(string) {} })
	p := New(path, PumpReads)
	err := p.Make()
	// the descriptors back before anything else: everything below needs one, a file to read and a
	// failure of this test to report included
	if restored := unix.Setrlimit(unix.RLIMIT_NOFILE, &limit); restored != nil {
		t.Fatal(restored)
	}
	// the removal is attempted where the caller attempts it, the directory still refusing the unlink
	removed := p.Remove()
	// the mode back before the path is read: the cleanup of the directory needs it too
	allow()
	var notHeld *NotHeld
	switch {
	case !errors.As(err, &notHeld):
		t.Fatalf("expected the pipe made and not held, got %v", err)
	case !errors.Is(err, unix.EMFILE):
		t.Errorf("expected the hold out of descriptors, the mode of the directory denying nothing, got %v", err)
	case notHeld.Look != nil:
		t.Errorf("expected the look of the path to have named what was made, got %v", notHeld.Look)
	case p.Made() == nil:
		t.Error("expected the pipe the look named taken as made")
	}
	if removed == nil {
		// the branch named: this test asserts either state and skips neither, so a verbose run
		// says which one it reached by this line alone
		t.Log("the mode of the directory denied nothing: the unlink of the pipe cleared its path")
		// the run reaches the pipe whatever the mode says, so the removal cleared the path: there
		// is nothing left to tell, and this reaches none of the above
		if info, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("expected nothing left at %s, the removal having answered nothing, got %v, %v", path, info, err)
		}
		return
	}
	t.Log("the mode of the directory denied the unlink of the pipe: it is still at its path")
	if text := LeftText(path, removed); text != "Removing the pipe made at "+path+" failed: permission denied. "+
		"Nothing removes it later: whatever is at that path is removed by hand." {
		t.Errorf("the sentence of a removal that did not clear the path: %q", text)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode().Type() != fs.ModeNamedPipe {
		t.Errorf("expected the pipe still at %s, nothing having removed it, got %v, %v", path, info, err)
	}
	if err := os.Remove(path); err != nil {
		t.Error(err)
	}
}
