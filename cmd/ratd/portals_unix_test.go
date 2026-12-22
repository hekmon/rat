//go:build unix

package main

import (
	"context"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hekmon/rat/connect"
	"github.com/hekmon/rat/internal/pipe"
	"golang.org/x/sys/unix"
)

// TestPortalExistsNamesAPipeLeftBehind guards that the refusal of an opening at a path where
// something already is names every cause of a pipe being there, and not one. A pipe an opening
// could not remove sits at its path with no portal open on it — the opening gave its claim back
// before refusing — so an agent told of nothing but "the pipe of a portal still open, close it with
// cancel" would call a tool that reaches nothing. The sentence names that pipe too, and that a hand
// is what removes it. A FIFO put there is the same state for the opening whatever left it, which is
// why this needs neither the seam nor a privilege of its own.
func TestPortalExistsNamesAPipeLeftBehind(t *testing.T) {
	pt := startPortals(t)
	left := filepath.Join(pt.home, "left.pipe")
	if err := unix.Mkfifo(left, 0o600); err != nil {
		t.Fatal(err)
	}
	req := newDownload(t, pt.r.addr, left)
	req.Header.Set(connect.HeaderPipe, "true")
	// bounded: an opening that is not refused waits for a command
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, body, err := sendTransfer(pt.alice, req.WithContext(ctx))
	expectRefused(t, "a pipe at the path", resp, body, err, http.StatusConflict,
		left+" exists: a portal makes its pipe itself, at a path where nothing is. If it is the pipe of a portal "+
			"still open, close it with cancel. A pipe an opening could not remove is left behind too, and removed "+
			"by hand.")
	if info, err := os.Lstat(left); err != nil || info.Mode().Type() != fs.ModeNamedPipe {
		t.Errorf("expected the pipe kept, ratd touching nothing there, got %v, %v", info, err)
	}
}

// TestPortalPipeLeftIsTold guards the one pipe a running ratd leaves on disk: the directory of the
// pipe loses every bit at the instant between the mkfifo and the hold, so ratd can neither hold the
// pipe it made, nor look at it to name it, nor remove it by its name — and what it could not remove
// is told, in the refusal the agent reads, with the path and the reason, and once in the journal,
// with what each step failed with. The refusal tells the making of the pipe failing, the mkfifo
// having written that path, and never a path that could not be written. No portal is held at that
// path. Where the look taken in the seam reaches the pipe all the same the chmod denies nothing:
// the hold succeeds, the opening succeeds, and there is nothing left to tell, which is asserted
// instead.
func TestPortalPipeLeftIsTold(t *testing.T) {
	pt := startPortals(t)
	held := filepath.Join(pt.home, "held")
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
	// reaches is what this run can still do in that directory once the chmod has run, asked of the
	// kernel rather than read from a uid or a capability: a look of the pipe's path, the very call
	// the hold is about to make, in the same directory at the same instant (see denyAt in
	// internal/pipe). Written on the goroutine serving the opening, read once its answer is in.
	var reaches atomic.Bool
	pipe.Making = func(made string) {
		if err := os.Chmod(held, 0); err != nil {
			t.Error(err)
		}
		_, err := os.Lstat(made)
		reaches.Store(err == nil)
	}
	t.Cleanup(func() { pipe.Making = func(string) {} })
	resp, cancel := pt.open(t, pt.alice, path)
	// the mode back before anything else: a look of the path needs it, the cleanup of the directory
	// needs it, and a second opening at that path would answer EACCES rather than "exists" without it
	allow()
	if reaches.Load() {
		// the branch named: this test asserts either state and skips neither, so a verbose run
		// says which one it reached by this line alone
		t.Log("the mode of the directory denied nothing: the look taken in the seam reached the pipe")
		if resp.StatusCode != http.StatusOK || pt.portalAt(path) == nil {
			t.Fatalf("expected the portal open, every mode being open to this run, got %s", resp.Status)
		}
		cancel()
		return
	}
	t.Log("the mode of the directory denied the look taken in the seam: nothing could name the pipe")
	body, err := readBody(t, resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	// The whole refusal, both halves of it: the mkfifo wrote the path, so what failed is told as
	// the making of the pipe failing, with the reason the system gave, and never as a path ratd
	// could not write — a pipe it has just written sits there — and what the removal could not
	// clear is told after it.
	refusal := "Making the pipe " + path + " failed: permission denied. Removing the pipe made at " + path +
		" failed: permission denied. Nothing removes it later: whatever is at that path is removed by hand."
	if resp.StatusCode == http.StatusOK || strings.TrimSpace(string(body)) != refusal {
		t.Errorf("expected the opening refused telling %q, got %s: %q", refusal, resp.Status, body)
	}
	warnings := 0
	for line := range strings.SplitSeq(pt.r.logs.String(), "\n") {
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
		t.Errorf("expected one warning for the opening, got %d:\n%s", warnings, pt.r.logs)
	}
	if held := pt.portalAt(path); held != nil {
		t.Errorf("expected no portal held at %s", path)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode().Type() != fs.ModeNamedPipe {
		t.Errorf("expected the pipe still at %s, nothing of ratd having removed it, got %v, %v", path, info, err)
	}
	if err := os.Remove(path); err != nil {
		t.Error(err)
	}
}
