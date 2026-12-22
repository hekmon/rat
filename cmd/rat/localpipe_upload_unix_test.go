//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hekmon/rat/connect"
	"golang.org/x/sys/unix"
)

// The tests of upload_file from a local pipe (local_pipe): against ratd itself for what it does by
// itself, against a fake ratd for what a test must provoke (a cut, a stall, a refusal midway or at
// the end, an answer lost or late), as ratd_unix_test.go tells. The command writing into the pipe
// is the test, as a command in a shell would write (see startWriting).

// written is how a command writing into a pipe ended: the bytes it wrote, and the error of its
// writes, a broken pipe telling the reader left.
type written struct {
	n   int
	err error
}

// startWriting runs a command writing content into the pipe at path, as one redirected into it (tar
// -c dir > PIPE), in the background: it opens the pipe for writing, blocking until a reader opened
// it, writes the first bytes of content, then, once more is closed (unless nil), the rest, and
// closes its end. The returned channels tell how it ended, and that its first bytes were written. A
// write of Go into a pipe whose reader left fails with EPIPE, no signal being raised for a
// descriptor other than stdout or stderr: the broken pipe of a command in a shell.
//
// Its open, which waits for a reader, and its wait on more are bounded: neither ends on its own.
//
// Its writes have no bound of their own, and nothing of the test ends them: the program closes the
// read end of the pipe as it stops, in a cleanup registered before this helper's and so run after
// it. That is why the goroutine writing reports nothing itself, whatever it meets: a report of its
// own could come once the test has completed, cleanups included, which panics instead of failing.
// It records what it met, and the cleanup below, which runs on the test's goroutine, closes the
// write end first, joins the goroutine and reports what it recorded. Closing that end ends a write
// waiting in the kernel where a pipe opened this way is polled, which is Linux and not macOS: there
// the write waits on, and the join gives up and reports that instead. The errors of the writes
// travel on the channel returned, for the test to assert on.
func startWriting(t *testing.T, path string, content []byte, first int, more <-chan struct{}) (<-chan written,
	<-chan struct{}) {
	t.Helper()
	ended, firstWritten := make(chan written, 1), make(chan struct{})
	finished := make(chan struct{})
	// the open in a goroutine of its own: an open of a pipe takes no bound, and w is read, by the
	// goroutine below and by the cleanup, only once opened is closed
	var w *os.File
	var openErr error
	opened := make(chan struct{})
	go func() {
		defer close(opened)
		w, openErr = os.OpenFile(path, os.O_WRONLY, 0)
	}()
	// bound: the open waits for the pump to open its end, and more for the release the calling test
	// registers as a cleanup (releasing) and calls in its body where it reaches that line, both of
	// which it reaches after a wait of its own, either a call of a transfer tool (transferWait,
	// which a test may have lowered, plus exchangeBound, as (*transferTest).call reads them) or a
	// condition (conditionBound), with stepBound beyond the longer of the two. That cleanup is what
	// ends the wait on more whatever the test does next: a failure before the release cannot skip
	// it, so the wait ends there rather than take the bound in full. Read here, on the test's
	// goroutine: a test lowering transferWait later would otherwise have it read while it is
	// written. The join below outlives those steps by joinMargin rather than race them.
	bound := max(transferWait+exchangeBound, conditionBound) + stepBound
	// failed is what the command writing met waiting for the test, written by the goroutine below and
	// read here once it ended, which close(finished) tells
	var failed error
	t.Cleanup(func() {
		// the write end closed before the join: a write into this pipe ends when the program closes
		// its own end, which it does as it stops, after this cleanup, so a write still waiting would
		// outlive the join and the test with it. Waited for, since the open may not have returned
		// yet, and bounded by it: the goroutine gives up on the open after bound, and finished then
		// tells there is no end to close. The close ends the write where a pipe opened this way is
		// polled, which is Linux and not macOS (where os.File refuses a deadline on one); a write
		// already waiting in the kernel there stays, and the join below reports it instead. Either
		// way nothing is reported late: the goroutine reports nothing at all.
		select {
		case <-opened:
			if w != nil {
				_ = w.Close()
			}
		case <-finished:
		}
		if released(t, bound+joinMargin, "the command writing into the pipe "+path+" ending", finished) &&
			failed != nil {
			t.Error(failed)
		}
	})
	go func() {
		defer close(finished)
		var once sync.Once
		firstDone := func() { once.Do(func() { close(firstWritten) }) }
		defer firstDone()
		select {
		case <-opened:
		case <-time.After(bound):
			failed = fmt.Errorf("a reader opening the pipe %s did not happen within %s", path, bound)
			return
		}
		if openErr != nil {
			ended <- written{err: openErr}
			return
		}
		n, err := writePieces(w, content[:first])
		firstDone()
		if err == nil {
			if more != nil {
				select {
				case <-more:
				case <-time.After(bound):
					failed = fmt.Errorf("the test letting the command write the rest into the pipe %s did not happen "+
						"within %s", path, bound)
					// its end closed all the same: a command reading waits for that to see the end of its input
					_ = w.Close()
					return
				}
			}
			var rest int
			rest, err = writePieces(w, content[first:])
			n += rest
		}
		if closeErr := w.Close(); err == nil {
			err = closeErr
		}
		ended <- written{n: n, err: err}
	}()
	return ended, firstWritten
}

// writePieces writes data into w in pieces of 16 KiB, as a command writes as it goes, and returns
// the bytes written and the error of the first write failing.
func writePieces(w io.Writer, data []byte) (int, error) {
	n := 0
	for n < len(data) {
		wrote, err := w.Write(data[n:min(n+16<<10, len(data))])
		n += wrote
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

// endedSoon returns how a command writing ended, within a bound. That bound outlives the ones
// startWriting gives the steps of the command, the open of the pipe above all: below them, this
// wait gives up first and blames the command for not ending, above the open that never happened,
// which is the cause. Read on the test's goroutine, where endedSoon is always called, failing with
// t.Fatal.
func endedSoon(t *testing.T, ended <-chan written) written {
	t.Helper()
	bound := max(transferWait+exchangeBound, conditionBound) + 2*stepBound
	select {
	case w := <-ended:
		return w
	case <-time.After(bound):
		t.Fatalf("the command writing into the pipe did not end within %s", bound)
		return written{}
	}
}

// expectBrokenPipe fails the test unless the command writing ended on a broken pipe (P6).
func expectBrokenPipe(t *testing.T, ended <-chan written) {
	t.Helper()
	if w := endedSoon(t, ended); !errors.Is(w.err, syscall.EPIPE) {
		t.Errorf("expected the command writing told by a broken pipe, got %d bytes written, %v", w.n, w.err)
	}
}

// expectNoTemporaryEventually fails the test unless no temporary file of a transfer remains under
// root, eventually: ratd removes the one of an upload cut as it sees the cut.
func expectNoTemporaryEventually(t *testing.T, root string) {
	t.Helper()
	waitUntil(t, "no temporary file left in "+root, func() bool {
		left := false
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			left = left || err == nil && strings.Contains(entry.Name(), ".rat-")
			return nil
		})
		return !left
	})
}

// expectMissing fails the test unless nothing is at path.
func expectMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected nothing at %s, got %v", path, err)
	}
}

// uploadPipeArgs are the arguments of an upload from the local pipe in.pipe to remote, with more.
func uploadPipeArgs(remote string, more map[string]any) map[string]any {
	args := map[string]any{"local_path": "in.pipe", "remote_path": remote, "local_pipe": true}
	for k, v := range more {
		args[k] = v
	}
	return args
}

// openUploadPipe calls tr for an upload from in.pipe to remote, with more, and fails the test unless
// it is told ready.
func openUploadPipe(t *testing.T, tr *transfers, remote string, more map[string]any) {
	t.Helper()
	if text, _ := callTold(t, tr, context.Background(), uploadTool, uploadPipeArgs(remote, more)); !strings.HasPrefix(text,
		"The portal is open: ") {
		t.Fatalf("expected the portal ready, got %q", text)
	}
}

// TestRealRatdUploadFromPipe guards an upload from a local pipe into a remote file against ratd: the
// first call answers ready before any command, naming the full path of the pipe (P2, Q14), nothing
// at the remote path yet; a progress call tells the bytes read from the pipe, with no total (Q8);
// the command writing several MiB in pieces, then closing its end, the call tells it uploaded (P4,
// Q3), the remote file the bytes written, in order (P3), with the bits of the pipe, 0600 minus the
// umask (P7), the pipe deleted, no temporary file left (P10).
func TestRealRatdUploadFromPipe(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-uploadpipe")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "dst.bin")
	pipe := filepath.Join(tt.local, "in.pipe")
	args := uploadPipeArgs(remote, nil)
	text, isError := callTold(t, tr, context.Background(), uploadTool, args)
	if want := "The portal is open: " + pipe + " is a pipe on your machine, and what a command writes into it is " +
		"copied to " + remote + ", on the machine of the terminals; nothing has flowed yet. Start that command in the " +
		"background of your shell, which otherwise waits on it (for example: tar -c dir > " + pipe + " &), then call " +
		"upload_file again with the same paths to follow it, or with cancel to close it."; isError || text != want {
		t.Fatalf("expected the portal ready, got %v: %q, expected %q", isError, text, want)
	}
	expectFIFO(t, pipe)
	expectMissing(t, remote)
	// shortened once ready was told alone: an opening slower than the short wait (the first request
	// to a ratd just started, a loaded machine) would be told still opening
	shortWait(t, time.Second)
	content := make([]byte, 6<<20)
	for i := range content {
		content[i] = byte(i * 7)
	}
	more := make(chan struct{})
	ended, firstWritten := startWriting(t, pipe, content, 1<<20, more)
	letMore := releasing(t, more)
	returnsSoon(t, "the first bytes of the command", firstWritten)
	j := onlyJob(t, tr)
	waitUntil(t, "the first bytes read from the pipe", func() bool { return j.moved.Load() == 1<<20 })
	text, _ = callTold(t, tr, context.Background(), uploadTool, args)
	if !strings.HasPrefix(text, "Still copying what is written into in.pipe to "+remote+": 1 MiB, and nothing moved ") ||
		strings.Contains(text, " of ") || strings.Contains(text, " left") {
		t.Errorf("expected the bytes read told, with no total nor time left, got %q", text)
	}
	letMore()
	if w := endedSoon(t, ended); w.err != nil || w.n != len(content) {
		t.Fatalf("expected the command to write all of it, got %d bytes, %v", w.n, w.err)
	}
	shortWait(t, 20*time.Second)
	text, isError = callTold(t, tr, context.Background(), uploadTool, args)
	if !strings.HasPrefix(text, "Uploaded what was written into in.pipe to "+remote+" (6 MiB): created. The command "+
		"writing closed its end of the pipe, which is deleted: its exit status tells whether that was all.") || isError {
		t.Errorf("expected the upload told done, got %v: %q", isError, text)
	}
	expectContent(t, remote, content, 0o600&^umask())
	expectNoPipe(t, pipe)
	expectNothingLeft(t, tt.local)
	expectNoTemporary(t, tt.remote)
}

// TestRealRatdUploadFromPipeEmpty guards an empty stream, the command opening the pipe and closing
// it at once: done, the remote file created empty (P4).
func TestRealRatdUploadFromPipeEmpty(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-uploadpipeempty")
	remote := filepath.Join(tt.remote, "empty.bin")
	args := uploadPipeArgs(remote, nil)
	tt.expect(t, uploadTool, args, false, "The portal is open: ")
	ended, _ := startWriting(t, filepath.Join(tt.local, "in.pipe"), nil, 0, nil)
	if w := endedSoon(t, ended); w.err != nil {
		t.Fatal(w.err)
	}
	tt.expect(t, uploadTool, args, false, "Uploaded what was written into in.pipe to "+remote+" (0 B): created.")
	expectContent(t, remote, nil, 0o600&^umask())
	expectNothingLeft(t, tt.local)
}

// TestRealRatdUploadFromPipeOverwrite guards the options of the remote file kept with a local pipe
// (P7): an existing file replaced with overwrite, by a new file, or written into with in_place,
// keeping its permissions, how it was written told from ratd's answer.
func TestRealRatdUploadFromPipeOverwrite(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-uploadpipeover")
	remote := filepath.Join(tt.remote, "dst.bin")
	randomFile(t, remote, 10, 0o644)
	for _, tc := range []struct {
		more map[string]any
		how  string
	}{
		{map[string]any{"overwrite": true}, "replaced by a new file"},
		{map[string]any{"overwrite": true, "in_place": true}, "written in place"},
	} {
		content := bytes.Repeat([]byte(tc.how), 10_000)
		args := uploadPipeArgs(remote, tc.more)
		tt.expect(t, uploadTool, args, false, "The portal is open: ")
		ended, _ := startWriting(t, filepath.Join(tt.local, "in.pipe"), content, len(content), nil)
		if w := endedSoon(t, ended); w.err != nil {
			t.Fatal(w.err)
		}
		tt.expect(t, uploadTool, args, false, "Uploaded what was written into in.pipe to "+remote+" ("+
			sizeText(int64(len(content)))+"): "+tc.how+".")
		expectContent(t, remote, content, 0o644)
	}
	expectNothingLeft(t, tt.local)
}

// TestRealRatdUploadFromPipeRefused guards the openings refused, leaving everything as it was (P1,
// P2): the remote file existing without overwrite, refused by ratd once the pipe was made, which is
// then removed, the remote file untouched; something at the local path (a file, a pipe a rat killed
// would leave, Q9), kept, ratd never asked; the directory of the pipe missing, none created; a path
// naming a directory by its form.
func TestRealRatdUploadFromPipeRefused(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-uploadpipeno")
	remote := filepath.Join(tt.remote, "dst.bin")
	existing := randomFile(t, remote, 64<<10, 0o644)
	tt.expect(t, uploadTool, uploadPipeArgs(remote, nil), true, remote+" exists: set overwrite to replace it. The pipe "+
		"made at in.pipe is deleted: nothing is left.")
	expectMissing(t, filepath.Join(tt.local, "in.pipe"))
	expectContent(t, remote, existing, 0o644)
	file := randomFile(t, filepath.Join(tt.local, "file.bin"), 10, 0o644)
	if err := syscall.Mkfifo(filepath.Join(tt.local, "left.pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	exists := " exists: rat makes the pipe of a portal itself, at a path where nothing is, and touched nothing " +
		"there. A pipe left there by a rat that was killed is removed by hand. A pipe an opening could not remove " +
		"is left behind too, and removed by hand."
	other := filepath.Join(tt.remote, "other.bin")
	for _, tc := range []struct {
		what, local string
		more        map[string]any
		text        string
	}{
		{"a file there", "file.bin", nil, "file.bin" + exists},
		{"a pipe there", "left.pipe", nil, "left.pipe" + exists},
		{"its directory missing", "missing/in.pipe", nil, "Making the pipe missing/in.pipe failed: no such file or " +
			"directory. Its directory must exist: none is made for a pipe."},
		{"a directory by its form", "sub/", nil, `local_path "sub/" names a directory: give the name of the pipe to ` +
			"make in it."},
	} {
		args := map[string]any{"local_path": tc.local, "remote_path": other, "local_pipe": true}
		for k, v := range tc.more {
			args[k] = v
		}
		if text, isError := tt.call(t, uploadTool, args); !isError || text != tc.text {
			t.Errorf("%s: expected the refusal %q, got %v: %q", tc.what, tc.text, isError, text)
		}
	}
	expectContent(t, filepath.Join(tt.local, "file.bin"), file, 0o644)
	expectFIFO(t, filepath.Join(tt.local, "left.pipe"))
	for _, name := range []string{"missing", "in.pipe", "sub"} {
		expectMissing(t, filepath.Join(tt.local, name))
	}
	expectMissing(t, other)
}

// TestRealRatdUploadFromPipeCancelUnused guards a cancel before any command opened the pipe (P8,
// P9): the answer tells the portal closed, the remote file as it was, no command having opened the
// pipe, which is deleted, a command arriving after told there is no such file; nothing is written
// remotely, no temporary file left (P10).
func TestRealRatdUploadFromPipeCancelUnused(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-uploadpipecancel")
	remote := filepath.Join(tt.remote, "dst.bin")
	args := uploadPipeArgs(remote, nil)
	tt.expect(t, uploadTool, args, false, "The portal is open: ")
	tt.expect(t, uploadTool, uploadPipeArgs(remote, map[string]any{"cancel": true}), false, "Closed the portal from "+
		"in.pipe to "+remote+": the pipe is deleted, and "+remote+" is as it was. No command had opened it.")
	if _, err := os.OpenFile(filepath.Join(tt.local, "in.pipe"), os.O_WRONLY|syscall.O_NONBLOCK, 0); !errors.Is(err,
		fs.ErrNotExist) {
		t.Errorf("expected a command arriving after told there is no such file, got %v", err)
	}
	expectNothingLeft(t, tt.local)
	expectMissing(t, remote)
	expectNoTemporaryEventually(t, tt.remote)
}

// replacePipeAtOpening has the pump of a local pipe of tr, which ran no job yet, find, as it opens
// its end, a regular file holding content where its pipe was: someone else took the path between
// ready and the open. The pump is held before its open until the returned function is called, for
// the test to be told ready first, the job otherwise ending before its first answer.
func replacePipeAtOpening(t *testing.T, tr *transfers, content string) (open func()) {
	t.Helper()
	held := make(chan struct{})
	var once sync.Once
	open = func() { once.Do(func() { close(held) }) }
	// the pump is let open once the test was told the portal ready, which takes a call of its own
	// (transferWait, which a test may have lowered, plus exchangeBound), with stepBound beyond it: a
	// shorter bound lets the pump open its end before the file replaced it, and the test then looks
	// at a pipe nobody took. Read here, on the test's goroutine, not in the hook, which rat runs on
	// one of its own
	bound := transferWait + exchangeBound + stepBound
	tr.pumpOpening = func(path string) {
		if !released(t, bound, "the test letting the pump open its end of the pipe", held) {
			return
		}
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Error(err)
		}
	}
	// a pump still held as the test ends would never leave
	t.Cleanup(open)
	return open
}

// TestRealRatdUploadFromPipeNotThePipe guards a file put at the path of the pipe before its pump
// opened it: what the pump opens is not the pipe made, so nothing of it is uploaded, the end of that
// file never taken for the end of the stream (P3, P7): no remote file, no temporary file left, the
// file found left as it is, not rat's to delete, and the answer telling so, an error.
func TestRealRatdUploadFromPipeNotThePipe(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-uploadpipenot")
	tr := inProcess(t, tt, tt.local)
	open := replacePipeAtOpening(t, tr, "not the stream")
	remote := filepath.Join(tt.remote, "dst.bin")
	args := uploadPipeArgs(remote, nil)
	openUploadPipe(t, tr, remote, nil)
	j := onlyJob(t, tr)
	open()
	returnsSoon(t, "the upload", j.done)
	text, isError := callTold(t, tr, context.Background(), uploadTool, args)
	if !isError || !strings.HasPrefix(text, "in.pipe is no longer the pipe of the portal: something took its place "+
		"before a command opened it, left as it is. Nothing was copied: "+remote+" is as it was.") {
		t.Errorf("expected the pipe told replaced, got %v: %q", isError, text)
	}
	if found, err := os.ReadFile(filepath.Join(tt.local, "in.pipe")); err != nil || string(found) != "not the stream" {
		t.Errorf("expected the file found left as it is, got %q, %v", found, err)
	}
	expectMissing(t, remote)
	expectNoTemporaryEventually(t, tt.remote)
}

// TestRealRatdUploadFromPipeCancelWriting guards a cancel while a command wrote part of its stream
// and waits (P6, P8, P11): the answer tells the portal closed, the remote file as it was, the bytes
// read from the pipe, and the broken pipe the command gets at its next write, which it does; no
// file at the remote path, no temporary file left (P10).
func TestRealRatdUploadFromPipeCancelWriting(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-uploadpipecancelw")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "dst.bin")
	openUploadPipe(t, tr, remote, nil)
	more := make(chan struct{})
	ended, firstWritten := startWriting(t, filepath.Join(tt.local, "in.pipe"), make([]byte, 1<<20), 256<<10, more)
	letMore := releasing(t, more)
	returnsSoon(t, "the first bytes of the command", firstWritten)
	j := onlyJob(t, tr)
	waitUntil(t, "the first bytes read from the pipe", func() bool { return j.moved.Load() == 256<<10 })
	text, isError := callTold(t, tr, context.Background(), uploadTool, uploadPipeArgs(remote, map[string]any{"cancel": true}))
	letMore()
	if want := "Closed the portal from in.pipe to " + remote + ": the pipe is deleted, and " + remote + " is as it " +
		"was. The command writing into it gets a broken pipe at its next write, after 256 KiB read from it."; isError ||
		!strings.HasPrefix(text, want) {
		t.Errorf("expected the portal told closed, got %v: %q, expected %q", isError, text, want)
	}
	expectBrokenPipe(t, ended)
	expectNothingLeft(t, tt.local)
	expectMissing(t, remote)
	expectNoTemporaryEventually(t, tt.remote)
}

// TestRealRatdUploadFromPipeRemovedByOther guards a pipe removed by someone else before any command
// (Q16): the cancel answers at once all the same, telling it, the job never waiting for a command
// that can not come.
func TestRealRatdUploadFromPipeRemovedByOther(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-uploadpiperm")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "dst.bin")
	openUploadPipe(t, tr, remote, nil)
	// for the pump to be in the open of its end, which a removal before it would fail instead
	time.Sleep(100 * time.Millisecond)
	if err := os.Remove(filepath.Join(tt.local, "in.pipe")); err != nil {
		t.Fatal(err)
	}
	answered := make(chan struct{})
	var text string
	go func() {
		text, _ = callTold(t, tr, context.Background(), uploadTool, uploadPipeArgs(remote, map[string]any{"cancel": true}))
		close(answered)
	}()
	returnsSoon(t, "the cancel", answered)
	if !strings.HasPrefix(text, "Closed the portal from in.pipe to "+remote+": the pipe is deleted, and "+remote+" is "+
		"as it was. The pipe had been removed by something else before a command opened it: no command can open it "+
		"any more.") {
		t.Errorf("expected the portal told closed, the pipe removed by something else, got %q", text)
	}
}

// TestRealRatdUploadFromPipeRatStops guards rat stopping (P10, P12, Q5) with a portal a command wrote
// part of its stream into and waits at: the stop returns at once, never waiting on the command, the
// pipe deleted, and the command gets a broken pipe at its next write.
func TestRealRatdUploadFromPipeRatStops(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-uploadpipestops")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "dst.bin")
	openUploadPipe(t, tr, remote, nil)
	more := make(chan struct{})
	pipe := filepath.Join(tt.local, "in.pipe")
	ended, firstWritten := startWriting(t, pipe, make([]byte, 1<<20), 64<<10, more)
	letMore := releasing(t, more)
	returnsSoon(t, "the first bytes of the command", firstWritten)
	j := onlyJob(t, tr)
	waitUntil(t, "the first bytes read from the pipe", func() bool { return j.moved.Load() == 64<<10 })
	stopped := make(chan struct{})
	go func() { tr.close(); close(stopped) }()
	returnsSoon(t, "rat stopping", stopped)
	expectMissing(t, pipe)
	letMore()
	expectBrokenPipe(t, ended)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdUploadFromPipeRatdStops guards ratd stopping with a portal ready that no command
// opened (Cut, nothing held, P9): rat is told at once, with nobody writing into the pipe, the call
// telling the cut, the pipe deleted, nothing left at the remote path nor beside it.
func TestRealRatdUploadFromPipeRatdStops(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-uploadpiperatdstops")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "dst.bin")
	openUploadPipe(t, tr, remote, nil)
	tt.stopRatd()
	expectCutUnused(t, tr, remote)
	expectNothingLeft(t, tt.local)
	expectMissing(t, remote)
	expectNoTemporaryEventually(t, tt.remote)
}

// uploadPipeFake starts a fake ratd whose uploads are served by upload, and returns in-process
// transfers of alice for it.
func uploadPipeFake(t *testing.T, upload http.HandlerFunc) *transfers {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+connect.UploadPath, upload)
	return eofFake(t, mux, func() {})
}

// createdAnswer answers an upload written, a file created, as ratd answers it.
func createdAnswer(w http.ResponseWriter) {
	w.Header().Set(connect.HeaderVersion, "test")
	w.Header().Set(connect.HeaderMode, "0600")
	w.WriteHeader(http.StatusCreated)
}

// noSpace answers an upload failing, as ratd failing to write it.
func noSpace(w http.ResponseWriter) {
	w.Header().Set(connect.HeaderVersion, "test")
	http.Error(w, "Writing /remote/dst.bin failed: no space left on device.", http.StatusInsufficientStorage)
}

// TestUploadFromPipeGoAhead guards the opening (P2, How a portal waits): until ratd gave its
// go-ahead, the portal is not told ready, and no end of the pipe is opened, a command opening it for
// writing without blocking finding no reader; a cancel then closes it, the pipe deleted, no command
// having opened it; and the go-ahead given, the same paths again are told ready.
func TestUploadFromPipeGoAhead(t *testing.T) {
	shortWait(t, 300*time.Millisecond)
	asked, release := make(chan struct{}, 2), make(chan struct{})
	tr := uploadPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		asked <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		// reading the body sends the go-ahead
		if _, err := io.Copy(io.Discard, r.Body); err == nil {
			createdAnswer(w)
		}
	})
	args := uploadPipeArgs("/remote/dst.bin", nil)
	dropped(t, tr, uploadTool, args)
	returnsSoon(t, "the request of the opening", asked)
	text, _ := callTold(t, tr, context.Background(), uploadTool, args)
	if !strings.HasPrefix(text, "Still opening the portal from in.pipe to /remote/dst.bin.") {
		t.Errorf("expected the portal not told ready before the go-ahead, got %q", text)
	}
	pipe := filepath.Join(tr.dir, "in.pipe")
	expectFIFO(t, pipe)
	if fd, err := unix.Open(pipe, unix.O_WRONLY|unix.O_NONBLOCK, 0); !errors.Is(err, unix.ENXIO) {
		if err == nil {
			_ = unix.Close(fd)
		}
		t.Errorf("expected no end of the pipe opened before the go-ahead, a writer finding no reader, got %v", err)
	}
	answered := make(chan struct{})
	var isError bool
	go func() {
		text, isError = callTold(t, tr, context.Background(), uploadTool, uploadPipeArgs("/remote/dst.bin",
			map[string]any{"cancel": true}))
		close(answered)
	}()
	returnsSoon(t, "the cancel", answered)
	if isError || text != "Closed the portal from in.pipe to /remote/dst.bin before ratd answered its opening: the "+
		"pipe is deleted. No command had opened it." {
		t.Errorf("expected the opening closed, got %v: %q", isError, text)
	}
	expectNothingLeft(t, tr.dir)
	close(release)
	openUploadPipe(t, tr, "/remote/dst.bin", nil)
}

// TestUploadFromPipeHoldsItsLocalPath guards a second portal asking for the pipe of one already
// open, to another remote path: refused, told which portal holds that pipe and between which
// paths, so that the agent knows which call to cancel. The two are two jobs, their remote paths
// differing (see key), so nothing but the pipe tells rat they meet: the local path is where rat
// makes one pipe, and the first portal keeps it, ratd never asked for the second.
func TestUploadFromPipeHoldsItsLocalPath(t *testing.T) {
	hang := make(chan struct{})
	// as in TestUploadFromPipeCutBeforeCommand: released once the test opened the portal, which
	// takes a call of its own, the refusal that follows taking none of its own time
	bound := transferWait + exchangeBound + stepBound
	var asked atomic.Int64
	tr := uploadPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusContinue)
		if !released(t, bound, "the test releasing the upload gone ahead, its portal open", hang) {
			return
		}
	})
	// before the fake stops, which waits for its handler
	release := sync.OnceFunc(func() { close(hang) })
	t.Cleanup(release)
	openUploadPipe(t, tr, "/remote/dst.bin", nil)
	text, isError := callTold(t, tr, context.Background(), uploadTool, uploadPipeArgs("/remote/other.bin", nil))
	if want := "in.pipe is already the pipe of the portal from in.pipe to /remote/dst.bin: close that portal with " +
		"cancel, or give another local_path."; !isError || text != want {
		t.Errorf("expected the pipe told held by the portal holding it, got %v: %q, expected %q", isError, text, want)
	}
	// the pipe of the first portal, untouched, and nothing asked of ratd for the second
	expectFIFO(t, filepath.Join(tr.dir, "in.pipe"))
	if got := asked.Load(); got != 1 {
		t.Errorf("expected the refused portal to ask ratd nothing, got %d requests", got)
	}
}

// expectCut checks the upload from the local pipe of tr told cut (Cut, nothing held): an error
// starting with prefix, then the pipe deleted and the broken pipe of the command; the pipe gone;
// the same call again opening a new portal.
func expectCut(t *testing.T, tr *transfers, prefix string) {
	t.Helper()
	text, isError := callTold(t, tr, context.Background(), uploadTool, uploadPipeArgs("/remote/dst.bin", nil))
	if !isError || !strings.HasPrefix(text, prefix) || !strings.Contains(text, " The pipe is deleted. The command "+
		"writing into it gets a broken pipe at its next write, after ") {
		t.Errorf("expected the cut told, got %v: %q, expected it to start with %q", isError, text, prefix)
	}
	expectMissing(t, filepath.Join(tr.dir, "in.pipe"))
	openUploadPipe(t, tr, "/remote/dst.bin", nil)
}

// TestUploadFromPipeCut guards the link cut while a command writes (Cut, nothing held, P6, P9): an
// error telling the cut and the remote file as it was, the pipe deleted, the command getting a
// broken pipe, and the same call again opening a new portal.
func TestUploadFromPipeCut(t *testing.T) {
	tr := uploadPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		if path, _ := connect.DecodePath(r.Header.Get(connect.HeaderPath)); r.Header.Get(connect.HeaderMode) != "0600" ||
			path != "/remote/dst.bin" {
			t.Errorf("expected the bits of the pipe sent for /remote/dst.bin, got %v", r.Header)
		}
		_, _ = io.ReadFull(r.Body, make([]byte, 64<<10))
		hangUp(w)
	})
	openUploadPipe(t, tr, "/remote/dst.bin", nil)
	ended, _ := startWriting(t, filepath.Join(tr.dir, "in.pipe"), make([]byte, 64<<20), 64<<20, nil)
	expectBrokenPipe(t, ended)
	expectCut(t, tr, "The copy of in.pipe to /remote/dst.bin was cut: ")
}

// TestUploadFromPipeRefusedMidway guards ratd refusing an upload midway (a disk full): its sentence
// told, the remote file as it was, the pipe deleted, the command getting a broken pipe.
func TestUploadFromPipeRefusedMidway(t *testing.T) {
	tr := uploadPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadFull(r.Body, make([]byte, 64<<10))
		noSpace(w)
	})
	openUploadPipe(t, tr, "/remote/dst.bin", nil)
	ended, _ := startWriting(t, filepath.Join(tr.dir, "in.pipe"), make([]byte, 64<<20), 64<<20, nil)
	expectBrokenPipe(t, ended)
	expectCut(t, tr, "Writing /remote/dst.bin failed: no space left on device. /remote/dst.bin is as it was.")
}

// expectCutUnused checks the upload from the local pipe of tr to remote told cut with no command
// (Cut, nothing held): an error telling the cut, the remote file as it was, the pipe deleted, no
// command having opened it; the pipe gone, a command arriving finding no such file (P9).
func expectCutUnused(t *testing.T, tr *transfers, remote string) {
	t.Helper()
	text, isError := callTold(t, tr, context.Background(), uploadTool, uploadPipeArgs(remote, nil))
	if !isError || !strings.HasPrefix(text, "The copy of in.pipe to "+remote+" was cut: ") || !strings.Contains(text,
		". "+remote+" is as it was. The pipe is deleted. No command had opened it.") {
		t.Errorf("expected the cut told, no command having opened the pipe, got %v: %q", isError, text)
	}
	expectMissing(t, filepath.Join(tr.dir, "in.pipe"))
}

// TestUploadFromPipeCutBeforeCommand guards the link cut once ratd went ahead, before any command
// (Cut, nothing held, P9): rat sees it with nobody writing into the pipe, the read of the body of
// its upload waiting for a command (see watchedConn in package connect), and tells the cut, the pipe
// deleted: a command arriving finds no such file, rather than a pipe taking its first bytes for
// nothing.
func TestUploadFromPipeCutBeforeCommand(t *testing.T) {
	hang := make(chan struct{})
	// released once the test opened the portal, which takes a call of its own (transferWait plus
	// exchangeBound), with stepBound beyond it. Read here, on the test's goroutine, not in the
	// handler, which runs while the test goes on
	bound := transferWait + exchangeBound + stepBound
	tr := uploadPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusContinue)
		if !released(t, bound, "the test releasing the upload gone ahead, to cut it", hang) {
			return
		}
		hangUp(w)
	})
	// before the fake stops, which waits for its handler
	release := sync.OnceFunc(func() { close(hang) })
	t.Cleanup(release)
	openUploadPipe(t, tr, "/remote/dst.bin", nil)
	release()
	expectCutUnused(t, tr, "/remote/dst.bin")
	expectNothingLeft(t, tr.dir)
}

// TestUploadFromPipeStalled guards a cancel while the link stalls (ratd reading nothing more), the
// command having filled the pipe and blocked in a write: the cancel answers at once (P12), the
// portal closed, and the blocked write gets a broken pipe (P6).
func TestUploadFromPipeStalled(t *testing.T) {
	// the context of a request whose body is left unread does not end with its connection: the
	// handler is released as the test ends, before the fake stops, which waits for it
	release := make(chan struct{})
	tr := uploadPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadFull(r.Body, make([]byte, 64<<10))
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) })
	openUploadPipe(t, tr, "/remote/dst.bin", nil)
	ended, _ := startWriting(t, filepath.Join(tr.dir, "in.pipe"), make([]byte, 256<<20), 256<<20, nil)
	j := onlyJob(t, tr)
	// stalled: nothing more read from the pipe for a while
	var last int64 = -1
	waitUntil(t, "the link stalled", func() bool {
		moved := j.moved.Load()
		stalled := moved > 0 && moved == last
		last = moved
		time.Sleep(200 * time.Millisecond)
		return stalled
	})
	answered := make(chan struct{})
	var text string
	var isError bool
	go func() {
		text, isError = callTold(t, tr, context.Background(), uploadTool, uploadPipeArgs("/remote/dst.bin",
			map[string]any{"cancel": true}))
		close(answered)
	}()
	returnsSoon(t, "the cancel", answered)
	if isError || !strings.HasPrefix(text, "Closed the portal from in.pipe to /remote/dst.bin: the pipe is deleted, "+
		"and /remote/dst.bin is as it was. The command writing into it gets a broken pipe at its next write, after ") {
		t.Errorf("expected the portal told closed, got %v: %q", isError, text)
	}
	expectBrokenPipe(t, ended)
	expectNothingLeft(t, tr.dir)
}

// TestUploadFromPipeWholeThenFailed guards the stream ended whole, the command having closed its
// end, then the upload failing: its answer lost, or ratd refusing it at the end. Each is told as for
// a file upload, with the command having closed its end after all its bytes were taken, seeing
// nothing of the failure (P11); the pipe deleted.
func TestUploadFromPipeWholeThenFailed(t *testing.T) {
	for _, tc := range []struct {
		what   string
		answer func(http.ResponseWriter)
		text   string
	}{
		{"its answer lost", hangUp, "The answer of ratd to the copy of in.pipe to /remote/dst.bin was lost once all of " +
			"it was sent ("},
		{"refused at the end", noSpace, "Writing /remote/dst.bin failed: no space left on device. /remote/dst.bin is " +
			"as it was. The command writing into it had closed its end after 100 KiB, all of it taken: it saw nothing " +
			"of the failure."},
	} {
		t.Run(tc.what, func(t *testing.T) {
			tr := uploadPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error(err)
				}
				tc.answer(w)
			})
			openUploadPipe(t, tr, "/remote/dst.bin", nil)
			ended, _ := startWriting(t, filepath.Join(tr.dir, "in.pipe"), make([]byte, 100<<10), 100<<10, nil)
			if w := endedSoon(t, ended); w.err != nil {
				t.Fatal(w.err)
			}
			text, isError := callTold(t, tr, context.Background(), uploadTool, uploadPipeArgs("/remote/dst.bin", nil))
			if !isError || !strings.HasPrefix(text, tc.text) || !strings.Contains(text, " The command writing into it had "+
				"closed its end after 100 KiB, all of it taken: it saw nothing of the failure.") {
				t.Errorf("expected the failure told, the command having closed its end, got %v: %q", isError, text)
			}
			expectNothingLeft(t, tr.dir)
		})
	}
}

// TestUploadFromPipeCancelTooLate guards a cancel coming once the stream ended whole, ratd slow to
// answer: too late, as for a file upload, the answer of ratd awaited and told, the file written.
func TestUploadFromPipeCancelTooLate(t *testing.T) {
	received, answer := make(chan struct{}), make(chan struct{})
	tr := uploadPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
		}
		close(received)
		select {
		case <-answer:
		case <-r.Context().Done():
			return
		}
		createdAnswer(w)
	})
	openUploadPipe(t, tr, "/remote/dst.bin", nil)
	ended, _ := startWriting(t, filepath.Join(tr.dir, "in.pipe"), []byte("0123456789"), 10, nil)
	if w := endedSoon(t, ended); w.err != nil {
		t.Fatal(w.err)
	}
	returnsSoon(t, "the stream received", received)
	j := onlyJob(t, tr)
	answered := make(chan struct{})
	var text string
	var isError bool
	go func() {
		text, isError = callTold(t, tr, context.Background(), uploadTool, uploadPipeArgs("/remote/dst.bin",
			map[string]any{"cancel": true}))
		close(answered)
	}()
	waitUntil(t, "the cancel asked", j.cancelWasAsked)
	close(answer)
	returnsSoon(t, "the cancel", answered)
	if isError || !strings.HasPrefix(text, "Too late to cancel: Uploaded what was written into in.pipe to "+
		"/remote/dst.bin (10 B): created.") {
		t.Errorf("expected the cancel too late, the file written, got %v: %q", isError, text)
	}
	expectNothingLeft(t, tr.dir)
}

// otherReaders runs n commands reading the pipe at path (cat), each waiting in a read, and returns
// the function stopping them. They are killed rather than waited for: on macOS, the last writer of a
// pipe closing wakes only some of several commands waiting in a read of it (measured: 2 of 4, all of
// them on Linux), so the end of their input may never come.
func otherReaders(t *testing.T, path string, n int) (stop func()) {
	t.Helper()
	cats := make([]*exec.Cmd, 0, n)
	stop = func() {
		for _, cat := range cats {
			_ = cat.Process.Kill()
			_ = cat.Wait()
		}
	}
	for range n {
		cat := exec.Command("cat", path)
		if err := cat.Start(); err != nil {
			stop()
			t.Fatal(err)
		}
		cats = append(cats, cat)
	}
	// nothing tells a command waits in its read
	time.Sleep(300 * time.Millisecond)
	return stop
}

// TestUploadFromPipeCancelOtherReaders guards a cancel of an upload from a pipe other commands read
// too (Q7), the command writing into it waiting: the byte rat writes to take its pump out of its
// read may go to one of them, and is written until the pump left, so the cancel answers all the same
// (P8, P12), rather than waiting for the command to write again.
func TestUploadFromPipeCancelOtherReaders(t *testing.T) {
	tr := uploadPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusContinue)
		_, _ = io.Copy(io.Discard, r.Body)
	})
	local := filepath.Join(tr.dir, "in.pipe")
	// without the repeat, a round goes wrong often on Linux, now and then on macOS: the mechanism
	// itself is guarded in the package (TestReleaseWritesUntilThePumpLeft in internal/pipe)
	for round := range 8 {
		openUploadPipe(t, tr, "/remote/dst.bin", nil)
		more := make(chan struct{})
		ended, firstWritten := startWriting(t, local, make([]byte, 64<<10), 16<<10, more)
		letMore := releasing(t, more)
		returnsSoon(t, "the first bytes of the command", firstWritten)
		j := onlyJob(t, tr)
		waitUntil(t, "the first bytes read from the pipe", func() bool { return j.moved.Load() == 16<<10 })
		stop := otherReaders(t, local, 4)
		text, isError := soonTold(t, tr, uploadPipeArgs("/remote/dst.bin", map[string]any{"cancel": true}))
		if want := "Closed the portal from in.pipe to /remote/dst.bin: the pipe is deleted, and /remote/dst.bin is " +
			"as it was. The command writing into it gets a broken pipe at its next write, after 16 KiB read from " +
			"it."; isError || text != want {
			t.Errorf("round %d: expected the portal told closed, got %v: %q", round, isError, text)
		}
		// the other commands gone, the command writing gets the broken pipe told
		stop()
		letMore()
		expectBrokenPipe(t, ended)
		expectNothingLeft(t, tr.dir)
	}
}
