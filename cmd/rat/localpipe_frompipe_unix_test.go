//go:build unix

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hekmon/rat/connect"
)

// The tests of download_file from a remote pipe into a local pipe (remote_pipe and local_pipe): a
// pipe into a pipe, the other way. Against ratd itself for what it does by itself, against a fake
// ratd for what a test must provoke (a cut, a trailer read before the answer to a close, an opening
// not answered), as ratd_unix_test.go tells. The command at each pipe is the test: a writer of the
// remote pipe (see startWriting), a reader of the local one (see readPipe, or openCommand to tell
// whether its input ended).

// pipeFromPipeArgs are the arguments of a portal from the remote pipe remote into the local pipe
// out.pipe, with more.
func pipeFromPipeArgs(remote string, more map[string]any) map[string]any {
	args := map[string]any{"remote_path": remote, "local_path": "out.pipe", "remote_pipe": true, "local_pipe": true}
	for k, v := range more {
		args[k] = v
	}
	return args
}

// soonDownload calls download_file through tr with args, and fails the test unless it answers
// within a bound: an answer that must not wait for a command.
func soonDownload(t *testing.T, tr *transfers, args map[string]any) (string, bool) {
	t.Helper()
	answered := make(chan struct{})
	var text string
	var isError bool
	go func() {
		defer close(answered)
		text, isError = callTold(t, tr, context.Background(), downloadTool, args)
	}()
	returnsSoon(t, "the call", answered)
	return text, isError
}

// openPipeFromPipe calls tr for a portal from remote into out.pipe, and fails the test unless it is
// told ready.
func openPipeFromPipe(t *testing.T, tr *transfers, remote string) {
	t.Helper()
	if text, _ := soonDownload(t, tr, pipeFromPipeArgs(remote, nil)); !strings.HasPrefix(text, "The portal is open: ") {
		t.Fatalf("expected the portal ready, got %q", text)
	}
}

// pipeFromPipeContent returns n bytes of a pattern, for a stream told apart from its shifts.
func pipeFromPipeContent(n int) []byte {
	content := make([]byte, n)
	for i := range content {
		content[i] = byte(i * 11)
	}
	return content
}

// TestRealRatdPipeFromPipe guards a pipe into a pipe from ratd's side against ratd: the first call
// answers ready before any command, both pipes existing as pipes, the local one named by its full
// path, nothing flowed (P2, Q14); several MiB written into the remote pipe in pieces reach the
// command reading the local one whole and in order, then the end of its input (P3, P4); the call
// tells it delivered and the local pipe deleted, saying nothing of ratd's pipe, which rat never
// sees the removal of; and nothing is left in either directory (P10), the disk being what says the
// remote pipe went.
func TestRealRatdPipeFromPipe(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipefrompipe")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "in.pipe")
	local := filepath.Join(tt.local, "out.pipe")
	args := pipeFromPipeArgs(remote, nil)
	text, isError := soonDownload(t, tr, args)
	if want := "The portal is open: " + remote + " is a pipe on the machine of the terminals, and " + local + " a pipe " +
		"on your machine; what a command writes into " + remote + " is what a command reads from " + local + ", and " +
		"nothing has flowed yet. Start the command reading " + local + " in the background of your shell, which " +
		"otherwise waits on it (for example: tar -x < " + local + " &), and the command writing into " + remote + " in a " +
		"terminal (for example: tar -c dir > " + remote + "), then call download_file again with the same paths to " +
		"follow it, or with cancel to close it."; isError || text != want {
		t.Fatalf("expected the portal ready, got %v: %q, expected %q", isError, text, want)
	}
	expectFIFO(t, local)
	expectFIFO(t, remote)
	if j := onlyJob(t, tr); j.moved.Load() != 0 {
		t.Errorf("expected nothing flowed once ready, got %d bytes", j.moved.Load())
	}
	content := pipeFromPipeContent(6 << 20)
	read, _ := readPipe(t, local, 0, nil)
	more := make(chan struct{})
	ended, firstWritten := startWriting(t, remote, content, 1<<20, more)
	letMore := releasing(t, more)
	returnsSoon(t, "the first bytes of the command", firstWritten)
	letMore()
	if w := endedSoon(t, ended); w.err != nil || w.n != len(content) {
		t.Fatalf("expected the command to write all of it, got %d bytes, %v", w.n, w.err)
	}
	text, isError = callTold(t, tr, context.Background(), downloadTool, args)
	// not the end of the text: the job may have ended before the call, which then tells how long ago
	if want := "Delivered what was written into " + remote + " into out.pipe (6 MiB): all of it was written into the " +
		"local pipe, and the command reading it saw the end of its input; the local pipe is deleted. The command " +
		"writing closed its end, its exit status telling whether that was all; the exit status of the command " +
		"reading tells what it made of it."; isError || !strings.HasPrefix(text, want) {
		t.Errorf("expected the portal told done, got %v: %q, expected %q", isError, text, want)
	}
	if data := received(t, read); !bytes.Equal(data, content) {
		t.Errorf("expected the stream whole and in order, got %d bytes", len(data))
	}
	expectNoPipe(t, remote)
	expectNothingLeft(t, tt.remote)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeFromPipeEmpty guards an empty stream, the command writing opening the remote pipe
// and closing it at once: done with 0 B, the command reading the local pipe seeing the end of its
// input (P4).
func TestRealRatdPipeFromPipeEmpty(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipefrompipeempty")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "in.pipe")
	openPipeFromPipe(t, tr, remote)
	ended, _ := startWriting(t, remote, nil, 0, nil)
	if w := endedSoon(t, ended); w.err != nil {
		t.Fatal(w.err)
	}
	read, _ := readPipe(t, filepath.Join(tt.local, "out.pipe"), 0, nil)
	if data := received(t, read); len(data) != 0 {
		t.Errorf("expected the end of the input at once, got %d bytes", len(data))
	}
	if text, isError := callTold(t, tr, context.Background(), downloadTool, pipeFromPipeArgs(remote, nil)); isError ||
		!strings.HasPrefix(text, "Delivered what was written into "+remote+" into out.pipe (0 B): ") {
		t.Errorf("expected the empty stream told done, got %v: %q", isError, text)
	}
	expectNoPipe(t, remote)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeFromPipeRefused guards the openings refused, each leaving nothing on either side
// (P1, P2): something at the remote path, refused by ratd, the local pipe made then deleted, nothing
// left; something at the local path, ratd never asked, nothing made at the remote path; overwrite,
// an option of a file; the directory of the local pipe missing, none made, ratd never asked.
func TestRealRatdPipeFromPipeRefused(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipefrompipeno")
	tr := inProcess(t, tt, tt.local)
	local := filepath.Join(tt.local, "out.pipe")
	file := filepath.Join(tt.remote, "file")
	existing := randomFile(t, file, 10, 0o644)
	text, isError := soonDownload(t, tr, pipeFromPipeArgs(file, nil))
	if !isError || !strings.HasPrefix(text, file+" exists: a portal makes its pipe itself, at a path where nothing is.") ||
		!strings.HasSuffix(text, " The pipe made at out.pipe is deleted: nothing is left.") {
		t.Errorf("something at the remote path: expected ratd's refusal, nothing left, got %v: %q", isError, text)
	}
	expectContent(t, file, existing, 0o644)
	expectMissing(t, local)
	remote := filepath.Join(tt.remote, "in.pipe")
	kept := randomFile(t, filepath.Join(tt.local, "file.bin"), 10, 0o644)
	for _, tc := range []struct {
		what string
		args map[string]any
		text string
	}{
		{"a file at the local path", map[string]any{"remote_path": remote, "local_path": "file.bin", "remote_pipe": true,
			"local_pipe": true}, "file.bin exists: rat makes the pipe of a portal itself, at a path where nothing is, " +
			"and touched nothing there. A pipe left there by a rat that was killed is removed by hand. A pipe an " +
			"opening could not remove is left behind too, and removed by hand."},
		{"overwrite", pipeFromPipeArgs(remote, map[string]any{"overwrite": true}), "overwrite means nothing with " +
			"local_pipe: rat makes the pipe at local_path, where nothing may exist. Call download_file again without it."},
		{"its directory missing", map[string]any{"remote_path": remote, "local_path": "missing/out.pipe",
			"remote_pipe": true, "local_pipe": true}, "Making the pipe missing/out.pipe failed: no such file or " +
			"directory. Its directory must exist: none is made for a pipe."},
	} {
		if text, isError := soonDownload(t, tr, tc.args); !isError || text != tc.text {
			t.Errorf("%s: expected the refusal %q, got %v: %q", tc.what, tc.text, isError, text)
		}
		expectMissing(t, remote)
	}
	expectContent(t, filepath.Join(tt.local, "file.bin"), kept, 0o644)
	expectMissing(t, local)
	expectMissing(t, filepath.Join(tt.local, "missing"))
}

// TestRealRatdPipeFromPipeCancelUnused guards a cancel with no command at either pipe (P8, P9, P11):
// closed, both pipes deleted, and told so for both, no command having opened either.
func TestRealRatdPipeFromPipeCancelUnused(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipefrompipecancel")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "in.pipe")
	openPipeFromPipe(t, tr, remote)
	text, isError := soonDownload(t, tr, pipeFromPipeArgs(remote, map[string]any{"cancel": true}))
	if want := "Closed the portal from " + remote + " to out.pipe. Closed the portal at " + remote + ": the pipe is " +
		"deleted. No command had opened it. The local pipe out.pipe is deleted. No command had opened it."; isError ||
		text != want {
		t.Errorf("expected the portal told closed on both sides, got %v: %q, expected %q", isError, text, want)
	}
	expectNoPipe(t, remote)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeFromPipeCancelFlowing guards a cancel while a command writes into the remote pipe
// and one reads the local pipe, both waiting, all that was written read (P6, P8, P11, Q2): the
// command reading sees the end of its input after those bytes, told not the whole stream; the command
// writing gets a broken pipe at its next write, told in ratd's words; both pipes deleted.
func TestRealRatdPipeFromPipeCancelFlowing(t *testing.T) {
	const k = 64 << 10
	tt := startRatdTransfers(t, "test-rat-pipefrompipecancelf")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "in.pipe")
	openPipeFromPipe(t, tr, remote)
	content := pipeFromPipeContent(1 << 20)
	more := make(chan struct{})
	ended, firstWritten := startWriting(t, remote, content, k, more)
	letMore := releasing(t, more)
	c := openCommand(t, filepath.Join(tt.local, "out.pipe"))
	returnsSoon(t, "the first bytes of the command writing", firstWritten)
	if data := c.readN(t, k); !bytes.Equal(data, content[:k]) {
		t.Fatal("expected the beginning of the stream")
	}
	if state := c.state(); state != "waiting" {
		t.Fatalf("expected the command reading waiting for more, got %s", state)
	}
	text, isError := soonDownload(t, tr, pipeFromPipeArgs(remote, map[string]any{"cancel": true}))
	if want := "Closed the portal from " + remote + " to out.pipe. Closed the portal at " + remote + " after 64 KiB: the " +
		"pipe is deleted, and the command writing into it gets a broken pipe at its next write. The local pipe out.pipe " +
		"is deleted. A command still reading it saw the end of its input after 64 KiB, before the end of the stream " +
		"came: stop it if it still runs, and do not trust what it made of them."; isError || text != want {
		t.Errorf("expected the close told for both commands, got %v: %q, expected %q", isError, text, want)
	}
	waitUntil(t, "the end of the input of the command reading", func() bool { return c.state() == "end" })
	letMore()
	expectBrokenPipe(t, ended)
	expectNoPipe(t, remote)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeFromPipeReaderLeaves guards the command reading the local pipe leaving before the
// end (Stopped, P6, P11): told, the local pipe deleted, and rat cutting the link, ratd deleting its
// pipe as it sees the cut, the command writing getting a broken pipe.
func TestRealRatdPipeFromPipeReaderLeaves(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipefrompipeleaves")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "in.pipe")
	openPipeFromPipe(t, tr, remote)
	ended, _ := startWriting(t, remote, make([]byte, 64<<20), 64<<20, nil)
	// in a goroutine: the open of the local pipe waits for the pump of the portal to open its end,
	// the read for the bytes it writes, and neither takes a bound of its own. The reader is handed
	// back: the command leaves as the test closes it, once each step reported its own error
	local := filepath.Join(tt.local, "out.pipe")
	var r *os.File
	var err, readErr error
	left := make(chan struct{})
	go func() {
		defer close(left)
		if r, err = os.Open(local); err != nil {
			return
		}
		_, readErr = io.ReadFull(r, make([]byte, 64<<10))
	}()
	returnsSoon(t, "a command reading the first bytes of the local pipe "+local+" and leaving", left)
	if err != nil {
		t.Fatal(err)
	}
	if readErr != nil {
		t.Fatal(readErr)
	}
	_ = r.Close()
	expectBrokenPipe(t, ended)
	text, isError := soonDownload(t, tr, pipeFromPipeArgs(remote, nil))
	if !isError || !strings.HasPrefix(text, "The command reading out.pipe left before the end of the stream, after ") ||
		!strings.Contains(text, " were written into the local pipe: read why in its shell. The local pipe is deleted. "+
			"The link to ratd is cut: ratd alone sees what the cut leaves of the pipe "+remote+", a command still "+
			"writing into it getting a broken pipe, and a removal the system refuses leaves the pipe at its name, "+
			"which ratd's log tells, rat never seeing it.") {
		t.Errorf("expected the command reading told leaving, and the cut, got %v: %q", isError, text)
	}
	expectNoPipe(t, remote)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeFromPipeWrittenBeforeReader guards Q22 with a stream whole: the command writing
// wrote all of it and closed its end before any command opened the local pipe, ratd deleting its
// pipe at once (P9); the portal is still told open, nothing come through; a command reading then
// gets all of it with its end, and the portal is told done.
func TestRealRatdPipeFromPipeWrittenBeforeReader(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipefrompipesent")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "in.pipe")
	openPipeFromPipe(t, tr, remote)
	content := bytes.Repeat([]byte("stream"), 10<<10)
	ended, _ := startWriting(t, remote, content, len(content), nil)
	if w := endedSoon(t, ended); w.err != nil {
		t.Fatal(w.err)
	}
	expectNoPipe(t, remote)
	local := filepath.Join(tt.local, "out.pipe")
	expectFIFO(t, local)
	shortWait(t, time.Second)
	if text, isError := callTold(t, tr, context.Background(), downloadTool, pipeFromPipeArgs(remote, nil)); isError ||
		text != "The portal from "+remote+" to out.pipe is open, and nothing came through yet. Call download_file again "+
			"with the same paths to keep following it, or with cancel to close it." {
		t.Errorf("expected the portal still open, nothing come through, got %v: %q", isError, text)
	}
	read, _ := readPipe(t, local, 0, nil)
	if data := received(t, read); !bytes.Equal(data, content) {
		t.Errorf("expected the stream whole with its end, got %d bytes", len(data))
	}
	shortWait(t, 20*time.Second)
	if text, isError := callTold(t, tr, context.Background(), downloadTool, pipeFromPipeArgs(remote, nil)); isError ||
		!strings.HasPrefix(text, "Delivered what was written into "+remote+" into out.pipe (60 KiB): ") {
		t.Errorf("expected the portal told done, got %v: %q", isError, text)
	}
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeFromPipeClosedByOther guards a close asked by another client of the session
// (Q21, P5): ratd's trailer tells it, and rat tells the portal broken in ratd's words, the command
// reading still waiting, the local name gone (P9), the command writing getting a broken pipe; the
// same paths tell it broken again; rat's own cancel then closes its side, the command reading seeing
// the end of its input, ratd answering that nothing is open there.
func TestRealRatdPipeFromPipeClosedByOther(t *testing.T) {
	const k = 64 << 10
	tt := startRatdTransfers(t, "test-rat-pipefrompipeother")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "in.pipe")
	args := pipeFromPipeArgs(remote, nil)
	openPipeFromPipe(t, tr, remote)
	more := make(chan struct{})
	ended, _ := startWriting(t, remote, pipeFromPipeContent(1<<20), k, more)
	letMore := releasing(t, more)
	local := filepath.Join(tt.local, "out.pipe")
	c := openCommand(t, local)
	c.readN(t, k)
	// in a goroutine: the close waits for ratd's answer, which comes once the portal is packed up and
	// its pipe deleted, and its context bounds it nowhere; the client is made on the test's goroutine,
	// aliceClient failing the test with t.Fatal
	client := aliceClient(t, tt)
	var text string
	var closed bool
	var err error
	asked := make(chan struct{})
	go func() {
		defer close(asked)
		text, closed, err = connect.ClosePortal(context.Background(), client, tt.addr, connect.DownloadPath, remote)
	}()
	returnsSoon(t, "the other client closing the portal at "+remote, asked)
	if err != nil || !closed || text != "Closed the portal at "+remote+" after 64 KiB: the pipe is deleted, and the "+
		"command writing into it gets a broken pipe at its next write." {
		t.Fatalf("expected the other client to close the portal, got %v, %v: %q", closed, err, text)
	}
	letMore()
	expectBrokenPipe(t, ended)
	waitUntil(t, "the portal broken", func() bool { return isBroken(onlyJob(t, tr)) })
	cause := "The portal at " + remote + " was closed, as asked: its pipe is deleted."
	broken := "The portal from " + remote + " to out.pipe is broken after 64 KiB were written into the local pipe. " +
		cause + " The local pipe out.pipe is deleted, but a command reading it still waits, having seen no end of its " +
		"input: stop it in its shell, then call download_file again with cancel to close the portal."
	for range 2 {
		if text, isError := soonDownload(t, tr, args); !isError || text != broken {
			t.Errorf("expected the portal told broken, got %v: %q, expected %q", isError, text, broken)
		}
	}
	expectMissing(t, local)
	if state := c.state(); state != "waiting" {
		t.Errorf("expected the command reading to wait, having seen no end, got %s", state)
	}
	text, isError := soonDownload(t, tr, pipeFromPipeArgs(remote, map[string]any{"cancel": true}))
	if want := "The portal from " + remote + " to out.pipe was broken after 64 KiB were written into the local pipe. " +
		cause + " Closed it, as asked. No portal is open at " + remote + ": nothing to close. The local pipe out.pipe " +
		"is deleted. A command still reading it saw the end of its input after 64 KiB, before the end of the stream " +
		"came: stop it if it still runs, and do not trust what it made of them."; isError || text != want {
		t.Errorf("expected the break and the close told, got %v: %q, expected %q", isError, text, want)
	}
	waitUntil(t, "the end of the input of the command reading", func() bool { return c.state() == "end" })
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeFromPipeRatdStops guards ratd stopping while a command reads the local pipe (P5):
// broken, the command still waiting; the cancel then closes rat's side, the command seeing the end
// of its input, and tells, an error, that nothing told rat what is left at the remote path.
func TestRealRatdPipeFromPipeRatdStops(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipefrompiperatd")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "in.pipe")
	openPipeFromPipe(t, tr, remote)
	c := openCommand(t, filepath.Join(tt.local, "out.pipe"))
	waitUntil(t, "the pump past its open", func() bool { return c.state() == "waiting" })
	tt.stopRatd()
	waitUntil(t, "the portal broken", func() bool { return isBroken(onlyJob(t, tr)) })
	text, isError := soonDownload(t, tr, pipeFromPipeArgs(remote, nil))
	if !isError || !strings.HasPrefix(text, "The portal from "+remote+" to out.pipe is broken after 0 B were written "+
		"into the local pipe. ") || !strings.HasSuffix(text, " The local pipe out.pipe is deleted, but a command reading "+
		"it still waits, having seen no end of its input: stop it in its shell, then call download_file again with "+
		"cancel to close the portal.") {
		t.Errorf("expected the portal told broken, got %v: %q", isError, text)
	}
	if state := c.state(); state != "waiting" {
		t.Errorf("expected the command reading to wait, having seen no end, got %s", state)
	}
	text, isError = soonDownload(t, tr, pipeFromPipeArgs(remote, map[string]any{"cancel": true}))
	if !isError || !strings.Contains(text, " Closed it on this side, as asked. ratd not reached: ") ||
		!strings.Contains(text, "Nothing told rat what is left at "+remote+" on the machine of the terminals, if "+
			"anything: only that machine can show it. The local pipe out.pipe is deleted. A command still reading it "+
			"saw the end of its input after 0 B, before the end of the stream came") {
		t.Errorf("expected rat's side closed, nothing told rat what is left there, got %v: %q", isError, text)
	}
	waitUntil(t, "the end of the input of the command reading", func() bool { return c.state() == "end" })
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeFromPipeRatdStopsUnread guards ratd stopping while no command reads the local pipe
// (Q22): rat, reading nothing of the download, is told nothing of it, the portal still told open; a
// cancel then closes rat's side, its pipe deleted, no command having opened it, and tells, an error,
// that nothing told rat what is left at the remote path.
func TestRealRatdPipeFromPipeRatdStopsUnread(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipefrompiperatdu")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "in.pipe")
	openPipeFromPipe(t, tr, remote)
	tt.stopRatd()
	shortWait(t, time.Second)
	if text, isError := callTold(t, tr, context.Background(), downloadTool, pipeFromPipeArgs(remote, nil)); isError ||
		text != "The portal from "+remote+" to out.pipe is open, and nothing came through yet. Call download_file again "+
			"with the same paths to keep following it, or with cancel to close it." {
		t.Errorf("expected the portal still told open, got %v: %q", isError, text)
	}
	expectFIFO(t, filepath.Join(tt.local, "out.pipe"))
	text, isError := soonDownload(t, tr, pipeFromPipeArgs(remote, map[string]any{"cancel": true}))
	if !isError || !strings.HasPrefix(text, "Cut the portal from "+remote+" to out.pipe on this side. ratd not reached: ") ||
		!strings.HasSuffix(text, " Nothing told rat what is left at "+remote+" on the machine of the terminals, if "+
			"anything: only that machine can show it. The local pipe out.pipe is deleted. No command had opened it.") {
		t.Errorf("expected rat's side closed, nothing told rat what is left there, got %v: %q", isError, text)
	}
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeFromPipeRatStops guards rat stopping while both commands are at their pipes (Q5,
// P10, P12): the stop returns at once, the command reading sees the end of its input, ratd deletes
// its pipe as it sees the cut, the command writing getting a broken pipe; told to nobody, a stop.
func TestRealRatdPipeFromPipeRatStops(t *testing.T) {
	const k = 64 << 10
	tt := startRatdTransfers(t, "test-rat-pipefrompiperat")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "in.pipe")
	openPipeFromPipe(t, tr, remote)
	more := make(chan struct{})
	ended, _ := startWriting(t, remote, pipeFromPipeContent(1<<20), k, more)
	letMore := releasing(t, more)
	c := openCommand(t, filepath.Join(tt.local, "out.pipe"))
	c.readN(t, k)
	j := onlyJob(t, tr)
	stopped := make(chan struct{})
	go func() { tr.close(); close(stopped) }()
	returnsSoon(t, "rat stopping", stopped)
	if !j.canceled || j.isError || !strings.HasPrefix(j.text, "Cut the portal from "+remote+" to out.pipe on this side "+
		"as rat stopped. The link to ratd is cut: ") {
		t.Errorf("expected the portal cut by the stop of rat, got canceled %v, error %v: %q", j.canceled, j.isError,
			j.text)
	}
	waitUntil(t, "the end of the input of the command reading", func() bool { return c.state() == "end" })
	expectNoPipe(t, remote)
	letMore()
	expectBrokenPipe(t, ended)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeFromPipeLinkLost guards the link lost while both commands are at their pipes, rat
// and ratd alive (P5, P6, P9): rat tells the portal broken, the command reading still waiting; ratd,
// seeing the cut, deletes its pipe, the command writing getting a broken pipe; the cancel then
// closes rat's side, ratd answering that nothing is open there.
func TestRealRatdPipeFromPipeLinkLost(t *testing.T) {
	const k = 64 << 10
	tt := startRatdTransfers(t, "test-rat-pipefrompipelost")
	relay := startRelay(t, tt.addr)
	direct := tt.addr
	tt.addr = relay.listener.Addr().String()
	tr := inProcess(t, tt, tt.local)
	tt.addr = direct
	remote := filepath.Join(tt.remote, "in.pipe")
	openPipeFromPipe(t, tr, remote)
	more := make(chan struct{})
	ended, _ := startWriting(t, remote, pipeFromPipeContent(1<<20), k, more)
	letMore := releasing(t, more)
	c := openCommand(t, filepath.Join(tt.local, "out.pipe"))
	c.readN(t, k)
	relay.cut()
	waitUntil(t, "the portal broken", func() bool { return isBroken(onlyJob(t, tr)) })
	text, isError := soonDownload(t, tr, pipeFromPipeArgs(remote, nil))
	if !isError || !strings.HasPrefix(text, "The portal from "+remote+" to out.pipe is broken after 64 KiB were written "+
		"into the local pipe. The copy was cut: ") || !strings.HasSuffix(text, " ratd alone sees what the cut leaves "+
		"of the pipe "+remote+", a command still writing into it getting a broken pipe, and a removal the system "+
		"refuses leaves the pipe at its name, which ratd's log tells, rat never seeing it. The local pipe out.pipe is "+
		"deleted, but a command reading it still waits, having seen no end of its input: stop it in its shell, then "+
		"call download_file again with cancel to close the portal.") {
		t.Errorf("expected the portal told broken by the cut, got %v: %q", isError, text)
	}
	expectNoPipe(t, remote)
	letMore()
	expectBrokenPipe(t, ended)
	if state := c.state(); state != "waiting" {
		t.Errorf("expected the command reading to wait, having seen no end, got %s", state)
	}
	text, isError = soonDownload(t, tr, pipeFromPipeArgs(remote, map[string]any{"cancel": true}))
	if isError || !strings.Contains(text, " Closed it, as asked. No portal is open at "+remote+": nothing to close. "+
		"The local pipe out.pipe is deleted. A command still reading it saw the end of its input after 64 KiB, before "+
		"the end of the stream came") {
		t.Errorf("expected the break and the close told, got %v: %q", isError, text)
	}
	waitUntil(t, "the end of the input of the command reading", func() bool { return c.state() == "end" })
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeFromPipeNotThePipe guards a file put at the path of the local pipe before its pump
// opened it: nothing is written into it, the file left as it is, not rat's to delete, and the answer
// telling so, an error; rat cuts the link, ratd deleting its pipe (P9).
func TestRealRatdPipeFromPipeNotThePipe(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipefrompipenot")
	tr := inProcess(t, tt, tt.local)
	open := replacePipeAtOpening(t, tr, "not the stream")
	remote := filepath.Join(tt.remote, "in.pipe")
	openPipeFromPipe(t, tr, remote)
	j := onlyJob(t, tr)
	open()
	returnsSoon(t, "the portal", j.done)
	text, isError := soonDownload(t, tr, pipeFromPipeArgs(remote, nil))
	if want := "out.pipe is no longer the local pipe of the portal: something took its place before a command opened " +
		"it, left as it is. Nothing was written into it. The link to ratd is cut: ratd alone sees what the cut leaves " +
		"of the pipe " + remote + ", a command still writing into it getting a broken pipe, and a removal the system " +
		"refuses leaves the pipe at its name, which ratd's log tells, rat never seeing it."; !isError ||
		!strings.HasPrefix(text, want) {
		t.Errorf("expected the pipe told replaced, got %v: %q, expected %q", isError, text, want)
	}
	if found, err := os.ReadFile(filepath.Join(tt.local, "out.pipe")); err != nil || string(found) != "not the stream" {
		t.Errorf("expected the file found left as it is, got %q, %v", found, err)
	}
	expectNoPipe(t, remote)
}

// pipeFromPipeFake starts a fake ratd whose portal downloads are served by download, and whose
// closes are served by close, and returns in-process transfers of alice for it, whose downloads
// call atEOF once their stream came whole (see eofTransport).
func pipeFromPipeFake(t *testing.T, download, close http.HandlerFunc, atEOF func()) *transfers {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+connect.DownloadPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(connect.HeaderPipe) != "true" {
			t.Errorf("expected a portal asked, got %v", r.Header)
		}
		download(w, r)
	})
	mux.HandleFunc("DELETE "+connect.DownloadPath, close)
	return eofFake(t, mux, atEOF)
}

// noPortalThere answers a close finding no portal, as ratd answers it.
func noPortalThere(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(connect.HeaderVersion, "test")
	http.Error(w, "No portal is open at /remote/in.pipe: nothing to close.", http.StatusNotFound)
}

// TestPipeFromPipeCut guards the link cut once the command reading got K bytes (P5, P9): broken,
// with the cause and what the cut leaves of ratd's pipe left to ratd, the command reading still
// waiting; the cancel then tells the break and the close, with ratd's answer to it, the command
// seeing the end of its input after K bytes.
func TestPipeFromPipeCut(t *testing.T) {
	const k = 100 << 10
	cut := make(chan struct{})
	content := pipeFromPipeContent(k)
	tr := pipeFromPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		portalHeaders(w)
		_, _ = w.Write(content)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-cut:
		case <-r.Context().Done():
			return
		}
		panic(http.ErrAbortHandler)
	}, noPortalThere, func() {})
	args := pipeFromPipeArgs("/remote/in.pipe", nil)
	openPipeFromPipe(t, tr, "/remote/in.pipe")
	c := openCommand(t, filepath.Join(tr.dir, "out.pipe"))
	if data := c.readN(t, k); !bytes.Equal(data, content) {
		t.Fatal("expected the beginning of the stream")
	}
	close(cut)
	waitUntil(t, "the portal broken", func() bool { return isBroken(onlyJob(t, tr)) })
	cause := "The copy was cut: unexpected EOF. ratd alone sees what the cut leaves of the pipe /remote/in.pipe, a " +
		"command still writing into it getting a broken pipe, and a removal the system refuses leaves the pipe at its " +
		"name, which ratd's log tells, rat never seeing it."
	if text, isError := soonDownload(t, tr, args); !isError || text != "The portal from /remote/in.pipe to out.pipe is "+
		"broken after 100 KiB were written into the local pipe. "+cause+" The local pipe out.pipe is deleted, but a "+
		"command reading it still waits, having seen no end of its input: stop it in its shell, then call "+
		"download_file again with cancel to close the portal." {
		t.Errorf("expected the portal told broken, got %v: %q", isError, text)
	}
	if state := c.state(); state != "waiting" {
		t.Errorf("expected the command reading to wait, having seen no end, got %s", state)
	}
	text, isError := soonDownload(t, tr, pipeFromPipeArgs("/remote/in.pipe", map[string]any{"cancel": true}))
	if want := "The portal from /remote/in.pipe to out.pipe was broken after 100 KiB were written into the local pipe. " +
		cause + " Closed it, as asked. No portal is open at /remote/in.pipe: nothing to close. The local pipe out.pipe " +
		"is deleted. A command still reading it saw the end of its input after 100 KiB, before the end of the stream " +
		"came: stop it if it still runs, and do not trust what it made of them."; isError || !strings.HasPrefix(text, want) {
		t.Errorf("expected the break and the close told, got %v: %q, expected %q", isError, text, want)
	}
	waitUntil(t, "the end of the input of the command reading", func() bool { return c.state() == "end" })
	expectNothingLeft(t, tr.dir)
}

// TestPipeFromPipeCloseTrailerFirst guards a cancel whose close ends the body, its trailer telling
// the close, read by rat before ratd answered the close itself, the job's context not cut yet: a
// close, told as one with ratd's answer, never a break (P8, P11).
func TestPipeFromPipeCloseTrailerFirst(t *testing.T) {
	asked, eof := make(chan struct{}), make(chan struct{})
	byRatd := "Closed the portal at /remote/in.pipe: the pipe is deleted. No command had opened it."
	tr := pipeFromPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		portalHeaders(w)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-asked:
		case <-r.Context().Done():
			return
		}
		w.Header().Set(connect.HeaderError, connect.EncodeError("The portal at /remote/in.pipe was closed, as asked: "+
			"its pipe is deleted."))
	}, func(w http.ResponseWriter, r *http.Request) {
		close(asked)
		select {
		case <-eof:
		case <-r.Context().Done():
			return
		}
		// the trailer read, the pump hands its end before the close is answered, and the context cut
		time.Sleep(200 * time.Millisecond)
		w.Header().Set(connect.HeaderVersion, "test")
		http.Error(w, byRatd, http.StatusOK)
	}, func() { close(eof) })
	openPipeFromPipe(t, tr, "/remote/in.pipe")
	c := openCommand(t, filepath.Join(tr.dir, "out.pipe"))
	waitUntil(t, "the pump past its open", func() bool { return c.state() == "waiting" })
	text, isError := soonDownload(t, tr, pipeFromPipeArgs("/remote/in.pipe", map[string]any{"cancel": true}))
	if want := "Closed the portal from /remote/in.pipe to out.pipe. " + byRatd + " The local pipe out.pipe is deleted. " +
		"A command still reading it saw the end of its input after 0 B, before the end of the stream came: stop it if " +
		"it still runs, and do not trust what it made of them."; isError || text != want {
		t.Errorf("expected the portal told closed, never broken, got %v: %q, expected %q", isError, text, want)
	}
	waitUntil(t, "the end of the input of the command reading", func() bool { return c.state() == "end" })
	expectNothingLeft(t, tr.dir)
}

// TestPipeFromPipeDoneOverCancel guards a stream ending whole once a cancel was asked, ratd not
// having answered the close yet: delivered wins. The command reading sees the end of its input at
// once, not kept waiting for ratd's answer to a close it no longer needs, and the cancel is told too
// late, with the stream delivered.
func TestPipeFromPipeDoneOverCancel(t *testing.T) {
	const k = 64 << 10
	asked, answer := make(chan struct{}), make(chan struct{})
	content := pipeFromPipeContent(k)
	tr := pipeFromPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		portalHeaders(w)
		_, _ = w.Write(content)
		_ = http.NewResponseController(w).Flush()
		// the stream ends whole once the close is asked, before it is answered
		select {
		case <-asked:
		case <-r.Context().Done():
		}
	}, func(w http.ResponseWriter, r *http.Request) {
		close(asked)
		select {
		case <-answer:
		case <-r.Context().Done():
			return
		}
		// the portal ended with its stream
		noPortalThere(w, r)
	}, func() {})
	openPipeFromPipe(t, tr, "/remote/in.pipe")
	c := openCommand(t, filepath.Join(tr.dir, "out.pipe"))
	if data := c.readN(t, k); !bytes.Equal(data, content) {
		t.Fatal("expected the stream")
	}
	var text string
	var isError bool
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		text, isError = callTold(t, tr, context.Background(), downloadTool, pipeFromPipeArgs("/remote/in.pipe",
			map[string]any{"cancel": true}))
	}()
	returnsSoon(t, "the close asked of ratd", asked)
	waitUntil(t, "the end of the input of the command reading, the close not answered", func() bool {
		return c.state() == "end"
	})
	close(answer)
	returnsSoon(t, "the cancel", answered)
	if want := "Too late to cancel: Delivered what was written into /remote/in.pipe into out.pipe (64 KiB): all of it " +
		"was written into the local pipe, and the command reading it saw the end of its input; the local pipe is " +
		"deleted. The command writing closed its end, its exit status telling whether that was all; the exit status " +
		"of the command reading tells what it made of it."; isError || text != want {
		t.Errorf("expected the stream told delivered, the cancel too late, got %v: %q, expected %q", isError, text, want)
	}
	expectNothingLeft(t, tr.dir)
}

// TestPipeFromPipeCancelAsReaderLeaves guards the command reading found gone once a cancel was
// asked, ratd not having answered the close yet: a close, told as one with ratd's answer for the
// command writing (P11), and the command reading told as having left after the bytes written into
// the local pipe, rather than as one that saw the end of its input.
func TestPipeFromPipeCancelAsReaderLeaves(t *testing.T) {
	const k = 64 << 10
	asked, more, answer := make(chan struct{}), make(chan struct{}), make(chan struct{})
	content := pipeFromPipeContent(2 * k)
	byRatd := "Closed the portal at /remote/in.pipe after 128 KiB: the pipe is deleted, and the command writing into " +
		"it gets a broken pipe at its next write."
	tr := pipeFromPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		portalHeaders(w)
		_, _ = w.Write(content[:k])
		_ = http.NewResponseController(w).Flush()
		select {
		case <-more:
		case <-r.Context().Done():
			return
		}
		// written once the command reading left: the pump finds it gone
		_, _ = w.Write(content[k:])
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}, func(w http.ResponseWriter, r *http.Request) {
		close(asked)
		select {
		case <-answer:
		case <-r.Context().Done():
			return
		}
		w.Header().Set(connect.HeaderVersion, "test")
		http.Error(w, byRatd, http.StatusOK)
	}, func() {})
	openPipeFromPipe(t, tr, "/remote/in.pipe")
	local := filepath.Join(tr.dir, "out.pipe")
	// in a goroutine: the open of the local pipe waits for the pump of the portal to open its end,
	// the read for the bytes it writes, and neither takes a bound of its own. The reader is kept: the
	// test closes it below, the command reading leaving then, each step reporting its own error
	var r *os.File
	var err, readErr error
	firstRead := make(chan struct{})
	go func() {
		defer close(firstRead)
		if r, err = os.Open(local); err != nil {
			return
		}
		_, readErr = io.ReadFull(r, make([]byte, k))
	}()
	returnsSoon(t, "the first bytes of the command reading the local pipe "+local, firstRead)
	if err != nil {
		t.Fatal(err)
	}
	if readErr != nil {
		t.Fatal(readErr)
	}
	var text string
	var isError bool
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		text, isError = callTold(t, tr, context.Background(), downloadTool, pipeFromPipeArgs("/remote/in.pipe",
			map[string]any{"cancel": true}))
	}()
	returnsSoon(t, "the close asked of ratd", asked)
	_ = r.Close()
	close(more)
	// the name goes as the pump ends (P9), before the close is answered
	waitUntil(t, "the pump finding the command gone", func() bool {
		_, err := os.Lstat(local)
		return os.IsNotExist(err)
	})
	close(answer)
	returnsSoon(t, "the cancel", answered)
	if want := "Closed the portal from /remote/in.pipe to out.pipe. " + byRatd + " The local pipe out.pipe is deleted. " +
		"The command reading it had left before the end of the stream, after 64 KiB were written into it: read why in " +
		"its shell."; isError || text != want {
		t.Errorf("expected the portal told closed, the command reading gone, got %v: %q, expected %q", isError, text, want)
	}
	expectNothingLeft(t, tr.dir)
}

// TestPipeFromPipeCancelGivesUpOpening guards a cancel asked while ratd does not answer the opening
// (Q17): the job waits for the opening transferWait, then cuts its request, the opening told cut on
// this side and nothing telling rat what is left at the remote path, the local pipe deleted, and
// not that nothing is left.
func TestPipeFromPipeCancelGivesUpOpening(t *testing.T) {
	shortWait(t, 300*time.Millisecond)
	open, answer, cut := make(chan struct{}), make(chan struct{}), make(chan struct{})
	close(answer)
	tr := slowCloseFake(t, open, answer, cut)
	args := pipeFromPipeArgs("/remote/out.pipe", nil)
	if text, _ := callTold(t, tr, context.Background(), downloadTool, args); text != "Still opening the portal from "+
		"/remote/out.pipe to out.pipe. Call download_file again with the same paths to keep following it, or with "+
		"cancel to close it." {
		t.Fatalf("expected the portal told opening still, got %q", text)
	}
	expectFIFO(t, filepath.Join(tr.dir, "out.pipe"))
	var text string
	var isError bool
	// the cancel and the job wait the same time: the first cancel may tell it still ending
	for range 3 {
		text, isError = callTold(t, tr, context.Background(), downloadTool, pipeFromPipeArgs("/remote/out.pipe",
			map[string]any{"cancel": true}))
		if !strings.Contains(text, "still ending") {
			break
		}
	}
	if want := "The opening of the portal from /remote/out.pipe to out.pipe was not answered by ratd, and is cut on " +
		"this side, as asked. Nothing told rat what is left at /remote/out.pipe on the machine of the terminals, if " +
		"anything: only that machine can show it. The pipe made at out.pipe is deleted."; !isError ||
		!strings.HasPrefix(text, want) || strings.Contains(text, "nothing is left") {
		t.Errorf("expected the opening told given up, got %v: %q, expected %q", isError, text, want)
	}
	returnsSoon(t, "the cut of the request of the opening", cut)
	expectNothingLeft(t, tr.dir)
}

// TestPipeFromPipeProgress guards the progress of a pipe into a pipe from ratd's side, which has no
// size (Q8): open with nothing come through; bytes written into the local pipe and nothing moved
// during the wait, either command possibly the cause; and, from the job itself, still opening, and
// bytes moving with their rate, no total.
func TestPipeFromPipeProgress(t *testing.T) {
	const k = 100 << 10
	write := make(chan struct{})
	tr := pipeFromPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		portalHeaders(w)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-write:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(make([]byte, k))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}, noPortalThere, func() {})
	args := pipeFromPipeArgs("/remote/in.pipe", nil)
	openPipeFromPipe(t, tr, "/remote/in.pipe")
	follow := "Call download_file again with the same paths to keep following it, or with cancel to close it."
	shortWait(t, 2*time.Second)
	if text, isError := callTold(t, tr, context.Background(), downloadTool, args); isError || text != "The portal from "+
		"/remote/in.pipe to out.pipe is open, and nothing came through yet. "+follow {
		t.Errorf("expected nothing come through told, got %v: %q", isError, text)
	}
	c := openCommand(t, filepath.Join(tr.dir, "out.pipe"))
	close(write)
	c.readN(t, k)
	if text, isError := callTold(t, tr, context.Background(), downloadTool, args); isError || text != "The portal from "+
		"/remote/in.pipe to out.pipe is open: 100 KiB written into out.pipe so far, and nothing moved in the last 2 "+
		"seconds, which a command reading out.pipe slowly or none reading it, or a command writing into "+
		"/remote/in.pipe slowly or none writing, would show. "+follow {
		t.Errorf("expected a stall told, either command possibly the cause, got %v: %q", isError, text)
	}

	q := transferRequest{tool: downloadTool, local: "out.pipe", remote: "/remote/in.pipe", localPipe: true,
		remotePipe: true}
	j := &job{request: q, started: time.Now().Add(-time.Minute), ready: make(chan struct{})}
	j.size.Store(-1)
	if text := localPipeProgressText(j, 0); text != "Still opening the portal from /remote/in.pipe to out.pipe. "+follow {
		t.Errorf("expected the opening told, got %q", text)
	}
	close(j.ready)
	now := time.Now()
	j.samples = []sample{{at: now.Add(-2 * time.Second), bytes: 0}}
	j.lastMoved = now
	j.moved.Store(4 << 20)
	if text := localPipeProgressText(j, 1<<20); text != "Still copying what is written into /remote/in.pipe into the "+
		"pipe out.pipe: 4 MiB written, 2 MiB/s. The copy goes on while you do something else: call download_file again "+
		"with the same paths for the rest, or with cancel to close it." {
		t.Errorf("expected the bytes and the rate told, no total, got %q", text)
	}
}
