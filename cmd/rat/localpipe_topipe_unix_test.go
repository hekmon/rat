//go:build unix

package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hekmon/rat/connect"
	"github.com/hekmon/rat/mtls"
)

// The tests of upload_file from a local pipe into a remote pipe (local_pipe and remote_pipe): a pipe
// into a pipe. Against ratd itself for what it does by itself, against a fake ratd for what a test
// must provoke (a cut, ratd lost as it opens), as ratd_unix_test.go tells. The command at each pipe
// is the test: a writer of the local pipe (see startWriting), a reader of the remote one (see
// readPipe).

// pipeToPipeArgs are the arguments of a portal from the local pipe in.pipe into the remote pipe
// remote, with more.
func pipeToPipeArgs(remote string, more map[string]any) map[string]any {
	args := map[string]any{"local_path": "in.pipe", "remote_path": remote, "local_pipe": true, "remote_pipe": true}
	for k, v := range more {
		args[k] = v
	}
	return args
}

// openPipeToPipe calls tr for a portal from in.pipe into remote, and fails the test unless it is
// told ready.
func openPipeToPipe(t *testing.T, tr *transfers, remote string) {
	t.Helper()
	if text, _ := callTold(t, tr, context.Background(), uploadTool, pipeToPipeArgs(remote, nil)); !strings.HasPrefix(text,
		"The portal is open: ") {
		t.Fatalf("expected the portal ready, got %q", text)
	}
}

// soonTold calls tr with args, and fails the test unless it answers within a bound: an answer that
// must not wait for a command.
func soonTold(t *testing.T, tr *transfers, args map[string]any) (string, bool) {
	t.Helper()
	answered := make(chan struct{})
	var text string
	var isError bool
	go func() {
		defer close(answered)
		text, isError = callTold(t, tr, context.Background(), uploadTool, args)
	}()
	returnsSoon(t, "the call", answered)
	return text, isError
}

// TestRealRatdPipeToPipe guards a pipe into a pipe against ratd: the first call answers ready before
// any command, both pipes existing as pipes, the local one named by its full path, nothing flowed
// (P2, Q14); several MiB written into the local pipe in pieces reach the command reading the remote
// one whole and in order, then the end of its input (P3, P4); the call tells it delivered and the
// local pipe deleted, saying nothing of ratd's pipe, which rat never sees the removal of; and
// nothing is left in the transfers directory (P10), the disk being what says the remote pipe went.
func TestRealRatdPipeToPipe(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipetopipe")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "out.pipe")
	local := filepath.Join(tt.local, "in.pipe")
	args := pipeToPipeArgs(remote, nil)
	text, isError := callTold(t, tr, context.Background(), uploadTool, args)
	if want := "The portal is open: " + local + " is a pipe on your machine, and " + remote + " a pipe on the machine " +
		"of the terminals; what a command writes into " + local + " is what a command reads from " + remote + ", and " +
		"nothing has flowed yet. Start the command reading " + remote + " in a terminal (for example: tar -x < " + remote +
		"), and the command writing into " + local + " in the background of your shell, which otherwise waits on it " +
		"(for example: tar -c dir > " + local + " &), then call upload_file again with the same paths to follow it, or " +
		"with cancel to close it."; isError || text != want {
		t.Fatalf("expected the portal ready, got %v: %q, expected %q", isError, text, want)
	}
	expectFIFO(t, local)
	expectFIFO(t, remote)
	if j := onlyJob(t, tr); j.moved.Load() != 0 {
		t.Errorf("expected nothing flowed once ready, got %d bytes", j.moved.Load())
	}
	content := make([]byte, 6<<20)
	for i := range content {
		content[i] = byte(i * 7)
	}
	read, _ := readPipe(t, remote, 0, nil)
	more := make(chan struct{})
	ended, firstWritten := startWriting(t, local, content, 1<<20, more)
	letMore := releasing(t, more)
	returnsSoon(t, "the first bytes of the command", firstWritten)
	letMore()
	if w := endedSoon(t, ended); w.err != nil || w.n != len(content) {
		t.Fatalf("expected the command to write all of it, got %d bytes, %v", w.n, w.err)
	}
	text, isError = callTold(t, tr, context.Background(), uploadTool, args)
	if want := "Delivered what was written into in.pipe into " + remote + " (6 MiB): all of it was written into the " +
		"pipe there, and the command reading it saw the end of its input; the local pipe is deleted. The command " +
		"writing closed its end, its exit status telling whether that was all; the exit status of the command " +
		"reading tells what it made of it."; isError || text != want {
		t.Errorf("expected the portal told done, got %v: %q, expected %q", isError, text, want)
	}
	if data := received(t, read); !bytes.Equal(data, content) {
		t.Errorf("expected the stream whole and in order, got %d bytes", len(data))
	}
	expectNoPipe(t, remote)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeToPipeEmpty guards an empty stream, the command writing opening the local pipe and
// closing it at once: done, the command reading the remote pipe seeing the end of its input (P4).
func TestRealRatdPipeToPipeEmpty(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipetopipeempty")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "out.pipe")
	openPipeToPipe(t, tr, remote)
	read, _ := readPipe(t, remote, 0, nil)
	ended, _ := startWriting(t, filepath.Join(tt.local, "in.pipe"), nil, 0, nil)
	if w := endedSoon(t, ended); w.err != nil {
		t.Fatal(w.err)
	}
	if text, isError := callTold(t, tr, context.Background(), uploadTool, pipeToPipeArgs(remote, nil)); isError ||
		!strings.HasPrefix(text, "Delivered what was written into in.pipe into "+remote+" (0 B): ") {
		t.Errorf("expected the empty stream told done, got %v: %q", isError, text)
	}
	if data := received(t, read); len(data) != 0 {
		t.Errorf("expected the end of the input at once, got %d bytes", len(data))
	}
	expectNoPipe(t, remote)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeToPipeRefused guards the openings refused, each leaving nothing on either side
// (P1, P2): something at the remote path, told at once though nobody writes into the local pipe
// (ratd's refusal not waiting for a body nobody writes yet), the pipe made then deleted; a missing
// remote directory, none made; something at the local path, ratd never asked, nothing made at the
// remote path; overwrite or in_place, which mean nothing for a pipe.
func TestRealRatdPipeToPipeRefused(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipetopipeno")
	tr := inProcess(t, tt, tt.local)
	local := filepath.Join(tt.local, "in.pipe")
	file := filepath.Join(tt.remote, "file")
	existing := randomFile(t, file, 10, 0o644)
	text, isError := soonTold(t, tr, pipeToPipeArgs(file, nil))
	if !isError || !strings.HasPrefix(text, file+" exists: a portal makes its pipe itself, at a path where nothing is.") ||
		!strings.HasSuffix(text, " The pipe made at in.pipe is deleted: nothing is left.") {
		t.Errorf("something at the remote path: expected ratd's refusal, nothing left, got %v: %q", isError, text)
	}
	expectContent(t, file, existing, 0o644)
	expectMissing(t, local)
	missing := filepath.Join(tt.remote, "missing", "out.pipe")
	text, isError = soonTold(t, tr, pipeToPipeArgs(missing, nil))
	if !isError || !strings.HasSuffix(text, " The pipe made at in.pipe is deleted: nothing is left.") {
		t.Errorf("a missing remote directory: expected ratd's refusal, nothing left, got %v: %q", isError, text)
	}
	expectMissing(t, filepath.Join(tt.remote, "missing"))
	expectMissing(t, local)
	remote := filepath.Join(tt.remote, "out.pipe")
	kept := randomFile(t, filepath.Join(tt.local, "file.bin"), 10, 0o644)
	for _, tc := range []struct {
		what string
		tool string
		args map[string]any
		text string
	}{
		{"a file at the local path", uploadTool, map[string]any{"local_path": "file.bin", "remote_path": remote,
			"local_pipe": true, "remote_pipe": true}, "file.bin exists: rat makes the pipe of a portal itself, at a path " +
			"where nothing is, and touched nothing there. A pipe left there by a rat that was killed is removed by " +
			"hand. A pipe an opening could not remove is left behind too, and removed by hand."},
		{"overwrite", uploadTool, pipeToPipeArgs(remote, map[string]any{"overwrite": true}), "overwrite and in_place " +
			"mean nothing with remote_pipe: rat makes the pipe at remote_path, where nothing may exist. Call upload_file " +
			"again without them."},
		{"in_place", uploadTool, pipeToPipeArgs(remote, map[string]any{"in_place": true}), "overwrite and in_place " +
			"mean nothing with remote_pipe: rat makes the pipe at remote_path, where nothing may exist. Call upload_file " +
			"again without them."},
	} {
		if text, isError := callTold(t, tr, context.Background(), tc.tool, tc.args); !isError || text != tc.text {
			t.Errorf("%s: expected the refusal %q, got %v: %q", tc.what, tc.text, isError, text)
		}
	}
	expectContent(t, filepath.Join(tt.local, "file.bin"), kept, 0o644)
	expectMissing(t, remote)
	expectMissing(t, local)
}

// TestRealRatdPipeToPipeCancelUnused guards a cancel with no command at either pipe (P8, P9, P11):
// both pipes deleted, and told so for both, no command having opened either.
func TestRealRatdPipeToPipeCancelUnused(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipetopipecancel")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "out.pipe")
	openPipeToPipe(t, tr, remote)
	text, isError := soonTold(t, tr, pipeToPipeArgs(remote, map[string]any{"cancel": true}))
	if want := "Closed the portal from in.pipe to " + remote + " after 0 B sent. Closed the portal at " + remote + ": " +
		"the pipe is deleted. No command had opened it. The local pipe in.pipe is deleted. No command had opened it."; isError ||
		text != want {
		t.Errorf("expected the portal told closed on both sides, got %v: %q, expected %q", isError, text, want)
	}
	expectNoPipe(t, remote)
	expectMissing(t, filepath.Join(tt.local, "in.pipe"))
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeToPipeCancelFlowing guards a cancel while a command writes into the local pipe and
// one reads the remote pipe, both waiting (P6, P8, P11, Q2): the answer tells both, the command
// reading seeing the end of its input after the bytes ratd tells, a beginning of the stream (P3),
// and the command writing getting a broken pipe at its next write.
func TestRealRatdPipeToPipeCancelFlowing(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipetopipecancelf")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "out.pipe")
	openPipeToPipe(t, tr, remote)
	content := make([]byte, 1<<20)
	for i := range content {
		content[i] = byte(i * 13)
	}
	moreRead, moreWritten := make(chan struct{}), make(chan struct{})
	read, firstRead := readPipe(t, remote, 16<<10, moreRead)
	ended, firstWritten := startWriting(t, filepath.Join(tt.local, "in.pipe"), content, 128<<10, moreWritten)
	letRead, letWritten := releasing(t, moreRead), releasing(t, moreWritten)
	returnsSoon(t, "the first bytes of the command writing", firstWritten)
	returnsSoon(t, "the first bytes of the command reading", firstRead)
	j := onlyJob(t, tr)
	waitUntil(t, "the first bytes read from the local pipe", func() bool { return j.moved.Load() == 128<<10 })
	text, isError := soonTold(t, tr, pipeToPipeArgs(remote, map[string]any{"cancel": true}))
	letRead()
	letWritten()
	data := received(t, read)
	if !strings.HasPrefix(text, "Closed the portal from in.pipe to "+remote+" after 128 KiB sent. Closed the portal at "+
		remote+": the pipe is deleted. A command still reading it saw the end of its input after "+
		sizeText(int64(len(data)))+", which is not the whole stream") || !strings.HasSuffix(text, " The local pipe "+
		"in.pipe is deleted. The command writing into it gets a broken pipe at its next write, after 128 KiB read from "+
		"it.") || isError {
		t.Errorf("expected the close told for both commands, the reader having got %d bytes, got %v: %q", len(data),
			isError, text)
	}
	if len(data) >= len(content) || !bytes.Equal(data, content[:len(data)]) {
		t.Errorf("expected a beginning of the stream, got %d bytes", len(data))
	}
	expectBrokenPipe(t, ended)
	expectNoPipe(t, remote)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeToPipeReaderLeaves guards the command reading the remote pipe leaving before the
// end (Stopped, P6, P11): told in ratd's words, the command writing getting a broken pipe, both
// pipes deleted.
func TestRealRatdPipeToPipeReaderLeaves(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipetopipeleaves")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "out.pipe")
	openPipeToPipe(t, tr, remote)
	ended, _ := startWriting(t, filepath.Join(tt.local, "in.pipe"), make([]byte, 64<<20), 64<<20, nil)
	// in a goroutine: the open of the remote pipe waits for ratd to open its end, the read for the
	// bytes it writes, and neither takes a bound of its own. The reader is handed back: the command
	// leaves as the test closes it, once each step reported its own error
	var r *os.File
	var err, readErr error
	left := make(chan struct{})
	go func() {
		defer close(left)
		if r, err = os.Open(remote); err != nil {
			return
		}
		_, readErr = io.ReadFull(r, make([]byte, 64<<10))
	}()
	returnsSoon(t, "a command reading the first bytes of the pipe "+remote+" and leaving", left)
	if err != nil {
		t.Fatal(err)
	}
	if readErr != nil {
		t.Fatal(readErr)
	}
	_ = r.Close()
	expectBrokenPipe(t, ended)
	text, isError := soonTold(t, tr, pipeToPipeArgs(remote, nil))
	if !isError || !strings.HasPrefix(text, "The portal from in.pipe to "+remote+" ended after ") ||
		!strings.Contains(text, " sent: The command reading "+remote+" left before the end of the stream, after ") ||
		!strings.Contains(text, " The local pipe in.pipe is deleted. The command writing into it gets a broken pipe at "+
			"its next write, after ") {
		t.Errorf("expected the command reading told leaving, in ratd's words, and the broken pipe of the writer, got "+
			"%v: %q", isError, text)
	}
	expectNoPipe(t, remote)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeToPipeReaderLeavesUnwatched guards rat closing the body of its upload itself once
// the portal ended while its pump waits in a write into that body, the command writing faster than
// the link took: with a client whose connections are not watched, nothing else closes it (see
// connect.StartPipeUploadStream), and the pump would hold the end of the job, the command writing
// never told (P6, P12).
func TestRealRatdPipeToPipeReaderLeavesUnwatched(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipetopipeplain")
	side, err := mtls.Load(mtls.ClientDir(tt.bundle, "alice"))
	if err != nil {
		t.Fatal(err)
	}
	config, err := mtls.ClientConfig(side)
	if err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = config
	tr, err := newTransfers(slog.New(slog.NewTextHandler(io.Discard, nil)), &http.Client{Transport: transport}, tt.addr,
		tt.local, func(err error) string { return "ratd not reached: " + err.Error() + "." })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tr.close)
	remote := filepath.Join(tt.remote, "out.pipe")
	openPipeToPipe(t, tr, remote)
	ended, _ := startWriting(t, filepath.Join(tt.local, "in.pipe"), make([]byte, 64<<20), 64<<20, nil)
	// in a goroutine: the open of the remote pipe waits for ratd to open its end, the read for the
	// bytes it writes, and neither takes a bound of its own. The reader is handed back: the command
	// leaves as the test closes it, once each step reported its own error, openErr and readErr naming
	// which step failed, err being the test's own above
	var r *os.File
	var openErr, readErr error
	left := make(chan struct{})
	go func() {
		defer close(left)
		if r, openErr = os.Open(remote); openErr != nil {
			return
		}
		_, readErr = io.ReadFull(r, make([]byte, 64<<10))
	}()
	returnsSoon(t, "a command reading the first bytes of the pipe "+remote+" and leaving", left)
	if openErr != nil {
		t.Fatal(openErr)
	}
	if readErr != nil {
		t.Fatal(readErr)
	}
	_ = r.Close()
	expectBrokenPipe(t, ended)
	if text, isError := soonTold(t, tr, pipeToPipeArgs(remote, nil)); !isError || !strings.Contains(text, " sent: The "+
		"command reading "+remote+" left before the end of the stream, after ") {
		t.Errorf("expected the command reading told leaving, got %v: %q", isError, text)
	}
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeToPipeSentBeforeReader guards a small stream written whole before any command reads
// the remote pipe (Q3, Q15, P4): a call tells all of it sent into the portal, which waits for the
// command reading, the local pipe already gone (P9); a command reading then gets all of it with its
// end, and the portal is told done.
func TestRealRatdPipeToPipeSentBeforeReader(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipetopipesent")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "out.pipe")
	openPipeToPipe(t, tr, remote)
	shortWait(t, time.Second)
	content := bytes.Repeat([]byte("stream"), 10<<10)
	ended, _ := startWriting(t, filepath.Join(tt.local, "in.pipe"), content, len(content), nil)
	if w := endedSoon(t, ended); w.err != nil {
		t.Fatal(w.err)
	}
	j := onlyJob(t, tr)
	waitUntil(t, "the stream sent whole", j.streamSent.Load)
	text, isError := callTold(t, tr, context.Background(), uploadTool, pipeToPipeArgs(remote, nil))
	if want := "All that was written into in.pipe (60 KiB) was sent into the portal at " + remote + ": the command " +
		"writing closed its end, and the portal ends once the command reading " + remote + " took it. Call upload_file " +
		"again with the same paths to keep following it, or with cancel to close it."; isError || text != want {
		t.Errorf("expected the stream told sent whole, got %v: %q, expected %q", isError, text, want)
	}
	expectMissing(t, filepath.Join(tt.local, "in.pipe"))
	expectFIFO(t, remote)
	read, _ := readPipe(t, remote, 0, nil)
	if data := received(t, read); !bytes.Equal(data, content) {
		t.Errorf("expected the stream whole with its end, got %d bytes", len(data))
	}
	shortWait(t, 20*time.Second)
	if text, isError := callTold(t, tr, context.Background(), uploadTool, pipeToPipeArgs(remote, nil)); isError ||
		!strings.HasPrefix(text, "Delivered what was written into in.pipe into "+remote+" (60 KiB): ") {
		t.Errorf("expected the portal told done, got %v: %q", isError, text)
	}
	expectNoPipe(t, remote)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeToPipeRatdStops guards ratd stopping with the portal ready and no command at
// either pipe: rat is told, the call telling it, the local pipe deleted, no command having opened
// it (P9, P11).
func TestRealRatdPipeToPipeRatdStops(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipetopiperatd")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "out.pipe")
	openPipeToPipe(t, tr, remote)
	tt.stopRatd()
	text, isError := soonTold(t, tr, pipeToPipeArgs(remote, nil))
	if !isError || !strings.HasPrefix(text, "The portal from in.pipe to "+remote+" ") || !strings.Contains(text,
		" The local pipe in.pipe is deleted. No command had opened it.") {
		t.Errorf("expected ratd stopping told, the local pipe deleted, got %v: %q", isError, text)
	}
	expectMissing(t, filepath.Join(tt.local, "in.pipe"))
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeToPipeRatStops guards rat stopping while a command writes into the local pipe (P10,
// P12): the stop returns at once, never waiting on a command, the portal ended as cut by the stop,
// the local pipe deleted, and the command writing gets a broken pipe at its next write.
func TestRealRatdPipeToPipeRatStops(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipetopiperat")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "out.pipe")
	openPipeToPipe(t, tr, remote)
	local := filepath.Join(tt.local, "in.pipe")
	more := make(chan struct{})
	ended, firstWritten := startWriting(t, local, make([]byte, 1<<20), 64<<10, more)
	letMore := releasing(t, more)
	returnsSoon(t, "the first bytes of the command", firstWritten)
	j := onlyJob(t, tr)
	waitUntil(t, "the first bytes read from the pipe", func() bool { return j.moved.Load() == 64<<10 })
	stopped := make(chan struct{})
	go func() { tr.close(); close(stopped) }()
	returnsSoon(t, "rat stopping", stopped)
	// told to nobody, and logged: a stop, not a failure
	if !j.canceled || j.isError || !strings.HasPrefix(j.text, "Cut the portal from in.pipe to "+remote+" on this side "+
		"as rat stopped, after 64 KiB sent. ") {
		t.Errorf("expected the portal cut by the stop of rat, got canceled %v, error %v: %q", j.canceled, j.isError,
			j.text)
	}
	expectMissing(t, local)
	letMore()
	expectBrokenPipe(t, ended)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdPipeToPipeNotThePipe guards a file put at the path of the local pipe before its pump
// opened it: nothing of it is sent, the end of that file never taken for the end of the stream
// (P3), the file left as it is, and the answer telling so, then saying of the machine of the
// terminals what rat knows of it, which is nothing (Q15); a cancel then closes the portal there,
// the remote pipe deleted (P8).
func TestRealRatdPipeToPipeNotThePipe(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-pipetopipenot")
	tr := inProcess(t, tt, tt.local)
	open := replacePipeAtOpening(t, tr, "not the stream")
	remote := filepath.Join(tt.remote, "out.pipe")
	openPipeToPipe(t, tr, remote)
	j := onlyJob(t, tr)
	open()
	returnsSoon(t, "the portal", j.done)
	text, isError := callTold(t, tr, context.Background(), uploadTool, pipeToPipeArgs(remote, nil))
	if want := "in.pipe is no longer the pipe of the portal: something took its place before a command opened it, " +
		"left as it is. Nothing was sent. From here rat sees nothing of the machine of the terminals: whether it is " +
		"still running, and what a command reading " + remote + " was handed, are beyond rat. If one was reading, it " +
		"may be waiting for more, it may have been handed the end of its input and taken a stream cut short for a " +
		"whole one, or it may have gone with its terminal: read its terminal, which that machine alone serves, to " +
		"see which, and what it took of the 0 B rat sent."; !isError || !strings.HasPrefix(text, want) {
		t.Errorf("expected the pipe told replaced, got %v: %q, expected %q", isError, text, want)
	}
	if found, err := os.ReadFile(filepath.Join(tt.local, "in.pipe")); err != nil || string(found) != "not the stream" {
		t.Errorf("expected the file found left as it is, got %q, %v", found, err)
	}
	expectFIFO(t, remote)
	if text, _ := soonTold(t, tr, pipeToPipeArgs(remote, map[string]any{"cancel": true})); text != "Closed the portal "+
		"at "+remote+": the pipe is deleted. No command had opened it." {
		t.Errorf("expected ratd's side closed by the cancel, got %q", text)
	}
	expectNoPipe(t, remote)
}

// pipeToPipeFake starts a fake ratd whose portal uploads answer ready, then read up to before bytes
// of the body once release is closed, then close the connection, as ratd killed: hung up rather than
// aborted, which Go's server follows with a read of the body, one nobody writes. It returns
// in-process transfers of alice for it.
func pipeToPipeFake(t *testing.T, release <-chan struct{}, before int64) *transfers {
	t.Helper()
	return uploadPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(connect.HeaderPipe) != "true" {
			t.Errorf("expected a portal asked, got %v", r.Header)
		}
		// as ratd: the answer before the body, read after it
		_ = http.NewResponseController(w).EnableFullDuplex()
		portalHeaders(w)
		_ = http.NewResponseController(w).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.CopyN(io.Discard, r.Body, before)
		hangUp(w)
	})
}

// TestPipeToPipeCut guards the link cut once ready (Broken, P5, P6, P9, P11): told cut, with what
// rat does not know of the machine of the terminals and of a command reading the remote pipe there,
// the bytes rat sent to compare it with; the local pipe deleted, and its command accounted for:
// getting a broken pipe while it writes, or none having opened the pipe.
//
// The sentence of the cut ends in those bytes, which only the second case knows in advance: the
// first reads the sentence whole with the figure of its own lead, which counts the same bytes, and
// the second with the figure written out.
func TestPipeToPipeCut(t *testing.T) {
	cut := "From here rat sees nothing of the machine of the terminals: whether it is still running, and what a " +
		"command reading /remote/out.pipe was handed, are beyond rat. If one was reading, it may be waiting for " +
		"more, it may have been handed the end of its input and taken a stream cut short for a whole one, or it may " +
		"have gone with its terminal: read its terminal, which that machine alone serves, to see which, and what it " +
		"took of the 0 B rat sent."
	t.Run("while a command writes", func(t *testing.T) {
		release := make(chan struct{})
		close(release)
		tr := pipeToPipeFake(t, release, 64<<10)
		openPipeToPipe(t, tr, "/remote/out.pipe")
		ended, _ := startWriting(t, filepath.Join(tr.dir, "in.pipe"), make([]byte, 64<<20), 64<<20, nil)
		expectBrokenPipe(t, ended)
		text, isError := soonTold(t, tr, pipeToPipeArgs("/remote/out.pipe", nil))
		// the bytes a command wrote before the cut, which vary: the lead tells how many rat sent,
		// and the sentence is read whole with that figure, the bytes it tells being the same ones
		lead := "The portal from in.pipe to /remote/out.pipe was cut after "
		sent, _, _ := strings.Cut(strings.TrimPrefix(text, lead), " sent: ")
		if !isError || !strings.HasPrefix(text, lead) ||
			!strings.Contains(text, strings.Replace(cut, "0 B", sent, 1)+" The local pipe in.pipe is deleted. "+
				"The command writing into it gets a broken pipe at its next write, after ") {
			t.Errorf("expected the cut told, the writer getting a broken pipe, got %v: %q", isError, text)
		}
		expectNothingLeft(t, tr.dir)
	})
	t.Run("no command", func(t *testing.T) {
		release := make(chan struct{})
		tr := pipeToPipeFake(t, release, 0)
		openPipeToPipe(t, tr, "/remote/out.pipe")
		close(release)
		text, isError := soonTold(t, tr, pipeToPipeArgs("/remote/out.pipe", nil))
		// not the end of the text: the job may have ended before the call, which then tells how long ago
		if !isError || !strings.HasPrefix(text, "The portal from in.pipe to /remote/out.pipe was cut after 0 B sent: ") ||
			!strings.Contains(text, cut+" The local pipe in.pipe is deleted. No command had opened it.") {
			t.Errorf("expected the cut told, no command having opened the local pipe, got %v: %q", isError, text)
		}
		expectNothingLeft(t, tr.dir)
	})
}

// TestPipeToPipeLostOpening guards ratd lost before it answers the opening (P2): the pipe made is
// deleted and told so, but not that nothing is left, rat not knowing what ratd made before it was
// lost.
func TestPipeToPipeLostOpening(t *testing.T) {
	tr := uploadPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		hangUp(w)
	})
	text, isError := soonTold(t, tr, pipeToPipeArgs("/remote/out.pipe", nil))
	if !isError || !strings.HasPrefix(text, "ratd not reached: ") || !strings.HasSuffix(text, " The pipe made at in.pipe "+
		"is deleted.") || strings.Contains(text, "nothing is left") {
		t.Errorf("expected ratd lost told, the pipe deleted, not that nothing is left, got %v: %q", isError, text)
	}
	expectNothingLeft(t, tr.dir)
}
