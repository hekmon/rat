//go:build unix

package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// What the two kinds of job whose claim nothing on disk shows leave in the registry when they end.
//
// A download's claim is visible there — the placeholder is at the destination and goes with it (see
// claims_test.go) — and the two others are not: a portal's claim is the pipe it made, which the
// portal deletes as it closes, and a plain upload's is a descriptor of its source, which the job
// closes itself. Nothing an agent is told shows either of them, and neither answers for its path
// once its file is gone or its descriptor closed, so an entry left behind refuses nothing today and
// is invisible from outside — until a file system hands the numbers of that file to the next file
// created, and it answers for a stranger. What they assert is therefore the registry itself, which
// a test holding the transfers can ask (see inProcess).
//
// They run on Unix alone because the transfers a test drives itself are built there (inProcess),
// not because a claim differs: an upload's is the same on every system.

// expectNoClaim fails the test unless tr holds no claim at all, what having ended being named.
func expectNoClaim(t *testing.T, tr *transfers, ended string) {
	t.Helper()
	tr.claimsMu.Lock()
	defer tr.claimsMu.Unlock()
	for job, c := range tr.claims {
		t.Errorf("%s: expected no claim left, %s still holds %s", ended, job.request.tool, c.path)
	}
}

// claimsHeld returns how many claims tr holds.
func claimsHeld(tr *transfers) int {
	tr.claimsMu.Lock()
	defer tr.claimsMu.Unlock()
	return len(tr.claims)
}

// TestPortalReleasesItsClaimWhenItCloses guards that the claim of a portal does not outlive it: the
// pipe it made is its claim while it is open, and the registry holds nothing of it once it is
// closed. The pipe is deleted with the portal, so the entry would answer for a file that no longer
// exists, under the numbers the next file created in that directory may be given.
func TestPortalReleasesItsClaimWhenItCloses(t *testing.T) {
	tt := startTransfers(t)
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "dst.bin")
	openUploadPipe(t, tr, remote, nil)
	if got := claimsHeld(tr); got != 1 {
		t.Fatalf("expected the open portal to hold its pipe, %d claims held", got)
	}
	text, isError := callTold(t, tr, context.Background(), uploadTool, uploadPipeArgs(remote,
		map[string]any{"cancel": true}))
	if isError || !strings.HasPrefix(text, "Closed the portal from in.pipe to "+remote) {
		t.Fatalf("expected the portal closed, got %v: %q", isError, text)
	}
	expectNoClaim(t, tr, "the portal closed")
}

// TestUploadReleasesItsClaimWhenItEnds guards that the claim of a plain upload does not outlive it:
// the file it reads is its claim while it copies, and the registry holds nothing of it once the
// copy is done. Its source is the agent's own file, which the upload leaves exactly where it was,
// so the entry would answer for a file that is still there — refusing nothing only because the
// descriptor it is asked of is closed, which is the job's own doing and not the registry's.
//
// The claim is read while the copy is under way as well as once it ended: an upload that never took
// one leaves nothing behind either, so a test asserting the end alone is green with the claim
// removed altogether. The hook of the fake runs as the request arrives, where the upload has opened
// its source and recorded it (see prepare) and no byte has been read yet.
func TestUploadReleasesItsClaimWhenItEnds(t *testing.T) {
	tt := startTransfers(t)
	tr := inProcess(t, tt, tt.local)
	source := filepath.Join(tt.local, "src.bin")
	randomFile(t, source, 1<<10, 0o644)
	remote := filepath.Join(tt.remote, "dst.bin")
	tt.fake.set(func(f *fakeTransfers) {
		f.meanwhile = func() {
			tr.claimsMu.Lock()
			defer tr.claimsMu.Unlock()
			if len(tr.claims) != 1 {
				t.Errorf("expected the upload under way to hold the file it reads, %d claims held", len(tr.claims))
				return
			}
			for _, c := range tr.claims {
				if !c.reads || c.path != source {
					t.Errorf("expected the claim of the upload on the file it reads, got reads %v at %s", c.reads,
						c.path)
				}
			}
		}
	})
	text, isError := callTold(t, tr, context.Background(), uploadTool, map[string]any{"local_path": "src.bin",
		"remote_path": remote})
	if isError || !strings.HasPrefix(text, "Uploaded src.bin to "+remote) {
		t.Fatalf("expected the copy done, got %v: %q", isError, text)
	}
	expectNoClaim(t, tr, "the copy done")
}

// claimOf returns the claim tr holds for j, nil if none.
func claimOf(tr *transfers, j *job) *claim {
	tr.claimsMu.Lock()
	defer tr.claimsMu.Unlock()
	return tr.claims[j]
}

// TestDownloadClaimDescriptorGoesWithIt guards that releasing a claim closes the descriptor holding
// its file, which is what keeps a job from leaving one behind for the life of the process. The
// claim of a download is taken while its body comes and is read here before it is placed, then
// asked again once the copy is done: a descriptor still open answers about the file it holds, the
// name it was at and the file removed from it making no difference, so the answer turning false is
// the close and nothing else.
func TestDownloadClaimDescriptorGoesWithIt(t *testing.T) {
	tt := startTransfers(t)
	tr := inProcess(t, tt, tt.local)
	remote := filepath.Join(tt.remote, "app.bin")
	randomFile(t, remote, 1<<10, 0o644)
	// the claim as the body came whole, before the copy is put in place, and the look of the
	// placeholder it holds, taken by the test itself: the hook runs on the job's goroutine, so what
	// it reads travels to the test on a channel of its own
	type taken struct {
		held        *claim
		placeholder fs.FileInfo
	}
	held := make(chan taken, 1)
	hook := downloaded
	downloaded = func(j *job) {
		info, err := os.Lstat(filepath.Join(tt.local, j.request.local))
		if err != nil {
			t.Error(err)
		}
		c := claimOf(tr, j)
		// while the claim is held, the descriptor answers for the file at its path: without this
		// the assertion made once the copy ended would hold of a descriptor that never answered
		if c != nil && c.pin != nil && info != nil && !c.pin.sameFile(info) {
			t.Error("expected the descriptor of the claim to answer for the placeholder at its path")
		}
		held <- taken{held: c, placeholder: info}
	}
	t.Cleanup(func() { downloaded = hook })
	text, isError := callTold(t, tr, context.Background(), downloadTool, map[string]any{"remote_path": remote,
		"local_path": "fresh.bin"})
	if isError || !strings.HasPrefix(text, "Downloaded "+remote+" to fresh.bin") {
		t.Fatalf("expected the copy done, got %v: %q", isError, text)
	}
	was := <-held
	switch {
	case was.held == nil:
		t.Fatal("expected the download to hold a claim while its body came")
	case was.held.pin == nil:
		t.Fatal("expected the placeholder of the download held open by a descriptor of its own")
	case was.placeholder == nil:
		t.Fatal("expected the placeholder of the download at its destination while its body came")
	}
	if was.held.pin.sameFile(was.placeholder) {
		t.Error("expected the descriptor of the claim closed with it, it still answers for its file")
	}
}

// TestDownloadClaimMeetsAPipeThatAppeared guards the fourth kind of file a download's claim may
// meet at its destination, the one it names by what it is: a named pipe, which an agent's own
// command may make there, or a rat that was killed may have left. It runs on Unix alone because a
// named pipe is a file only Unix makes, not because the sentence differs: the three other kinds are
// guarded wherever the tests run (see TestDownloadClaimMeetsWhatAppeared).
func TestDownloadClaimMeetsAPipeThatAppeared(t *testing.T) {
	tt := startTransfers(t)
	remote := filepath.Join(tt.remote, "app.bin")
	randomFile(t, remote, 1<<10, 0o644)
	local := filepath.Join(tt.local, "x.bin")
	tt.fake.set(func(f *fakeTransfers) { f.meanwhile = func() { makeFIFO(t, local) } })
	tt.expect(t, downloadTool, map[string]any{"remote_path": remote, "local_path": "x.bin"}, true,
		"x.bin appeared while "+remote+" was being asked for: what is there is not a regular file (a FIFO). "+
			"Nothing was copied and nothing there was touched: call download_file again.")
	expectFIFO(t, local)
	expectNoTemporary(t, tt.local)
}
