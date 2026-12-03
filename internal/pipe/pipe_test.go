//go:build unix

package pipe

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestReleaseWritesUntilThePumpLeft guards the release of a pump waiting in a read of its pipe
// against another command reading that pipe (Q7 of the contract): the byte written to release the
// pump may go to that command, so it is written again until the pump ended, a close and a stop
// otherwise waiting for the command writing to write again. The other command is the test, which
// takes every byte: Release returns only once the end of the pump is handed, having written more
// than one meanwhile. The users of the package guard it end to end, where the byte goes to another
// command only now and then (TestPortalCloseOtherReaders in cmd/ratd,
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
