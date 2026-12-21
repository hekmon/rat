//go:build unix

package main

import (
	"context"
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
func TestUploadReleasesItsClaimWhenItEnds(t *testing.T) {
	tt := startTransfers(t)
	tr := inProcess(t, tt, tt.local)
	randomFile(t, filepath.Join(tt.local, "src.bin"), 1<<10, 0o644)
	remote := filepath.Join(tt.remote, "dst.bin")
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
	// the claim as the body came whole, before the copy is put in place: the hook runs on the job's
	// goroutine, so what it reads travels to the test on a channel of its own
	taken := make(chan *claim, 1)
	hook := downloaded
	downloaded = func(j *job) { taken <- claimOf(tr, j) }
	t.Cleanup(func() { downloaded = hook })
	text, isError := callTold(t, tr, context.Background(), downloadTool, map[string]any{"remote_path": remote,
		"local_path": "fresh.bin"})
	if isError || !strings.HasPrefix(text, "Downloaded "+remote+" to fresh.bin") {
		t.Fatalf("expected the copy done, got %v: %q", isError, text)
	}
	held := <-taken
	switch {
	case held == nil:
		t.Fatal("expected the download to hold a claim while its body came")
	case held.pin == nil:
		t.Fatal("expected the placeholder of the download held open by a descriptor of its own")
	}
	if held.pin.sameFile(held.info) {
		t.Error("expected the descriptor of the claim closed with it, it still answers for its file")
	}
}
