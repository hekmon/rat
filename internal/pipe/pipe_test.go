//go:build unix

package pipe

import (
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestReleaseWritesUntilThePumpLeft guards the release of a pump waiting in a read of its pipe
// against another command reading that pipe (Q7 of What a portal promises): the byte written to
// release the pump may go to that command, so it is written again until the pump ended, a close and
// a stop otherwise waiting for the command writing to write again. The other command is the test,
// which takes every byte: Release returns only once the end of the pump is handed, having written
// more than one meanwhile. The users of the package guard it end to end, where the byte goes to
// another command only now and then (TestPortalCloseOtherReaders in cmd/ratd,
// TestUploadFromPipeCancelOtherReaders in cmd/rat).
func TestReleaseWritesUntilThePumpLeft(t *testing.T) {
	p := New(filepath.Join(t.TempDir(), "in.pipe"), PumpReads)
	if err := p.Make(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Remove() })
	// the pump past its open, in a read: Release writes its byte only then
	p.pastOpen.Store(true)
	p.SetClosing()
	other := p.OtherEnd()
	if other == nil {
		t.Fatal("expected the other end of the pipe")
	}
	t.Cleanup(other.Close)
	reader, err := unix.Open(p.Path(), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(reader) })
	ended := make(chan End, 1)
	released := make(chan End, 1)
	go func() { released <- other.Release(ended) }()
	taken := 0
	for deadline := time.Now().Add(10 * time.Second); taken < 3; {
		n, err := unix.Read(reader, make([]byte, 16))
		switch {
		case n > 0:
			taken += n
			continue
		case err != nil && !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR):
			t.Fatalf("reading the pipe: %v", err)
		case time.Now().After(deadline):
			t.Fatalf("expected the byte written again while the pump had not ended, got %d", taken)
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-released:
		t.Fatal("expected Release to wait for the pump")
	default:
	}
	ended <- End{Left: true}
	select {
	case end := <-released:
		if !end.Left {
			t.Errorf("expected the end of the pump returned, got %+v", end)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("expected Release to return once the pump ended")
	}
}

// openWriterSoon opens p for writing, as a command redirecting its output into it does, which
// waits for the pump to open its end for reading: it fails the test unless that comes within a
// bound, a reader of its own then releasing the open left waiting.
func openWriterSoon(t *testing.T, p *Pipe) *os.File {
	t.Helper()
	opened := make(chan *os.File, 1)
	go func() {
		w, err := os.OpenFile(p.Path(), os.O_WRONLY, 0)
		if err != nil {
			t.Error(err)
		}
		opened <- w
	}()
	select {
	case w := <-opened:
		if w == nil {
			t.FailNow()
		}
		t.Cleanup(func() { _ = w.Close() })
		return w
	case <-time.After(2 * time.Second):
		if r, err := unix.Open(p.Path(), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0); err == nil {
			t.Cleanup(func() { _ = unix.Close(r) })
		}
		t.Fatal("expected the pump to open its end, letting a command writing in")
		return nil
	}
}

// TestAbandonedPumpClosesItsEnd guards a pump abandoned while it waits in the open of its end
// (Abandon returning false): nobody waits for it any more, so once a command coming late lets it
// open, it sees closing set, ends, and closes its end itself, nobody else holding it. The command
// writing then gets a broken pipe. Nothing is collected meanwhile, the loop allocating nothing: an
// os.File dropped is closed by its finalizer at a collection, in the place of the pump.
func TestAbandonedPumpClosesItsEnd(t *testing.T) {
	p := New(filepath.Join(t.TempDir(), "in.pipe"), PumpReads)
	if err := p.Make(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Remove() })
	ended := make(chan End, 1)
	go p.Pump(io.Discard, func() error { return nil }, ended)
	p.SetClosing()
	if end, ok := p.Abandon(ended); ok {
		t.Fatalf("expected the pump waiting in its open, not ended, got %+v", end)
	}
	w := openWriterSoon(t, p)
	one := []byte{0}
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		_, err := w.Write(one)
		if errors.Is(err, syscall.EPIPE) {
			break
		}
		if err != nil {
			t.Fatalf("writing into the pipe: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("expected a broken pipe, the pump abandoned closing its end as it ended")
		}
	}
}

// TestAbandonAfterTheEnd guards Abandon on a pump that had ended already, its end handed on the
// channel: that end is returned, with true, for the caller to close, the pump having left it to
// its receiver.
func TestAbandonAfterTheEnd(t *testing.T) {
	p := New(filepath.Join(t.TempDir(), "in.pipe"), PumpReads)
	if err := p.Make(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Remove() })
	ended := make(chan End, 1)
	t.Cleanup(func() {
		select {
		case end := <-ended:
			if end.File != nil {
				_ = end.File.Close()
			}
		default:
		}
	})
	go p.Pump(io.Discard, func() error { return nil }, ended)
	// a command opening the pipe, then closing it: the end of the source
	_ = openWriterSoon(t, p).Close()
	for deadline := time.Now().Add(2 * time.Second); len(ended) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("expected the pump to end at the end of its source")
		}
	}
	end, ok := p.Abandon(ended)
	if !ok || end.File == nil {
		t.Fatalf("expected the end of the pump returned, with its end to close, got %+v, %v", end, ok)
	}
	_ = end.File.Close()
}

// TestMakeHoldsThePipeItMade guards what a pipe is told from: Make takes it from the descriptor it
// opens of what its mkfifo made, not from a look of its path, and keeps hold of it, so a file that
// takes the name afterwards is never the pipe made — Remove leaves it where it is, and the open of
// an end finds another file than the pipe (End.NotMade). Where nothing holds the pipe, the numbers
// of one removed are given to the next file created, which then passes for it: measured in a
// container on overlayfs (golang:1.27, linux/arm64, 2026-12-21), the numbers were reused in 500 of
// 500 cycles with nothing holding them and in 0 of 500 with the descriptor held. The control below
// tells which of the two the file system of this run does: on APFS it gives the numbers of a
// removed file to no other file, which is what answers for a pipe where no descriptor of one can be
// had (see pin_other.go).
func TestMakeHoldsThePipeItMade(t *testing.T) {
	dir := t.TempDir()
	p := New(filepath.Join(dir, "out.pipe"), PumpReads)
	if err := p.Make(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Unpin)
	// the pipe deleted by someone else (rm in a terminal) and its name taken by a file of theirs
	if err := os.Remove(p.Path()); err != nil {
		t.Fatal(err)
	}
	theirs := []byte("not the pipe of the portal\n")
	if err := os.WriteFile(p.Path(), theirs, 0o644); err != nil {
		t.Fatal(err)
	}
	// The control: a pipe of the same directory, held by nothing, removed and its name taken the
	// same way. Logged and not asserted: whether its numbers are given to that file is the file
	// system's answer, and it is what the assertions below are worth on this run.
	control := New(filepath.Join(dir, "control.pipe"), PumpReads)
	if err := control.Make(); err != nil {
		t.Fatal(err)
	}
	control.Unpin()
	if err := os.Remove(control.Path()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(control.Path(), theirs, 0o644); err != nil {
		t.Fatal(err)
	}
	next, err := os.Lstat(control.Path())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("with nothing holding a pipe removed, the file created at its name has its numbers: %v",
		os.SameFile(next, control.made))
	if err := p.Remove(); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(p.Path()); err != nil || string(got) != string(theirs) {
		t.Errorf("expected the file that took the name of the pipe left as it was, got %q, %v", got, err)
	}
	file, end := p.openEnd(os.O_RDONLY)
	if file != nil {
		t.Cleanup(func() { _ = file.Close() })
	}
	if end != nil && end.File != nil {
		t.Cleanup(func() { _ = end.File.Close() })
	}
	if end == nil || !end.NotMade {
		t.Errorf("expected the open of an end to find another file than the pipe made, got %v, %+v", file, end)
	}
}

// denyAt makes a directory in dir and hands the path of a pipe to make in it, with the function
// taking every bit from that directory and the one giving them back, which the end of the test
// calls in any case: a directory of mode 0 denies the look of what it holds, and the removal of it.
// Taking the bits answers whether this run still reaches the pipe through that directory all the
// same, by a look of the path right after the chmod: the very question the hold is about to ask the
// kernel, in the same directory at the same instant. A test decides by that answer and never by a
// uid or a capability, which no model of them gets right: a run holding CAP_DAC_READ_SEARCH without
// CAP_DAC_OVERRIDE reaches the pipe where a reading of CAP_DAC_OVERRIDE says it does not.
func denyAt(t *testing.T, dir, name string) (path string, deny func() (reaches bool), allow func()) {
	t.Helper()
	held := filepath.Join(dir, "held")
	if err := os.Mkdir(held, 0o700); err != nil {
		t.Fatal(err)
	}
	allow = func() {
		if err := os.Chmod(held, 0o700); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(allow)
	path = filepath.Join(held, name)
	return path, func() bool {
		if err := os.Chmod(held, 0); err != nil {
			t.Error(err)
		}
		_, err := os.Lstat(path)
		return err == nil
	}, allow
}

// TestMakeTellsThePipeItCouldNotName guards what Make leaves and tells where the pipe it made can
// be named by nothing: the directory holding it loses every bit at the instant between the mkfifo
// and the hold, so the hold fails, the look of the path fails too, and Make carries what each of
// them failed with — the hold's for a caller to classify, the look's for it to tell, where no
// errors.Is of a caller sees it. The removal then reaches the name alone, and loses to the same
// directory: the FIFO is still at its path, and the sentence the caller appends says so without
// claiming it is there. Where the look taken in the seam reaches the pipe all the same the chmod
// denies nothing and the hold succeeds, which is asserted instead and reaches none of the above.
func TestMakeTellsThePipeItCouldNotName(t *testing.T) {
	dir := t.TempDir()
	path, deny, allow := denyAt(t, dir, "out.pipe")
	p := New(path, PumpReads)
	var reaches bool
	Making = func(string) { reaches = deny() }
	t.Cleanup(func() { Making = func(string) {} })
	err := p.Make()
	if reaches {
		// the branch named: this test asserts either state and skips neither, so a verbose run
		// says which one it reached by this line alone
		t.Log("the mode of the directory denied nothing: the look taken in the seam reached the pipe")
		allow()
		if err != nil || p.Made() == nil {
			t.Fatalf("expected the pipe made and held, every mode being open to this run, got %v, %v", err, p.Made())
		}
		p.Unpin()
		if err := p.Remove(); err != nil {
			t.Errorf("expected the pipe removed, got %v", err)
		}
		return
	}
	t.Log("the mode of the directory denied the look taken in the seam: nothing could name the pipe")
	// the removal is attempted where the caller attempts it, the directory still denying it
	removed := p.Remove()
	// the mode first: a look of the path, a second mkfifo at it and the cleanup of the directory
	// all need it back (a mkfifo at that path answers EACCES rather than EEXIST until then)
	allow()
	var notHeld *NotHeld
	switch {
	case !errors.As(err, &notHeld):
		t.Fatalf("expected the pipe made and not held, got %v", err)
	case notHeld.Look == nil:
		t.Error("expected the error of the look of the path, which could not name what was made")
	case p.Made() != nil:
		t.Errorf("expected nothing taken as made, got %v", p.Made())
	case !errors.Is(err, fs.ErrPermission):
		t.Errorf("expected the hold's own error to answer a caller, got %v", err)
	}
	if removed == nil {
		t.Fatal("expected the removal by name to fail with the directory denying it")
	}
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
	// The look's error travels where no caller's errors.Is reaches it: one failing because nothing
	// is at the path any more would otherwise answer a caller asking whether the directory of the
	// pipe is missing (cmd/rat), whose refusal names a cause this is not and which returns before
	// removing anything.
	both := &NotHeld{Hold: &fs.PathError{Op: "open", Path: path, Err: syscall.EACCES},
		Look: &fs.PathError{Op: "lstat", Path: path, Err: syscall.ENOENT}}
	if errors.Is(both, fs.ErrNotExist) || !errors.Is(both, fs.ErrPermission) {
		t.Errorf("expected the hold alone to answer errors.Is, got %v", both)
	}
}

// TestRemoveByNameReachesWhatHoldsTheName guards the removal of a pipe nothing names: it unlinks
// that one name, whatever it holds by then — the pipe made, or what took its name since, which no
// look of this process can tell apart any more — and it unlinks it rather than removing it, a
// directory someone put there being refused instead of deleted (os.Remove falls back to rmdir,
// which deletes an empty one without an error at all). Nothing of what is at the name is opened,
// read or written: the one act is the unlink. And where the mkfifo is what failed, nothing was made
// and the name is left with whatever is at it.
func TestRemoveByNameReachesWhatHoldsTheName(t *testing.T) {
	// the look of the path finds nothing, so nothing names the pipe: the state the removal by name
	// answers for, reached here by taking the pipe away at the instant nothing holds it yet
	Making = func(path string) {
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { Making = func(string) {} })
	for _, tc := range []struct {
		what string
		// put leaves at path what the removal then meets, and tells what must be left of it
		put  func(t *testing.T, path string)
		gone bool
	}{
		{"nothing at all, the pipe gone before it", func(*testing.T, string) {}, true},
		{"the pipe made again", func(t *testing.T, path string) {
			if err := unix.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"a file of someone else's at the name", func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte("theirs\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"a symbolic link at the name", func(t *testing.T, path string) {
			if err := os.WriteFile(path+".target", []byte("theirs\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(path+".target", path); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"a socket at the name", func(t *testing.T, path string) {
			listener, err := net.Listen("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
		}, true},
		{"an empty directory at the name", func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"a directory holding a file at the name", func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(path, "theirs"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(tc.what, func(t *testing.T) {
			// a directory of the system's own, not the test's: the name of a socket is bound to a
			// path of 104 bytes at most here, which the name of a test blows through
			dir, err := os.MkdirTemp("", "rat")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			p := New(filepath.Join(dir, "out.pipe"), PumpReads)
			if err := p.Make(); err == nil || p.Made() != nil {
				t.Fatalf("expected the pipe made and named by nothing, got %v, %v", err, p.Made())
			}
			tc.put(t, p.Path())
			err = p.Remove()
			_, lookErr := os.Lstat(p.Path())
			switch {
			case tc.gone && (err != nil || !errors.Is(lookErr, fs.ErrNotExist)):
				t.Errorf("expected the name cleared, got %v, and %v at it", err, lookErr)
			case !tc.gone && (err == nil || lookErr != nil):
				t.Errorf("expected the removal refused and the directory kept, got %v, and %v at it", err, lookErr)
			}
			if tc.what == "a symbolic link at the name" {
				if got, err := os.ReadFile(p.Path() + ".target"); err != nil || string(got) != "theirs\n" {
					t.Errorf("expected the target of the link untouched, got %q, %v", got, err)
				}
			}
		})
	}
}

// TestRemoveByIdentityUnlinksWhatItNamed guards the other branch of the removal: where the pipe
// made is named, it is deleted by one unlink of its path as well, never by os.Remove. What the hold
// names is not always the pipe — a directory put at the name in the one call Make leaves open is
// named as made and met by the removal, exactly as the pipe is — and an unlink refuses a directory
// where os.Remove's rmdir deletes an empty one with no error at all. The ordinary pipe below says
// the branch still clears the path it is there to clear.
func TestRemoveByIdentityUnlinksWhatItNamed(t *testing.T) {
	for _, tc := range []struct {
		what string
		// making is the seam, leaving at the name what the hold then names as made
		making func(t *testing.T, path string)
		gone   bool
	}{
		{"the pipe made, held and removed", func(*testing.T, string) {}, true},
		{"an empty directory at the name, named as made", func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Error(err)
			}
		}, false},
	} {
		t.Run(tc.what, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "out.pipe")
			Making = func(made string) { tc.making(t, made) }
			t.Cleanup(func() { Making = func(string) {} })
			p := New(path, PumpReads)
			if err := p.Make(); err != nil || p.Made() == nil {
				t.Fatalf("expected what the hold named taken as made, got %v, %v", err, p.Made())
			}
			t.Cleanup(p.Unpin)
			err := p.Remove()
			info, lookErr := os.Lstat(path)
			switch {
			case tc.gone && (err != nil || !errors.Is(lookErr, fs.ErrNotExist)):
				t.Errorf("expected the name cleared, got %v, and %v at it", err, lookErr)
			case !tc.gone && (err == nil || lookErr != nil || !info.IsDir()):
				t.Errorf("expected the removal refused and the directory kept, got %v, and %v at it", err, lookErr)
			}
		})
	}
}

// TestRemoveByIdentityTellsWhatItCouldNotDelete guards what a removal by identity answers, and what
// it leaves, where the directory holding the pipe refuses it: the pipe is made and held, that
// directory then loses bits the removal needs, and the removal says what it could not do — the
// reason of the unlink where the look succeeded, and the reason of its own look where that look is
// what was refused, the process then unable to tell whether its pipe is still at that name. Where
// the directory refuses nothing the path is cleared and nothing is told. Called again, on the same
// pipe, a removal answers nothing and reaches no path in any of the three: the first had the one go
// at the name, so the name a directory refused to delete is not unlinked by a second call once that
// directory allows it again — a second unlink is a retry of what the first was refused, and reaches
// whatever took the name meanwhile.
func TestRemoveByIdentityTellsWhatItCouldNotDelete(t *testing.T) {
	// reason is what a caller tells of an error of a removal, as LeftText takes it: the reason the
	// system gave, which is what two calls refused by the same directory have in common.
	reason := func(err error) error {
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			return pathErr.Err
		}
		return err
	}
	for _, tc := range []struct {
		what string
		mode fs.FileMode
	}{
		{"a directory that lost its search bit", 0o400},
		{"a directory that lost its write bit", 0o500},
		{"a directory that lost nothing", 0o700},
	} {
		t.Run(tc.what, func(t *testing.T) {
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
			// The control is a name of that directory which is not the pipe's: a look of it and the
			// unlink of it are the two calls the removal is about to make, under the same mode, in
			// the same directory, asked of the kernel rather than read from a uid or a capability,
			// which no model of them gets right (see denyAt). A run walking through the mode
			// answers both, and the removal below then clears the path.
			control := filepath.Join(held, "control")
			if err := os.WriteFile(control, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(held, "out.pipe")
			p := New(path, PumpReads)
			if err := p.Make(); err != nil || p.Made() == nil {
				t.Fatalf("expected the pipe made and held, got %v, %v", err, p.Made())
			}
			t.Cleanup(p.Unpin)
			// no seam: the pipe is made and held first, and the mode falls between the two calls
			// of this test, which is where the mode of a parent falls for a portal that opened
			if err := os.Chmod(held, tc.mode); err != nil {
				t.Fatal(err)
			}
			_, lookErr := os.Lstat(control)
			var unlinkErr error
			if lookErr == nil {
				unlinkErr = unix.Unlink(control)
			}
			removed := p.Remove()
			// the mode back before anything else: a look of the path, a second removal and the
			// cleanup of the directory all need it (see denyAt)
			allow()
			var pathErr *fs.PathError
			left := true
			switch {
			case lookErr != nil:
				// the branch named: this test asserts every state and skips none, so a verbose run
				// says which one it reached by this line alone
				t.Logf("the mode denied the look the comparison needs: %v", lookErr)
				if !errors.As(removed, &pathErr) || pathErr.Op != "lstat" || pathErr.Path != path ||
					reason(removed) != reason(lookErr) {
					t.Errorf("expected the look of the path told as it failed, %v, got %v", reason(lookErr), removed)
				}
			case unlinkErr != nil:
				t.Logf("the mode denied the unlink the removal is: %v", unlinkErr)
				if !errors.As(removed, &pathErr) || pathErr.Op != "unlink" || pathErr.Path != path ||
					reason(removed) != reason(unlinkErr) {
					t.Errorf("expected the unlink told as it failed, %v, got %v", reason(unlinkErr), removed)
				}
			default:
				t.Log("the mode denied this run nothing: the removal cleared the path")
				left = false
				if removed != nil {
					t.Errorf("expected the path cleared and nothing told, got %v", removed)
				}
			}
			if again := p.Remove(); again != nil {
				t.Errorf("expected a second removal of the same pipe to tell nothing, got %v", again)
			}
			info, err := os.Lstat(path)
			switch {
			case left && (err != nil || info.Mode().Type() != fs.ModeNamedPipe):
				t.Errorf("expected the pipe still at %s, the removal refused and no second call reaching that name, "+
					"got %v, %v", path, info, err)
			case !left && !errors.Is(err, fs.ErrNotExist):
				t.Errorf("expected the name cleared, got %v, %v", info, err)
			}
			if left {
				if err := os.Remove(path); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

// TestRemoveLeavesTheNameAMkfifoNeverTook guards the name of a pipe that was never made: a mkfifo
// failing leaves nothing to remove, and what is at that name is someone else's (P1), whatever the
// caller then does with the failure.
func TestRemoveLeavesTheNameAMkfifoNeverTook(t *testing.T) {
	path := filepath.Join(t.TempDir(), "theirs")
	if err := os.WriteFile(path, []byte("theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := New(path, PumpReads)
	if err := p.Make(); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("expected the mkfifo refused where something is, got %v", err)
	}
	if err := p.Remove(); err != nil {
		t.Errorf("expected nothing removed and nothing told, got %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "theirs\n" {
		t.Errorf("expected the file at the name untouched, got %q, %v", got, err)
	}
}
