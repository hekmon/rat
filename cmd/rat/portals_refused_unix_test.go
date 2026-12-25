//go:build unix

package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// TestRealRatdCancelPathRefused guards a cancel finding no job at a remote path ratd refuses, a
// relative one: ratd holds no portal at a path it does not take, so the cancel tells that nothing
// is under way, with ratd's sentence and nothing after it.
//
// It asserts the whole answer, rather than the absence of the words one wording of such a clause
// uses: a clause saying that something could not be told, or that something may be left there,
// arrives at the end of this answer whatever words it is written in, and only an expectation of
// the whole answer sees it arrive. The cost is that ratd rewording its own refusal fails this
// test, a false alarm a reader settles at once — where a check for words that are gone from the
// tree passes for nothing, whatever the answer says.
func TestRealRatdCancelPathRefused(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-cancelpath")
	args := map[string]any{"local_path": "in.bin", "remote_path": "relative/in.bin", "cancel": true}
	want := "No transfer to relative/in.bin is under way: nothing to cancel. Path \"relative/in.bin\" is relative: " +
		"give an absolute path, or one starting with ~/ (list_windows shows the directories of your windows)."
	if text := tt.expect(t, uploadTool, args, false, want); text != want {
		t.Errorf("expected nothing told under way and ratd's refusal, nothing more, got %q", text)
	}
}

// TestRealRatdCancelFindsCutNotTold guards a cancel coming after a cut of an upload portal no call
// has told yet (Q20): it tells the cut, and of the machine of the terminals what rat knows of it,
// which is nothing — the clause pinned here, the outcomes it leaves open being pinned where a
// command really reads (see TestRealRatdPipeUploadLinkLost) — without "the cancel came too late",
// which would read as a cancel that missed a transfer still to be stopped; ratd is not asked, its
// pipe still there. The same cancel again, rat holding no job any more, closes it (Q18).
func TestRealRatdCancelFindsCutNotTold(t *testing.T) {
	tt := startRatdTransfers(t, "test-rat-cut-not-told")
	relay := startRelay(t, tt.addr)
	direct := tt.addr
	tt.addr = relay.listener.Addr().String()
	cut := inProcess(t, tt, tt.local)
	tt.addr = direct
	pipe := filepath.Join(tt.remote, "in.pipe")
	randomFile(t, filepath.Join(tt.local, "in.bin"), 64<<20, 0o644)
	args := map[string]any{"local_path": "in.bin", "remote_path": pipe, "remote_pipe": true}
	if text, isError := callTold(t, cut, context.Background(), uploadTool, args); isError {
		t.Fatalf("expected the portal open, got %q", text)
	}
	j := onlyJob(t, cut)
	relay.cut()
	returnsSoon(t, "the portal ending with the cut", j.done)
	args["cancel"] = true
	text, isError := callTold(t, cut, context.Background(), uploadTool, args)
	if !isError || !strings.Contains(text, "was cut") ||
		!strings.Contains(text, "From here rat sees nothing of the machine of the terminals") ||
		strings.Contains(text, "too late") {
		t.Errorf("expected the cut told, rat's ignorance of that machine with it, and no cancel come too late, got "+
			"error %v %q", isError, text)
	}
	expectFIFO(t, pipe)
	text, isError = callTold(t, cut, context.Background(), uploadTool, args)
	if isError || !strings.Contains(text, "Closed the portal at "+pipe) {
		t.Errorf("expected the portal closed by the same cancel again, got error %v %q", isError, text)
	}
	expectNoPipe(t, pipe)
}
