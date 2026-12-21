//go:build unix

package pipe

import (
	"errors"
	"io"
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
