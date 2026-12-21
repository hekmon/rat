package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Which call joins the job of another, and which server a cancel reaches when no job of rat answers
// for its paths.

// TestTransferJoinsOnlyTheSameEnds guards that a call joins the job of another call only when the
// two ask for the same transfer between the same ends: a portal does not join the plain copy of its
// paths, and a pipe at one end is not a pipe at the other. Each is refused instead, told which
// transfer holds the key and what it is, and nothing is made at the local path of the call refused.
// A retry that differs only in overwrite still joins, the options of a copy being the job's and not
// the caller's.
//
// Without it a portal call with a plain copy's paths is told that copy's progress and then its
// outcome, while no pipe is made anywhere: an agent is told its portal is under way, starts the
// command that reads or writes the pipe, and the command finds no pipe at the path the agent was
// given. A wrong action told as the right one, needing no race and no unusual file system.
func TestTransferJoinsOnlyTheSameEnds(t *testing.T) {
	shortWait(t, 300*time.Millisecond)
	bt := startBridgeTransfersTest(t, "one", "two")
	bt.stalling(t, "one")
	remote := filepath.Join(bt.servers["one"].remote, "src.bin")
	randomFile(t, remote, 1<<20, 0o644)
	plain := transferArgs("one", "out.bin", remote, nil)
	bt.expect(t, downloadTool, plain, false, "Still copying "+remote+" to out.bin")
	// the same paths and the same server, as a portal: another transfer, which does not join
	portal := transferArgs("one", "out.bin", remote, map[string]any{"local_pipe": true})
	bt.expect(t, downloadTool, portal, true, "A transfer to out.bin from "+remote+" on one is under way, as a copy of "+
		"files and not as a portal with a pipe on your machine: stop it with cancel, or let it end, then call again.")
	if info, err := os.Lstat(filepath.Join(bt.local, "out.bin")); err != nil || info.Mode()&fs.ModeNamedPipe != 0 {
		t.Errorf("expected no pipe made for the portal refused, got %v, %v", info, err)
	}
	// the same call with overwrite added: the copy it is, joined and told its progress
	bt.expect(t, downloadTool, transferArgs("one", "out.bin", remote, map[string]any{"overwrite": true}), false,
		"Still copying "+remote+" to out.bin")
	if got := bt.servers["one"].fake.count(); got != 1 {
		t.Errorf("expected the one transfer request of the copy, got %d", got)
	}
}

// TestCancelWithNoJobReachesTheServerItNames guards that a cancel whose paths match no job of this
// rat asks the server its call names, rather than being answered locally: ratd may still hold a
// portal at that remote path, known there by its path alone, and an agent coming back to a portal
// after a cut or a restart has no other way to close it.
func TestCancelWithNoJobReachesTheServerItNames(t *testing.T) {
	bt := startBridgeTransfersTest(t, "one", "two")
	remote := filepath.Join(bt.servers["two"].remote, "gone.pipe")
	bt.expect(t, downloadTool, transferArgs("two", "gone.bin", remote, map[string]any{"cancel": true}), false,
		"No transfer to gone.bin on two is under way: nothing to cancel.")
	// which server was reached, read from the certificate it was presented: a close asks an endpoint
	// of its own, which the fake of these tests does not serve and therefore does not count
	if got := bt.servers["two"].reached(); got != bt.servers["two"].ownCertificate(t) {
		t.Errorf("expected the server the call named to be asked, got %q", got)
	}
	if got := bt.servers["one"].reached(); got != "" {
		t.Errorf("expected no other server asked, got %q at one", got)
	}
}

// TestNothingToCancelNamesItsServer guards that the sentence telling an agent nothing is under way
// to cancel names the server the call named: a cancel at one local path reaching two servers is two
// questions, and an answer naming neither leaves the agent unable to tell which of the two it just
// got. The relay, whose calls name no server, is answered as before, its texts naming none.
func TestNothingToCancelNamesItsServer(t *testing.T) {
	bt := startBridgeTransfersTest(t, "one", "two")
	for _, name := range []string{"one", "two"} {
		remote := filepath.Join(bt.servers[name].remote, "none.pipe")
		bt.expect(t, downloadTool, transferArgs(name, "none.bin", remote, map[string]any{"cancel": true}), false,
			"No transfer to none.bin on "+name+" is under way: nothing to cancel.")
	}
	// an upload, whose destination is its remote path: named with its server all the same
	remote := filepath.Join(bt.servers["one"].remote, "none.bin")
	bt.expect(t, uploadTool, transferArgs("one", "none.bin", remote, map[string]any{"cancel": true}), false,
		"No transfer to "+remote+" on one is under way: nothing to cancel.")
	if _, err := os.Lstat(filepath.Join(bt.local, "none.bin")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected a cancel to touch nothing locally, got %v", err)
	}
}
