//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hekmon/rat/connect"
	"github.com/hekmon/rat/internal/pipe"
	"golang.org/x/sys/unix"
)

// The tests of download_file into a local pipe (local_pipe): against ratd itself for what it does by
// itself, against a fake ratd for what a test must provoke (a cut, a trailer, a short body, an
// opening not answered), as ratd_unix_test.go tells. The command reading the pipe is the test, as a
// command in a shell would read it: blocking (readPipe), or, to tell whether its input ended, without
// blocking (pipeCommand).

// pipeCommand is a command reading a pipe, opened without blocking: a read tells data, the end of
// its input (0, no writer left), or that it waits (EAGAIN, a writer holding the pipe), which a
// blocking reader can tell only by waiting. Opening it needs no writer, so it lets the pump of a
// portal in at once.
type pipeCommand struct {
	fd int
}

// openCommand opens the pipe at path for reading, without blocking, until the test ends.
func openCommand(t *testing.T, path string) *pipeCommand {
	t.Helper()
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	c := &pipeCommand{fd: fd}
	t.Cleanup(func() { _ = unix.Close(c.fd) })
	return c
}

// readN reads n bytes, waiting for them within a bound: a read finding the pipe empty, or no
// writer yet (the pump not past its open), is tried again.
func (c *pipeCommand) readN(t *testing.T, n int) []byte {
	t.Helper()
	data := make([]byte, 0, n)
	buf := make([]byte, 64<<10)
	for deadline := time.Now().Add(20 * time.Second); len(data) < n; {
		got, err := unix.Read(c.fd, buf[:min(len(buf), n-len(data))])
		switch {
		case got > 0:
			data = append(data, buf[:got]...)
			continue
		case err != nil && !errors.Is(err, unix.EAGAIN):
			t.Fatalf("reading the pipe: %v", err)
		case time.Now().After(deadline):
			t.Fatalf("expected %d bytes from the pipe, got %d", n, len(data))
		}
		time.Sleep(5 * time.Millisecond)
	}
	return data
}

// state reads the pipe once: "waiting" while a writer holds it and nothing is in it, "end" once
// its input ended, "data" otherwise.
func (c *pipeCommand) state() string {
	n, err := unix.Read(c.fd, make([]byte, 1))
	switch {
	case n == 0 && err == nil:
		return "end"
	case errors.Is(err, unix.EAGAIN):
		return "waiting"
	}
	return "data"
}

// expectNothingLeft fails the test unless dir, a transfers directory, holds nothing.
func expectNothingLeft(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Errorf("expected nothing left in %s, got %v, %v", dir, entries, err)
	}
}

// returnsSoon fails the test unless done is closed within stepBound: what a stop or a close never
// waits on (P12). Its failure names that bound, as those of cameSoon and released do: a reader of
// "did not return" alone cannot tell how long the test gave it.
//
// Its bound is fixed, rather than what the test tolerates before a release (see stepBound): where it
// waits for the answer of a cancel, of a close or of a stop, answering without waiting is what the
// test asserts, so a call that needed rat's whole transferWait is the failure the test guards
// against, and a bound above that wait would let it pass.
func returnsSoon(t *testing.T, what string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(stepBound):
		t.Fatalf("%s did not return within %s", what, stepBound)
	}
}

// TestRealRatdLocalPipe guards a download of a remote file into a local pipe through rat against
// ratd: the first call answers ready before any command exists, once, naming the full path of the
// pipe (P2, Q14), the pipe made; the same paths again tell nothing came through yet, not ready
// again; a command reading the pipe then gets the file exact and in order, larger than a pipe holds,
// then the end of its input, and the call tells it delivered (P3, P4, Q4), the pipe deleted, nothing
// left in the transfers directory (P10).
func TestRealRatdLocalPipe(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-localpipe")
	remote := filepath.Join(tt.remote, "src.bin")
	content := randomFile(t, remote, 4<<20, 0o644)
	pipe := filepath.Join(tt.local, "out.pipe")
	args := map[string]any{"remote_path": remote, "local_path": "out.pipe", "local_pipe": true}
	tt.expect(t, downloadTool, args, false, "The portal is open: "+pipe+" is a pipe on your machine, and what a "+
		"command reads from it is "+remote+", from the machine of the terminals; nothing has flowed yet. Start that "+
		"command in the background of your shell, which otherwise waits on it (for example: tar -x < "+pipe+" &), "+
		"then call download_file again with the same paths to follow it, or with cancel to close it.")
	expectFIFO(t, pipe)
	// shortened once ready was told alone: an opening slower than the short wait (the first request
	// to a ratd just started, a loaded machine) would be told still opening
	shortWait(t, 300*time.Millisecond)
	tt.expect(t, downloadTool, args, false, "The portal from "+remote+" to out.pipe is open, and nothing came through "+
		"yet. Call download_file again with the same paths to keep following it, or with cancel to close it.")
	read, _ := readPipe(t, pipe, 0, nil)
	shortWait(t, 20*time.Second)
	tt.expect(t, downloadTool, args, false, "Delivered "+remote+" into out.pipe (4 MiB): all of it was written into "+
		"the pipe, and the command reading it saw the end of its input; the pipe is deleted. Its exit status tells "+
		"what it made of it.")
	if data := received(t, read); !bytes.Equal(data, content) {
		t.Errorf("expected the file whole and in order, got %d bytes", len(data))
	}
	expectNoPipe(t, pipe)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdLocalPipeRefused guards the openings refused, leaving everything as it was (P1, P2):
// something at the local path (a file, a directory, a pipe, which a rat killed would leave, Q9,
// kept); its directory missing, none created; overwrite, an option of a file; a path naming a
// directory by its form; and the remote file missing, refused by ratd once the pipe
// was made, which is then removed.
func TestRealRatdLocalPipeRefused(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-localpipeno")
	remote := filepath.Join(tt.remote, "src.bin")
	randomFile(t, remote, 64<<10, 0o644)
	file := randomFile(t, filepath.Join(tt.local, "file.bin"), 10, 0o644)
	if err := os.Mkdir(filepath.Join(tt.local, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(tt.local, "left.pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	exists := " exists: rat makes the pipe of a portal itself, at a path where nothing is, and touched nothing " +
		"there. A pipe left there by a rat that was killed is removed by hand. A pipe an opening could not remove " +
		"is left behind too, and removed by hand."
	for _, tc := range []struct {
		what, local string
		more        map[string]any
		text        string
	}{
		{"a file there", "file.bin", nil, "file.bin" + exists},
		{"a directory there", "dir", nil, "dir" + exists},
		{"a pipe there", "left.pipe", nil, "left.pipe" + exists},
		{"its directory missing", "missing/out.pipe", nil, "Making the pipe missing/out.pipe failed: no such file or " +
			"directory. Its directory must exist: none is made for a pipe."},
		{"overwrite", "out.pipe", map[string]any{"overwrite": true}, "overwrite means nothing with local_pipe: rat " +
			"makes the pipe at local_path, where nothing may exist. Call download_file again without it."},
		{"a directory by its form", "sub/", nil, `local_path "sub/" names a directory: give the name of the pipe to ` +
			"make in it."},
	} {
		args := map[string]any{"remote_path": remote, "local_path": tc.local, "local_pipe": true}
		for k, v := range tc.more {
			args[k] = v
		}
		if text, isError := tt.call(t, downloadTool, args); !isError || text != tc.text {
			t.Errorf("%s: expected the refusal %q, got %v: %q", tc.what, tc.text, isError, text)
		}
	}
	expectContent(t, filepath.Join(tt.local, "file.bin"), file, 0o644)
	if info, err := os.Lstat(filepath.Join(tt.local, "dir")); err != nil || !info.IsDir() {
		t.Errorf("expected the directory kept, got %v, %v", info, err)
	}
	expectFIFO(t, filepath.Join(tt.local, "left.pipe"))
	for _, name := range []string{"missing", "out.pipe", "sub"} {
		if _, err := os.Lstat(filepath.Join(tt.local, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("expected nothing made at %s, got %v", name, err)
		}
	}
	missing := filepath.Join(tt.remote, "missing.bin")
	text := tt.expect(t, downloadTool, map[string]any{"remote_path": missing, "local_path": "out.pipe",
		"local_pipe": true}, true, "")
	if !strings.Contains(text, missing) || !strings.HasSuffix(text, " The pipe made at out.pipe is deleted: nothing is "+
		"left.") {
		t.Errorf("expected ratd's refusal, the pipe made deleted, got %q", text)
	}
	if _, err := os.Lstat(filepath.Join(tt.local, "out.pipe")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected the pipe made removed, got %v", err)
	}
}

// TestRealRatdLocalPipeCancelUnused guards a cancel before any command opened the pipe (P8, P9): the
// answer tells no command had opened it, the pipe is deleted, and a command arriving after is told
// there is no such file.
func TestRealRatdLocalPipeCancelUnused(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-localpipecancel")
	remote := filepath.Join(tt.remote, "src.bin")
	randomFile(t, remote, 1<<20, 0o644)
	pipe := filepath.Join(tt.local, "out.pipe")
	args := map[string]any{"remote_path": remote, "local_path": "out.pipe", "local_pipe": true}
	tt.expect(t, downloadTool, args, false, "The portal is open: ")
	args["cancel"] = true
	tt.expect(t, downloadTool, args, false, "Closed the portal from "+remote+" to out.pipe: the pipe is deleted. No "+
		"command had opened it.")
	// in a goroutine: an open of a pipe still there would wait for a writer that can not come, where
	// the open of a path where nothing is fails at once, which is what the test expects
	var err error
	opened := make(chan struct{})
	go func() {
		defer close(opened)
		_, err = os.Open(pipe)
	}()
	returnsSoon(t, "the open of a command arriving after the cancel", opened)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected a command arriving after told there is no such file, got %v", err)
	}
	expectNothingLeft(t, tt.local)
}

// TestRealRatdLocalPipeCancelStalled guards a cancel while a command read part of the file and
// stalled (Q2, P3, P11): the answer tells the stream not whole, after the bytes written into the
// pipe; the command, reading on, gets what the pipe still held, then the end of its input, all of
// it a beginning of the file, as many bytes as the job counted written.
func TestRealRatdLocalPipeCancelStalled(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-localpipestall")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "src.bin")
	content := randomFile(t, remote, 8<<20, 0o644)
	pipe := filepath.Join(tt.local, "out.pipe")
	args := map[string]any{"remote_path": remote, "local_path": "out.pipe", "local_pipe": true}
	if text, _ := callTold(t, tr, context.Background(), downloadTool, args); !strings.HasPrefix(text, "The portal is open: ") {
		t.Fatalf("expected the portal ready, got %q", text)
	}
	j := onlyJob(t, tr)
	more := make(chan struct{})
	read, firstRead := readPipe(t, pipe, 64<<10, more)
	letMore := releasing(t, more)
	returnsSoon(t, "the first bytes of the command reading", firstRead)
	args["cancel"] = true
	text, isError := callTold(t, tr, context.Background(), downloadTool, args)
	letMore()
	data := received(t, read)
	if isError || !strings.HasPrefix(text, "Closed the portal from "+remote+" to out.pipe: the pipe is deleted. A "+
		"command still reading it saw the end of its input after "+sizeText(int64(len(data)))+" of 8 MiB, which is "+
		"not the whole stream: stop it if it still runs, and do not trust what it made of them.") {
		t.Errorf("expected the close told, with the %d bytes the command got, got %v: %q", len(data), isError, text)
	}
	if moved := j.moved.Load(); moved != int64(len(data)) {
		t.Errorf("expected the bytes told written (%d) to be those the command got (%d)", moved, len(data))
	}
	if len(data) >= len(content) || !bytes.Equal(data, content[:len(data)]) {
		t.Errorf("expected a beginning of the file, got %d bytes", len(data))
	}
	expectNoPipe(t, pipe)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdLocalPipeStopped guards the command reading leaving before the end: the call tells it
// stopped, after the bytes written, to read why in its shell, the pipe deleted.
func TestRealRatdLocalPipeStopped(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-localpipestop")
	remote := filepath.Join(tt.remote, "src.bin")
	randomFile(t, remote, 8<<20, 0o644)
	pipe := filepath.Join(tt.local, "out.pipe")
	args := map[string]any{"remote_path": remote, "local_path": "out.pipe", "local_pipe": true}
	tt.expect(t, downloadTool, args, false, "The portal is open: ")
	// in a goroutine: the open of the pipe waits for the pump of the portal to open its end, the read
	// for the bytes it writes, and neither takes a bound of its own. The reader is handed back: the
	// command leaves as the test closes it, once each step reported its own error
	var r *os.File
	var err, readErr error
	left := make(chan struct{})
	go func() {
		defer close(left)
		if r, err = os.Open(pipe); err != nil {
			return
		}
		_, readErr = io.ReadFull(r, make([]byte, 64<<10))
	}()
	returnsSoon(t, "a command reading the first bytes of the pipe "+pipe+" and leaving", left)
	if err != nil {
		t.Fatal(err)
	}
	if readErr != nil {
		t.Fatal(readErr)
	}
	_ = r.Close()
	text := tt.expect(t, downloadTool, args, true, "The command reading out.pipe left before the end of the stream, "+
		"after ")
	// the job may have ended before the call, which then tells how long ago
	if !strings.Contains(text, " of 8 MiB were written into the pipe: read why in its shell. The pipe is deleted.") {
		t.Errorf("expected the command told leaving, got %q", text)
	}
	expectNoPipe(t, pipe)
}

// TestRealRatdLocalPipeRatStops guards rat stopping (Q5, P10, P12) with a portal ready and unused,
// and another a command read part of and stalled at: the stop returns at once, never waiting on a
// command, both pipes deleted, and the command reading sees the end of its input.
func TestRealRatdLocalPipeRatStops(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-localpipestops")
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "src.bin")
	randomFile(t, remote, 8<<20, 0o644)
	for _, local := range []string{"unused.pipe", "read.pipe"} {
		args := map[string]any{"remote_path": remote, "local_path": local, "local_pipe": true}
		if text, _ := callTold(t, tr, context.Background(), downloadTool, args); !strings.HasPrefix(text, "The portal is open: ") {
			t.Fatalf("expected the portal ready, got %q", text)
		}
	}
	more := make(chan struct{})
	read, firstRead := readPipe(t, filepath.Join(tt.local, "read.pipe"), 64<<10, more)
	letMore := releasing(t, more)
	returnsSoon(t, "the first bytes of the command reading", firstRead)
	stopped := make(chan struct{})
	go func() { tr.close(); close(stopped) }()
	returnsSoon(t, "rat stopping", stopped)
	letMore()
	received(t, read)
	expectNothingLeft(t, tt.local)
}

// TestRealRatdLocalPipeRemovedByOther guards a pipe removed by someone else before any command (Q16):
// the cancel answers at once all the same, the job never waiting for a command that can not come.
// The pipe is removed once the pump waits in its open: removed in the instant between ready and
// that open, the open finds no pipe and the portal ends by itself, telling so, another outcome.
func TestRealRatdLocalPipeRemovedByOther(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-localpiperm")
	tr := inProcess(t, tt, tt.local)
	opening := make(chan struct{})
	tr.pumpOpening = func(string) { close(opening) }
	remote := filepath.Join(tt.remote, "src.bin")
	randomFile(t, remote, 1<<20, 0o644)
	args := map[string]any{"remote_path": remote, "local_path": "out.pipe", "local_pipe": true}
	if text, _ := callTold(t, tr, context.Background(), downloadTool, args); !strings.HasPrefix(text, "The portal is open: ") {
		t.Fatalf("expected the portal ready, got %q", text)
	}
	returnsSoon(t, "the pump about to open its end", opening)
	// nothing tells the pump in its open, no command being there to see a writer: a pause
	time.Sleep(200 * time.Millisecond)
	if err := os.Remove(filepath.Join(tt.local, "out.pipe")); err != nil {
		t.Fatal(err)
	}
	args["cancel"] = true
	answered := make(chan struct{})
	var text string
	go func() {
		text, _ = callTold(t, tr, context.Background(), downloadTool, args)
		close(answered)
	}()
	returnsSoon(t, "the cancel", answered)
	if !strings.HasPrefix(text, "Closed the portal from "+remote+" to out.pipe: the pipe is deleted. No command had "+
		"opened it.") {
		t.Errorf("expected the portal told closed, got %q", text)
	}
}

// TestRealRatdLocalPipeNotThePipe guards a file put at the path of the pipe before its pump opened
// it: what the pump opens is not the pipe made, so nothing is written into it, the file found left
// as it is, not rat's to delete, and the answer telling so, an error.
func TestRealRatdLocalPipeNotThePipe(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-localpipenot")
	tr := inProcess(t, tt, tt.local)
	open := replacePipeAtOpening(t, tr, "not the pipe")
	remote := filepath.Join(tt.remote, "src.bin")
	randomFile(t, remote, 1<<20, 0o644)
	args := map[string]any{"remote_path": remote, "local_path": "out.pipe", "local_pipe": true}
	if text, _ := callTold(t, tr, context.Background(), downloadTool, args); !strings.HasPrefix(text, "The portal is open: ") {
		t.Fatalf("expected the portal ready, got %q", text)
	}
	j := onlyJob(t, tr)
	open()
	returnsSoon(t, "the download", j.done)
	text, isError := callTold(t, tr, context.Background(), downloadTool, args)
	if !isError || !strings.HasPrefix(text, "out.pipe is no longer the pipe of the portal: something took its place "+
		"before a command opened it, left as it is. Nothing was written.") {
		t.Errorf("expected the pipe told replaced, got %v: %q", isError, text)
	}
	if found, err := os.ReadFile(filepath.Join(tt.local, "out.pipe")); err != nil || string(found) != "not the pipe" {
		t.Errorf("expected the file found left as it is, got %q, %v", found, err)
	}
}

// localPipeFake starts a fake ratd whose downloads are served by download, and returns in-process
// transfers of alice for it.
func localPipeFake(t *testing.T, download http.HandlerFunc) *transfers {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+connect.DownloadPath, download)
	return eofFake(t, mux, func() {})
}

// fileHeaders writes the headers of a download of a file of size, as ratd answers them.
func fileHeaders(w http.ResponseWriter, size int) {
	w.Header().Set(connect.HeaderVersion, "test")
	w.Header().Set(connect.HeaderMode, "0644")
	w.Header().Set(connect.HeaderSize, strconv.Itoa(size))
	w.Header().Set("Trailer", connect.HeaderError)
	w.WriteHeader(http.StatusOK)
}

// expectBroken checks the portal into the local pipe of tr at local broken, told by a call with
// args, an error, after written of size bytes, with cause: the pipe deleted by then (P9), while the
// command still waits, having seen no end of its input (P5).
func expectBroken(t *testing.T, tr *transfers, args map[string]any, c *pipeCommand, written, size int64, cause string) {
	t.Helper()
	want := "The portal from /remote/src.bin to out.pipe is broken after " + sizeText(written) + " of " +
		sizeText(size) + " were written into the pipe. " + cause + " The pipe is deleted, but a command reading it " +
		"still waits, having seen no end of its input: stop it in its shell, then call download_file again with " +
		"cancel to close the portal."
	if text, isError := callTold(t, tr, context.Background(), downloadTool, args); !isError || text != want {
		t.Fatalf("expected the portal told broken, got %v: %q, expected %q", isError, text, want)
	}
	if _, err := os.Lstat(filepath.Join(tr.dir, "out.pipe")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected the name of the pipe gone once broken, got %v", err)
	}
	if state := c.state(); state != "waiting" {
		t.Errorf("expected the command reading to wait, having seen no end, got %s", state)
	}
}

// expectClosedAfterBroken cancels the broken portal of tr, told closed with the cut before it, the
// command seeing the end of its input after written bytes, what the pipe held then.
func expectClosedAfterBroken(t *testing.T, tr *transfers, args map[string]any, c *pipeCommand, written, size int64,
	cause, after string) {
	t.Helper()
	cancelArgs := map[string]any{"cancel": true}
	for k, v := range args {
		cancelArgs[k] = v
	}
	want := "The portal from /remote/src.bin to out.pipe was broken after " + sizeText(written) + " of " +
		sizeText(size) + " were written into the pipe. " + cause + " Closed it, as asked: the pipe is deleted. A " +
		"command still reading it saw the end of its input after " + after
	if text, isError := callTold(t, tr, context.Background(), downloadTool, cancelArgs); isError ||
		!strings.HasPrefix(text, want) {
		t.Errorf("expected the cut and the close told, got %v: %q, expected %q", isError, text, want)
	}
	waitUntil(t, "the end of the input of the command", func() bool { return c.state() == "end" })
	expectNothingLeft(t, tr.dir)
}

// TestLocalPipeCut guards the link cut once the command got K bytes (P5, P8, P9): the call tells the
// portal broken, with the cause and K, the name gone at once, the command seeing no end; the same
// paths again tell it broken again; another source to that local path is refused, the portal still
// known by its paths; a cancel then closes it, telling the cut and the close, the command seeing the
// end of its input after K bytes.
func TestLocalPipeCut(t *testing.T) {
	const size, k = 256 << 10, 100 << 10
	cut := make(chan struct{})
	content := bytes.Repeat([]byte("x"), size)
	tr := localPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		fileHeaders(w, size)
		_, _ = w.Write(content[:k])
		_ = http.NewResponseController(w).Flush()
		select {
		case <-cut:
		case <-r.Context().Done():
			return
		}
		panic(http.ErrAbortHandler)
	})
	args := map[string]any{"remote_path": "/remote/src.bin", "local_path": "out.pipe", "local_pipe": true}
	if text, _ := callTold(t, tr, context.Background(), downloadTool, args); !strings.HasPrefix(text, "The portal is open: ") {
		t.Fatalf("expected the portal ready, got %q", text)
	}
	c := openCommand(t, filepath.Join(tr.dir, "out.pipe"))
	if data := c.readN(t, k); !bytes.Equal(data, content[:k]) {
		t.Fatal("expected the beginning of the file")
	}
	if state := c.state(); state != "waiting" {
		t.Fatalf("expected the command waiting for more, got %s", state)
	}
	close(cut)
	waitUntil(t, "the portal broken", func() bool { return isBroken(onlyJob(t, tr)) })
	cause := "The copy was cut: unexpected EOF."
	expectBroken(t, tr, args, c, k, size, cause)
	expectBroken(t, tr, args, c, k, size, cause)
	other := map[string]any{"remote_path": "/remote/other.bin", "local_path": "out.pipe", "local_pipe": true}
	if text, isError := callTold(t, tr, context.Background(), downloadTool, other); !isError || text != "A transfer to "+
		"out.pipe from /remote/src.bin is under way: wait for it with its paths, or stop it with cancel." {
		t.Errorf("expected another source refused, the portal under way, got %v: %q", isError, text)
	}
	expectClosedAfterBroken(t, tr, args, c, k, size, cause, "100 KiB of 256 KiB, which is not the whole stream")
}

// TestLocalPipeTrailer guards ratd telling in its trailer that the file changed while it read it,
// all of its bytes written into the pipe (P5): broken, with ratd's sentence, not done, the command
// seeing no end; the cancel then ends its input after all of the file, which ratd never told
// complete.
func TestLocalPipeTrailer(t *testing.T) {
	const size = 64 << 10
	finish := make(chan struct{})
	tr := localPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		fileHeaders(w, size)
		_, _ = w.Write(bytes.Repeat([]byte("x"), size))
		_ = http.NewResponseController(w).Flush()
		select {
		case <-finish:
		case <-r.Context().Done():
			return
		}
		w.Header().Set(connect.HeaderError, connect.EncodeError("/remote/src.bin changed while it was read."))
	})
	args := map[string]any{"remote_path": "/remote/src.bin", "local_path": "out.pipe", "local_pipe": true}
	if text, _ := callTold(t, tr, context.Background(), downloadTool, args); !strings.HasPrefix(text, "The portal is open: ") {
		t.Fatalf("expected the portal ready, got %q", text)
	}
	c := openCommand(t, filepath.Join(tr.dir, "out.pipe"))
	c.readN(t, size)
	close(finish)
	waitUntil(t, "the portal broken", func() bool { return isBroken(onlyJob(t, tr)) })
	cause := "/remote/src.bin changed while it was read."
	expectBroken(t, tr, args, c, size, size, cause)
	expectClosedAfterBroken(t, tr, args, c, size, size, cause, "all 64 KiB of the file, before ratd told it "+
		"complete: check what it made of it.")
}

// TestLocalPipeShort guards a body ending cleanly with fewer bytes than the size ratd told: broken,
// not done (P3: done only once all of it was delivered), the command seeing no end.
func TestLocalPipeShort(t *testing.T) {
	const size, sent = 1000, 500
	finish := make(chan struct{})
	tr := localPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		fileHeaders(w, size)
		_, _ = w.Write(bytes.Repeat([]byte("x"), sent))
		_ = http.NewResponseController(w).Flush()
		select {
		case <-finish:
		case <-r.Context().Done():
		}
	})
	args := map[string]any{"remote_path": "/remote/src.bin", "local_path": "out.pipe", "local_pipe": true}
	if text, _ := callTold(t, tr, context.Background(), downloadTool, args); !strings.HasPrefix(text, "The portal is open: ") {
		t.Fatalf("expected the portal ready, got %q", text)
	}
	c := openCommand(t, filepath.Join(tr.dir, "out.pipe"))
	c.readN(t, sent)
	close(finish)
	waitUntil(t, "the portal broken", func() bool { return isBroken(onlyJob(t, tr)) })
	cause := "The copy was cut: 500 bytes received of 1000."
	expectBroken(t, tr, args, c, sent, size, cause)
	expectClosedAfterBroken(t, tr, args, c, sent, size, cause, "500 B of 1000 B, which is not the whole stream")
}

// TestLocalPipeWholeBeforeCommand guards Q22, a stream received whole: the file sent and the
// connection ended before any command opened the pipe, the portal is still told ready, nothing read
// of the body; a command arriving gets all of it, then the end of its input, and the portal is done.
func TestLocalPipeWholeBeforeCommand(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789"), 1000)
	served := make(chan struct{})
	tr := localPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		defer close(served)
		w.Header().Set("Connection", "close")
		fileHeaders(w, len(content))
		_, _ = w.Write(content)
	})
	args := map[string]any{"remote_path": "/remote/src.bin", "local_path": "out.pipe", "local_pipe": true}
	if text, _ := callTold(t, tr, context.Background(), downloadTool, args); !strings.HasPrefix(text, "The portal is open: ") {
		t.Fatalf("expected the portal ready, got %q", text)
	}
	shortWait(t, 300*time.Millisecond)
	returnsSoon(t, "the stream served whole", served)
	if text, _ := callTold(t, tr, context.Background(), downloadTool, args); !strings.HasPrefix(text, "The portal from "+
		"/remote/src.bin to out.pipe is open, and nothing came through yet.") {
		t.Errorf("expected the portal still open, nothing read, got %q", text)
	}
	read, _ := readPipe(t, filepath.Join(tr.dir, "out.pipe"), 0, nil)
	if data := received(t, read); !bytes.Equal(data, content) {
		t.Errorf("expected the file whole, got %d bytes", len(data))
	}
	shortWait(t, 20*time.Second)
	if text, isError := callTold(t, tr, context.Background(), downloadTool, args); isError ||
		!strings.HasPrefix(text, "Delivered /remote/src.bin into out.pipe (9.8 KiB): all of it was written") {
		t.Errorf("expected the portal done, got %v: %q", isError, text)
	}
	expectNothingLeft(t, tr.dir)
}

// TestLocalPipeCutBeforeCommand guards Q22, a stream cut before any command opened the pipe: the
// portal is still told ready, the cut unseen; a command arriving gets the beginning that came, then
// no end of its input, the portal broken.
func TestLocalPipeCutBeforeCommand(t *testing.T) {
	const size, sent = 20 << 10, 10 << 10
	content := bytes.Repeat([]byte("y"), sent)
	served := make(chan struct{})
	tr := localPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		defer close(served)
		fileHeaders(w, size)
		_, _ = w.Write(content)
		_ = http.NewResponseController(w).Flush()
		panic(http.ErrAbortHandler)
	})
	args := map[string]any{"remote_path": "/remote/src.bin", "local_path": "out.pipe", "local_pipe": true}
	if text, _ := callTold(t, tr, context.Background(), downloadTool, args); !strings.HasPrefix(text, "The portal is open: ") {
		t.Fatalf("expected the portal ready, got %q", text)
	}
	shortWait(t, 300*time.Millisecond)
	returnsSoon(t, "the stream served and cut", served)
	if text, _ := callTold(t, tr, context.Background(), downloadTool, args); !strings.HasPrefix(text, "The portal from "+
		"/remote/src.bin to out.pipe is open, and nothing came through yet.") {
		t.Errorf("expected the portal still open, the cut unseen, got %q", text)
	}
	c := openCommand(t, filepath.Join(tr.dir, "out.pipe"))
	if data := c.readN(t, sent); !bytes.Equal(data, content) {
		t.Fatal("expected the beginning that came")
	}
	waitUntil(t, "the portal broken", func() bool { return isBroken(onlyJob(t, tr)) })
	cause := "The copy was cut: unexpected EOF."
	expectBroken(t, tr, args, c, sent, size, cause)
	expectClosedAfterBroken(t, tr, args, c, sent, size, cause, "10 KiB of 20 KiB, which is not the whole stream")
}

// TestLocalPipeCancelOpening guards a cancel asked while ratd does not answer the opening: the
// request is cut at once, nothing being held on ratd's side for a file, the answer telling the
// portal closed before ratd answered, the pipe deleted.
func TestLocalPipeCancelOpening(t *testing.T) {
	asked, cut := make(chan struct{}), make(chan struct{})
	tr := localPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		close(asked)
		<-r.Context().Done()
		close(cut)
	})
	args := map[string]any{"remote_path": "/remote/src.bin", "local_path": "out.pipe", "local_pipe": true}
	dropped(t, tr, downloadTool, args)
	returnsSoon(t, "the request of the opening", asked)
	expectFIFO(t, filepath.Join(tr.dir, "out.pipe"))
	args["cancel"] = true
	answered := make(chan struct{})
	var text string
	var isError bool
	go func() {
		text, isError = callTold(t, tr, context.Background(), downloadTool, args)
		close(answered)
	}()
	returnsSoon(t, "the cancel", answered)
	if isError || text != "Closed the portal from /remote/src.bin to out.pipe before ratd answered its opening: the "+
		"pipe is deleted. No command had opened it." {
		t.Errorf("expected the opening closed, got %v: %q", isError, text)
	}
	returnsSoon(t, "the cut of the request", cut)
	expectNothingLeft(t, tr.dir)
}

// holdPumpAtOpening holds the pump of a local pipe of tr, which ran no job yet, before the open of
// its end: reached is closed once it got there, and release lets it open. Until the test ends at
// the latest: a pump still held would never leave.
func holdPumpAtOpening(t *testing.T, tr *transfers) (reached chan struct{}, release func()) {
	t.Helper()
	reached = make(chan struct{})
	held := make(chan struct{})
	release = sync.OnceFunc(func() { close(held) })
	tr.pumpOpening = func(string) {
		close(reached)
		// the release comes once the test saw the name of the pipe deleted, waited for with waitUntil
		// (conditionBound), with stepBound beyond it: a shorter bound lets the pump open its end
		// before the leave, which is the premise of every test holding it
		released(t, conditionBound+stepBound, "the test letting the pump open its end of the pipe", held)
	}
	t.Cleanup(release)
	return reached, release
}

// TestLocalPipeLeftBeforePumpOpens guards a portal left before its pump reached the open of its
// end: rat deletes the name of the pipe as it leaves, the pump then finds no pipe, and that is the
// leave, told by its cause, never a failure of the pipe: a cancel is the portal closed; ratd's
// refusal of an upload is told in its words; ratd ending a pipe into a pipe is told in its words,
// and not as a portal still open on its side. No command had opened the pipe, nothing is left.
func TestLocalPipeLeftBeforePumpOpens(t *testing.T) {
	// left waits for the name of the pipe to go, the pump held before its open, then lets it open
	left := func(t *testing.T, tr *transfers, name string, release func()) {
		t.Helper()
		waitUntil(t, "the name of the pipe deleted", func() bool {
			_, err := os.Lstat(filepath.Join(tr.dir, name))
			return errors.Is(err, fs.ErrNotExist)
		})
		release()
	}
	t.Run("a download canceled", func(t *testing.T) {
		content := bytes.Repeat([]byte("x"), 1000)
		tr := localPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
			fileHeaders(w, len(content))
			_, _ = w.Write(content)
		})
		reached, release := holdPumpAtOpening(t, tr)
		args := map[string]any{"remote_path": "/remote/src.bin", "local_path": "out.pipe", "local_pipe": true}
		if text, _ := callTold(t, tr, context.Background(), downloadTool, args); !strings.HasPrefix(text, "The portal is open: ") {
			t.Fatalf("expected the portal ready, got %q", text)
		}
		returnsSoon(t, "the pump about to open its end", reached)
		args["cancel"] = true
		answered := make(chan struct{})
		var text string
		var isError bool
		go func() {
			defer close(answered)
			text, isError = callTold(t, tr, context.Background(), downloadTool, args)
		}()
		left(t, tr, "out.pipe", release)
		returnsSoon(t, "the cancel", answered)
		if want := "Closed the portal from /remote/src.bin to out.pipe: the pipe is deleted. No command had opened " +
			"it."; isError || text != want {
			t.Errorf("expected the portal told closed, got %v: %q, expected %q", isError, text, want)
		}
		expectNothingLeft(t, tr.dir)
	})
	t.Run("an upload refused by ratd", func(t *testing.T) {
		refuse := make(chan struct{})
		tr := uploadPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusContinue)
			select {
			case <-refuse:
			case <-r.Context().Done():
				return
			}
			noSpace(w)
		})
		reached, release := holdPumpAtOpening(t, tr)
		openUploadPipe(t, tr, "/remote/dst.bin", nil)
		returnsSoon(t, "the pump about to open its end", reached)
		close(refuse)
		left(t, tr, "in.pipe", release)
		returnsSoon(t, "the upload", onlyJob(t, tr).done)
		text, isError := callTold(t, tr, context.Background(), uploadTool, uploadPipeArgs("/remote/dst.bin", nil))
		if !isError || !strings.HasPrefix(text, "Writing /remote/dst.bin failed: no space left on device.") ||
			!strings.Contains(text, " The pipe is deleted. No command had opened it.") ||
			strings.Contains(text, "Reading the pipe") {
			t.Errorf("expected ratd's refusal told, not a failure of the pipe, got %v: %q", isError, text)
		}
		expectNothingLeft(t, tr.dir)
	})
	t.Run("a pipe into a pipe ended by ratd", func(t *testing.T) {
		end := make(chan struct{})
		byRatd := "The portal at /remote/out.pipe was closed, as asked: its pipe is deleted."
		tr := uploadPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
			_ = http.NewResponseController(w).EnableFullDuplex()
			portalHeaders(w)
			_ = http.NewResponseController(w).Flush()
			select {
			case <-end:
			case <-r.Context().Done():
				return
			}
			w.Header().Set(connect.HeaderError, connect.EncodeError(byRatd))
		})
		reached, release := holdPumpAtOpening(t, tr)
		openPipeToPipe(t, tr, "/remote/out.pipe")
		returnsSoon(t, "the pump about to open its end", reached)
		close(end)
		left(t, tr, "in.pipe", release)
		returnsSoon(t, "the upload", onlyJob(t, tr).done)
		text, isError := soonTold(t, tr, pipeToPipeArgs("/remote/out.pipe", nil))
		if !isError || !strings.HasPrefix(text, "The portal from in.pipe to /remote/out.pipe ended after 0 B sent: "+
			byRatd+" The local pipe in.pipe is deleted. No command had opened it.") {
			t.Errorf("expected ratd's sentence told, not a failure of the pipe, got %v: %q", isError, text)
		}
		expectNothingLeft(t, tr.dir)
	})
}

// TestLocalPipeCommandBeforePumpOpens guards a command that opened the pipe of a portal while its
// pump had not opened its end yet, the portal then left: rat finds it as it leaves (P11), and tells
// what that command saw, never that no command had opened the pipe. A command reading a download
// sees the end of its input, after nothing written; the bytes a command wrote into an upload, let in
// by the leave itself, are told not read.
func TestLocalPipeCommandBeforePumpOpens(t *testing.T) {
	gone := func(t *testing.T, tr *transfers, name string) {
		t.Helper()
		waitUntil(t, "the name of the pipe deleted", func() bool {
			_, err := os.Lstat(filepath.Join(tr.dir, name))
			return errors.Is(err, fs.ErrNotExist)
		})
	}
	t.Run("a download canceled", func(t *testing.T) {
		content := bytes.Repeat([]byte("x"), 1000)
		tr := localPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
			fileHeaders(w, len(content))
			_, _ = w.Write(content)
		})
		reached, release := holdPumpAtOpening(t, tr)
		args := map[string]any{"remote_path": "/remote/src.bin", "local_path": "out.pipe", "local_pipe": true}
		if text, _ := callTold(t, tr, context.Background(), downloadTool, args); !strings.HasPrefix(text, "The portal is open: ") {
			t.Fatalf("expected the portal ready, got %q", text)
		}
		returnsSoon(t, "the pump about to open its end", reached)
		c := openCommand(t, filepath.Join(tr.dir, "out.pipe"))
		args["cancel"] = true
		answered := make(chan struct{})
		var text string
		var isError bool
		go func() {
			defer close(answered)
			text, isError = callTold(t, tr, context.Background(), downloadTool, args)
		}()
		gone(t, tr, "out.pipe")
		release()
		returnsSoon(t, "the cancel", answered)
		if want := "Closed the portal from /remote/src.bin to out.pipe: the pipe is deleted. A command still reading " +
			"it saw the end of its input after 0 B of "; isError || !strings.HasPrefix(text, want) {
			t.Errorf("expected the command told, got %v: %q, expected it to begin with %q", isError, text, want)
		}
		if state := c.state(); state != "end" {
			t.Errorf("expected the command to see the end of its input, got %s", state)
		}
		expectNothingLeft(t, tr.dir)
	})
	t.Run("an upload refused by ratd", func(t *testing.T) {
		refuse := make(chan struct{})
		tr := uploadPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusContinue)
			select {
			case <-refuse:
			case <-r.Context().Done():
				return
			}
			noSpace(w)
		})
		reached, release := holdPumpAtOpening(t, tr)
		openUploadPipe(t, tr, "/remote/dst.bin", nil)
		returnsSoon(t, "the pump about to open its end", reached)
		// the command waits in its open, no end of rat's opened, until the leave lets it in
		wrote := make(chan error, 1)
		go func() {
			w, err := os.OpenFile(filepath.Join(tr.dir, "in.pipe"), os.O_WRONLY, 0)
			if err == nil {
				_, err = w.Write([]byte("begin"))
				_ = w.Close()
			}
			wrote <- err
		}()
		close(refuse)
		gone(t, tr, "in.pipe")
		select {
		case err := <-wrote:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the command was never let in")
		}
		release()
		returnsSoon(t, "the upload", onlyJob(t, tr).done)
		text, isError := callTold(t, tr, context.Background(), uploadTool, uploadPipeArgs("/remote/dst.bin", nil))
		if !isError || !strings.HasPrefix(text, "Writing /remote/dst.bin failed: no space left on device.") ||
			!strings.Contains(text, " The pipe is deleted. The command writing into it gets a broken pipe at its "+
				"next write, after 0 B read from it.") {
			t.Errorf("expected ratd's refusal told, then the command, got %v: %q", isError, text)
		}
		expectNothingLeft(t, tr.dir)
	})
}

// TestLocalPipeCancelWaitingForRatd guards a cancel while a command reads the pipe and the link
// brings nothing more, the pump waiting in a read of the body: the cancel cuts that read, which is
// the close, not a portal broken. The answer tells the portal closed and what the command saw, the
// end of its input after the bytes written, which it gets.
func TestLocalPipeCancelWaitingForRatd(t *testing.T) {
	const size, k = 256 << 10, 100 << 10
	content := bytes.Repeat([]byte("z"), size)
	tr := localPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		fileHeaders(w, size)
		_, _ = w.Write(content[:k])
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	})
	args := map[string]any{"remote_path": "/remote/src.bin", "local_path": "out.pipe", "local_pipe": true}
	if text, _ := callTold(t, tr, context.Background(), downloadTool, args); !strings.HasPrefix(text, "The portal is open: ") {
		t.Fatalf("expected the portal ready, got %q", text)
	}
	c := openCommand(t, filepath.Join(tr.dir, "out.pipe"))
	if data := c.readN(t, k); !bytes.Equal(data, content[:k]) {
		t.Fatal("expected the beginning of the file")
	}
	waitUntil(t, "the pump waiting in a read of the body", func() bool {
		buf := make([]byte, 1<<20)
		for _, stack := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(stack, ".(*Pipe).PumpInto(") && strings.Contains(stack, "connect.(*Download).Read(") {
				return true
			}
		}
		return false
	})
	cancelArgs := map[string]any{"cancel": true}
	for key, value := range args {
		cancelArgs[key] = value
	}
	want := "Closed the portal from /remote/src.bin to out.pipe: the pipe is deleted. A command still reading it saw " +
		"the end of its input after 100 KiB of 256 KiB, which is not the whole stream"
	if text, isError := callTold(t, tr, context.Background(), downloadTool, cancelArgs); isError ||
		!strings.HasPrefix(text, want) || strings.Contains(text, "broken") {
		t.Errorf("expected the close told, not a portal broken, got %v: %q, expected it to begin with %q", isError,
			text, want)
	}
	waitUntil(t, "the end of the input of the command", func() bool { return c.state() == "end" })
	expectNothingLeft(t, tr.dir)
}

// TestLocalPipeLeftIsTold guards the one pipe a running rat leaves on disk: the directory of the
// pipe loses every bit at the instant between the mkfifo and the hold, so rat can neither hold the
// pipe it made, nor look at it to name it, nor remove it by its name — and what it could not remove
// is told, in the refusal the agent reads, with the path and the reason, and once in the log, with
// what each step failed with. Where the look taken in the seam reaches the pipe all the same the
// chmod denies nothing: the hold succeeds and the opening goes on to ratd, which is asserted instead.
func TestLocalPipeLeftIsTold(t *testing.T) {
	tt := startTransfers(t)
	held := filepath.Join(tt.local, "held")
	if err := os.Mkdir(held, 0o700); err != nil {
		t.Fatal(err)
	}
	allow := func() {
		if err := os.Chmod(held, 0o700); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(allow)
	// reaches is what this run can still do in that directory once the chmod has run, asked of the
	// kernel rather than read from a uid or a capability: a look of the pipe's path, the very call
	// the hold is about to make, in the same directory at the same instant (see denyAt in
	// internal/pipe). Written on the goroutine running the job, read once its answer is in.
	var reaches atomic.Bool
	pipe.Making = func(made string) {
		if err := os.Chmod(held, 0); err != nil {
			t.Error(err)
		}
		_, err := os.Lstat(made)
		reaches.Store(err == nil)
	}
	t.Cleanup(func() { pipe.Making = func(string) {} })
	remote := filepath.Join(tt.remote, "src.bin")
	randomFile(t, remote, 1<<10, 0o644)
	text, isError := tt.call(t, downloadTool, map[string]any{"remote_path": remote, "local_path": "held/out.pipe",
		"local_pipe": true})
	// the mode back before anything else: a look of the path needs it, the cleanup of the directory
	// needs it, and a second opening at that path would answer EACCES rather than "exists" without it
	allow()
	if reaches.Load() {
		if strings.Contains(text, "Making the pipe") {
			t.Fatalf("expected the pipe made and held, every mode being open to this run, got %q", text)
		}
		return
	}
	left := "Removing the pipe made at held/out.pipe failed: permission denied. Nothing removes it later: whatever " +
		"is at that path is removed by hand."
	if !isError || !strings.Contains(text, left) {
		t.Errorf("expected the opening refused telling %q, got %v: %q", left, isError, text)
	}
	path := filepath.Join(held, "out.pipe")
	warnings := 0
	for line := range strings.SplitSeq(tt.rat.logs.String(), "\n") {
		if !strings.Contains(line, "failed to delete the pipe of a portal") {
			continue
		}
		warnings++
		if !strings.Contains(line, "path="+path) || !strings.Contains(line, "hold=") ||
			!strings.Contains(line, "look=") || !strings.Contains(line, "error=") {
			t.Errorf("expected the path, the hold, the look and the removal in the warning, got %q", line)
		}
	}
	if warnings != 1 {
		t.Errorf("expected one warning for the opening, got %d:\n%s", warnings, tt.rat.logs)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode().Type() != fs.ModeNamedPipe {
		t.Errorf("expected the pipe still at %s, nothing of rat having removed it, got %v, %v", path, info, err)
	}
	if err := os.Remove(path); err != nil {
		t.Error(err)
	}
}

// TestLocalPipeLeftByIdentityIsTold guards the other pipe a running rat leaves on disk: the one it
// made and held, whose removal is what failed. The directory of the pipe keeps its search bit at
// the instant between the mkfifo and the hold and loses its write bit, so the hold succeeds and the
// portal opens, while every unlink in that directory is refused from then on. The cancel then asked
// reaches that pipe twice, leaving the pump and ending the job, and what was left is told once in
// the log — one warning and not two, naming the path and the reason the system gave — where nothing
// was told at all before: no refusal carries this state, the opening having succeeded. The pipe is
// still at its path.
//
// The outcome of the job tells it too, and says no pipe deleted: the sentence a pipe nothing could
// name is told by, word for word, once in that answer however many removals its ending made. Where
// the privilege of the run deletes in that directory all the same, the removals clear the path and
// there is nothing to tell: the answer then says the pipe deleted and says nothing of a removal,
// which is asserted instead.
func TestLocalPipeLeftByIdentityIsTold(t *testing.T) {
	tt := startTransfers(t)
	held := filepath.Join(tt.local, "held")
	if err := os.Mkdir(held, 0o700); err != nil {
		t.Fatal(err)
	}
	allow := func() {
		if err := os.Chmod(held, 0o700); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(allow)
	// The control is a name of that directory which is not the pipe's: its unlink is the call the
	// removal of the pipe is about to make, under the same mode, in the same directory, asked of
	// the kernel rather than read from a uid or a capability (see denyAt in internal/pipe). It
	// holds the reason that unlink was refused, empty where it was not: a run walking through the
	// mode deletes in that directory, and the removals then clear the path. Written on the
	// goroutine running the job, read once its cancel is answered.
	control := filepath.Join(held, "control")
	if err := os.WriteFile(control, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var refused atomic.Value
	pipe.Making = func(string) {
		// read and search, and no write: the hold of the pipe needs the search bit and is let
		// through, the unlink of a name in that directory needs the write bit and is refused
		if err := os.Chmod(held, 0o500); err != nil {
			t.Error(err)
		}
		reason := ""
		if err := unix.Unlink(control); err != nil {
			reason = err.Error()
		}
		refused.Store(reason)
	}
	t.Cleanup(func() { pipe.Making = func(string) {} })
	remote := filepath.Join(tt.remote, "src.bin")
	randomFile(t, remote, 1<<10, 0o644)
	args := map[string]any{"remote_path": remote, "local_path": "held/out.pipe", "local_pipe": true}
	tt.expect(t, downloadTool, args, false, "The portal is open: ")
	// the cancel leaves the pump of the portal and then ends the job, each removing that pipe: the
	// second of the pair touches no path, the first having cleared what was recorded of the name
	// (see Remove in internal/pipe)
	args["cancel"] = true
	// the outcome of the job, which the cancel waits for and answers with
	text, _ := tt.call(t, downloadTool, args)
	// the mode back before anything else: a look of the path, the cleanup of the directory and a
	// second portal at that path all need it
	allow()
	path := filepath.Join(held, "out.pipe")
	reason, _ := refused.Load().(string)
	warnings := 0
	for line := range strings.SplitSeq(tt.rat.logs.String(), "\n") {
		if !strings.Contains(line, "failed to delete the pipe of a portal") {
			continue
		}
		warnings++
		if !strings.Contains(line, "path="+path) || !strings.Contains(line, reason) {
			t.Errorf("expected the path and the reason %q in the warning, got %q", reason, line)
		}
	}
	if reason == "" {
		// the branch named: this test asserts either state and skips neither, so a verbose run
		// says which one it reached by this line alone
		t.Log("the mode of the directory denied this run no unlink: the removals of the pipe cleared its path")
		if warnings != 0 {
			t.Errorf("expected nothing told of a removal that cleared the path, got %d warnings:\n%s", warnings,
				tt.rat.logs)
		}
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("expected the name of the pipe cleared, got %v", err)
		}
		if !strings.Contains(text, "the pipe is deleted") || strings.Contains(text, "Removing the pipe made at") {
			t.Errorf("expected the job to tell the pipe deleted, the removals having cleared its path, got %q", text)
		}
		return
	}
	t.Logf("the mode of the directory denied the unlink of a name it holds: %s", reason)
	// the sentence of a removal that did not clear the path, from the reason this run was given
	// itself, naming the pipe as the call did: the path, that the removal failed, the reason, and
	// the hand that deals with whatever is there
	left := pipe.LeftText("held/out.pipe", errors.New(reason))
	if n := strings.Count(text, left); n != 1 {
		t.Errorf("expected the outcome of the job to carry %q once, the same pipe reached twice, got it %d times: %q",
			left, n, text)
	}
	if strings.Contains(text, "pipe is deleted") {
		t.Errorf("expected the outcome of the job to say no pipe deleted, its removal having left one, got %q", text)
	}
	if warnings != 1 {
		t.Errorf("expected one warning for the pipe the cancel could not delete, the same pipe reached twice, got "+
			"%d:\n%s", warnings, tt.rat.logs)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode().Type() != fs.ModeNamedPipe {
		t.Errorf("expected the pipe still at %s, the cancel having failed to remove it, got %v, %v", path, info, err)
	}
	if err := os.Remove(path); err != nil {
		t.Error(err)
	}
}

// TestLocalPipeMissingAtMakeTellsWhichWentMissing guards the two states behind one errno: making the
// pipe of a portal fails with nothing at a path, and that path is the directory of the pipe in one
// and the pipe's own name in the other. Where the mkfifo is what failed, the directory is missing,
// nothing was made, and the agent is told to make the directory. Where the mkfifo made the pipe and
// the hold a moment later found nothing — the seam removing the name in that one call — the
// directory is there and making it would fix nothing: the refusal names the pipe itself, says
// nothing was removed, and leaves the name with whatever is at it. Neither state depends on a
// privilege: the seam removes a name of the test's own directory.
func TestLocalPipeMissingAtMakeTellsWhichWentMissing(t *testing.T) {
	tt := startTransfers(t)
	remote := filepath.Join(tt.remote, "src.bin")
	randomFile(t, remote, 1<<10, 0o644)
	args := map[string]any{"remote_path": remote, "local_path": "missing/out.pipe", "local_pipe": true}
	text, isError := tt.call(t, downloadTool, args)
	if want := "Making the pipe missing/out.pipe failed: no such file or directory. Its directory must exist: none " +
		"is made for a pipe."; !isError || text != want {
		t.Errorf("expected the directory named as the cause, got %v: %q, expected %q", isError, text, want)
	}
	// the name of the pipe taken away inside the one call Make leaves between its mkfifo and the
	// hold, where the hold and the look after it both find nothing: the directory is there, the
	// mkfifo having needed it
	pipe.Making = func(made string) {
		if err := os.Remove(made); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { pipe.Making = func(string) {} })
	args["local_path"] = "out.pipe"
	text, isError = tt.call(t, downloadTool, args)
	if want := "Making the pipe out.pipe failed: no such file or directory. The pipe was made and its name was gone " +
		"before rat took hold of it: nothing was removed, and that name is left with whatever is at it. Call " +
		"download_file again."; !isError || text != want {
		t.Errorf("expected the pipe itself named as the cause, got %v: %q, expected %q", isError, text, want)
	}
	if _, err := os.Lstat(filepath.Join(tt.local, "out.pipe")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected nothing at the name of the pipe, rat having removed nothing, got %v", err)
	}
}

// TestPipeFromPipeDeliveredWithTheLocalPipeLeft guards the one answer of a portal from a remote pipe
// that says both pipes at once: the stream delivered whole. It tells what became of the local pipe
// and nothing of ratd's, which rat never sees the removal of — and where its own removal did not
// clear the path, the sentence that says deleted is the one that must not be said. The directory of
// the local pipe keeps its search bit at the instant between the mkfifo and the hold and loses its
// write bit, so the portal opens and every unlink in that directory is refused: the delivered answer
// then says the local pipe could not be deleted, and carries once the sentence of what was left.
// Where the privilege of the run deletes in that directory all the same, the removal clears the path
// and the same answer says the local pipe deleted and nothing of a removal, which is asserted
// instead.
func TestPipeFromPipeDeliveredWithTheLocalPipeLeft(t *testing.T) {
	const k = 64 << 10
	content := pipeFromPipeContent(k)
	tr := pipeFromPipeFake(t, func(w http.ResponseWriter, r *http.Request) {
		portalHeaders(w)
		_, _ = w.Write(content)
		_ = http.NewResponseController(w).Flush()
	}, noPortalThere, func() {})
	held := filepath.Join(tr.dir, "held")
	if err := os.Mkdir(held, 0o700); err != nil {
		t.Fatal(err)
	}
	allow := func() {
		if err := os.Chmod(held, 0o700); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(allow)
	// the control of TestLocalPipeLeftByIdentityIsTold: a name of that directory which is not the
	// pipe's, whose unlink is the call the removal is about to make, under the same mode, asked of
	// the kernel rather than read from a uid or a capability
	control := filepath.Join(held, "control")
	if err := os.WriteFile(control, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var refused atomic.Value
	pipe.Making = func(string) {
		if err := os.Chmod(held, 0o500); err != nil {
			t.Error(err)
		}
		reason := ""
		if err := unix.Unlink(control); err != nil {
			reason = err.Error()
		}
		refused.Store(reason)
	}
	t.Cleanup(func() { pipe.Making = func(string) {} })
	args := map[string]any{"remote_path": "/remote/in.pipe", "local_path": "held/out.pipe",
		"remote_pipe": true, "local_pipe": true}
	if text, _ := soonDownload(t, tr, args); !strings.HasPrefix(text, "The portal is open: ") {
		t.Fatalf("expected the portal ready, got %q", text)
	}
	read, _ := readPipe(t, filepath.Join(held, "out.pipe"), 0, nil)
	text, isError := callTold(t, tr, context.Background(), downloadTool, args)
	// the mode back before anything else: a look of the path and the cleanup of the directory need it
	allow()
	if data := received(t, read); !bytes.Equal(data, content) {
		t.Errorf("expected the stream whole and in order, got %d bytes", len(data))
	}
	delivered := "Delivered what was written into /remote/in.pipe into held/out.pipe (64 KiB): all of it was written " +
		"into the local pipe, and the command reading it saw the end of its input; the local pipe "
	reason, _ := refused.Load().(string)
	if reason == "" {
		// the branch named: this test asserts either state and skips neither, so a verbose run says
		// which one it reached by this line alone
		t.Log("the mode of the directory denied this run no unlink: the removal of the local pipe cleared its path")
		if want := delivered + "is deleted."; isError || !strings.HasPrefix(text, want) {
			t.Errorf("expected the local pipe told deleted, got %v: %q, expected %q", isError, text, want)
		}
		if strings.Contains(text, "Removing the pipe made at") {
			t.Errorf("expected nothing told of a removal that cleared the path, got %q", text)
		}
		return
	}
	t.Logf("the mode of the directory denied the unlink of a name it holds: %s", reason)
	if want := delivered + "could not be deleted."; isError || !strings.HasPrefix(text, want) {
		t.Errorf("expected the local pipe told left, got %v: %q, expected %q", isError, text, want)
	}
	left := pipe.LeftText("held/out.pipe", errors.New(reason))
	if n := strings.Count(text, left); n != 1 {
		t.Errorf("expected the delivered answer to carry %q once, got it %d times: %q", left, n, text)
	}
	if strings.Contains(text, "pipe is deleted") || strings.Contains(text, "both pipes are deleted") {
		t.Errorf("expected no pipe told deleted, the removal having left one, got %q", text)
	}
	path := filepath.Join(held, "out.pipe")
	if info, err := os.Lstat(path); err != nil || info.Mode().Type() != fs.ModeNamedPipe {
		t.Errorf("expected the local pipe still at %s, its removal having failed, got %v, %v", path, info, err)
	}
	if err := os.Remove(path); err != nil {
		t.Error(err)
	}
}
