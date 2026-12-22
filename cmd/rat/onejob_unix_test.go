//go:build unix

package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// One file, one job: every kind of job against every other, at one local path, and what each is
// told. The kinds are four, by the tool and by whether the local end is a pipe, which makes sixteen
// ordered pairs with a kind against itself included. A job whose remote end alone is a pipe claims
// its local path exactly as the plain job of the same tool does, and is counted as that plain kind.

// jobKind is one of the four kinds of job, for a test that takes them in pairs.
type jobKind struct {
	name string
	tool string
	// localPipe makes the local end a pipe rat makes, which is what tells a portal from a copy here
	localPipe bool
	// needsFile tells that the kind reads its local path and therefore needs a file there: a plain
	// upload, whose source it is
	needsFile bool
}

var jobKinds = []jobKind{
	{name: "a copy up", tool: uploadTool, needsFile: true},
	{name: "a copy down", tool: downloadTool},
	{name: "a portal up", tool: uploadTool, localPipe: true},
	{name: "a portal down", tool: downloadTool, localPipe: true},
}

// args returns the call of the kind on server, between local and remote.
func (k jobKind) args(server, local, remote string) map[string]any {
	more := map[string]any{}
	if k.localPipe {
		more["local_pipe"] = true
	}
	return transferArgs(server, local, remote, more)
}

// held returns the sentence a job of this kind, under way between local and remote on server, gives
// a job of any kind arriving at the same local path: which call holds the file, what it copies
// between and where, so that the agent knows which of its own calls to wait for or to cancel.
func (k jobKind) held(server, local, remote string) string {
	switch {
	case k.localPipe && k.tool == uploadTool:
		return fmt.Sprintf("%s is already the pipe of the portal from %s to %s on %s: close that portal with cancel, "+
			"or give another local_path.", local, local, remote, server)
	case k.localPipe:
		return fmt.Sprintf("%s is already the pipe of the portal from %s to %s on %s: close that portal with cancel, "+
			"or give another local_path.", local, remote, local, server)
	case k.tool == uploadTool:
		// its source is read and not held: nothing says the file is rat's or should be removed
		return fmt.Sprintf("A copy of %s to %s on %s is reading %s: wait for it with its paths and that server, or "+
			"stop it with cancel.", local, remote, server, local)
	default:
		return fmt.Sprintf("A transfer to %s from %s on %s is under way: wait for it with its paths and that server, "+
			"or stop it with cancel.", local, remote, server)
	}
}

// TestOneFileOneJobAcrossKinds guards that a job whose local path names the file a live job of this
// rat holds is refused and not served alongside it, whatever the two kinds and whichever arrived
// first: the arriving call is told which call holds the file, its server and its remote path among
// them, and its own server is never asked, so no byte is paid for a copy that will not land. The
// one pair left served is two copies reading one local file, which is two uploads of that file to
// two servers and must both arrive: reading is not holding.
//
// Four of the sixteen pairs are refused today by the disk or by an accident of ordering, with
// sentences that describe the file and not the job; two are served alongside their holder and lose
// the bytes of whichever loses the race — measured: a download of 1 MiB paid for in full and then
// told "out.bin is not a regular file (a FIFO)" about the pipe its own other call made.
func TestOneFileOneJobAcrossKinds(t *testing.T) {
	for _, holder := range jobKinds {
		for _, arriving := range jobKinds {
			t.Run(holder.name+" then "+arriving.name, func(t *testing.T) {
				shortWait(t, time.Second)
				bt := startBridgeTransfersTest(t, "one", "two")
				local := "shared.bin"
				heldRemote := filepath.Join(bt.servers["one"].remote, "held.bin")
				// what the arriving job asks of its own server: a file to read for a copy down or a
				// portal down, a name to write for a copy up, which its server refuses if it exists
				otherRemote := filepath.Join(bt.servers["two"].remote, "other.bin")
				if arriving.tool == downloadTool {
					randomFile(t, otherRemote, 1<<10, 0o644)
				}
				if holder.needsFile {
					// the source a copy up reads; every other kind takes a path where nothing is, and
					// what the arriving job then meets at it is the claim of the holder
					randomFile(t, filepath.Join(bt.local, local), 1<<20, 0o644)
				}
				if holder.tool == downloadTool {
					randomFile(t, heldRemote, 1<<20, 0o644)
				}
				// the fake of one stalls after its first chunk, which keeps a copy under way; a portal
				// is under way from the moment it is open, no command being at its pipe
				bt.stalling(t, "one")
				opened := "Still copying "
				if holder.localPipe {
					opened = "The portal is open: "
				}
				bt.expect(t, holder.tool, holder.args("one", local, heldRemote), false, opened)
				args := arriving.args("two", local, otherRemote)
				if holder.needsFile && arriving.needsFile {
					// two copies reading one file: both arrive, the second asking its own server for
					// itself rather than being told about the first
					if _, isError := bt.call(t, arriving.tool, args); isError {
						t.Error("expected two copies reading one local file both served")
					}
					if got := bt.servers["two"].fake.count(); got != 1 {
						t.Errorf("expected the second copy to ask its own server, got %d requests", got)
					}
					return
				}
				want := holder.held("one", local, heldRemote)
				if holder.tool == downloadTool && arriving.tool == downloadTool {
					// a download is keyed by its local path alone, so these two share a key: the
					// string half of the lookup answers under the lock of the jobs, before anything
					// on disk is looked at, and names the transfer that holds the path
					want = transferHeldText(transferRequest{tool: downloadTool, server: "one", local: local,
						remote: heldRemote}, "")
				}
				if text, isError := bt.call(t, arriving.tool, args); !isError || text != want {
					t.Errorf("expected %q, got %v: %q", want, isError, text)
				}
				if got := bt.servers["two"].fake.count(); got != 0 {
					t.Errorf("expected the refused job to ask nothing of its server, got %d requests", got)
				}
			})
		}
	}
}

// TestPortalPathHeldSentenceNamesTheHolder guards the one sentence of rat that tells an agent to
// delete something: told only where nothing of this rat holds or reads the path, and replaced by
// the call that does where something of it does. Three states reach it here — a pipe no job of this
// rat made, the source file of a copy up under way, and the pipe of a live portal reached under
// another spelling — and only the first is told to remove anything by hand.
//
// Its advice is what makes this a guarantee and not a wording: "removed by hand", followed, deletes
// the file rat is sending at that moment, or the name of a live portal of the agent's own session.
func TestPortalPathHeldSentenceNamesTheHolder(t *testing.T) {
	shortWait(t, time.Second)
	bt := startBridgeTransfersTest(t, "one", "two")
	remote := filepath.Join(bt.servers["one"].remote, "dst.bin")
	other := filepath.Join(bt.servers["two"].remote, "src.bin")
	randomFile(t, other, 1<<10, 0o644)
	// a pipe no job of this rat made, as a rat that was killed leaves one: told what rat does and
	// does not do, which is what the agent needs in order to decide
	left := "left.pipe"
	makeFIFO(t, filepath.Join(bt.local, left))
	bt.expect(t, uploadTool, transferArgs("one", left, remote, map[string]any{"local_pipe": true}), true,
		left+" exists: rat makes the pipe of a portal itself, at a path where nothing is, and touched nothing there. "+
			"A pipe left there by a rat that was killed is removed by hand.")
	expectFIFO(t, filepath.Join(bt.local, left))
	// the source of a copy up under way: the same branch, reached by a file rat is reading, which
	// the advice above would have the agent delete
	source := "source.bin"
	randomFile(t, filepath.Join(bt.local, source), 1<<20, 0o644)
	bt.stalling(t, "one")
	bt.expect(t, uploadTool, transferArgs("one", source, remote, nil), false, "Still copying ")
	expectNoAdvice(t, bt.expect(t, downloadTool, transferArgs("two", source, other,
		map[string]any{"local_pipe": true}), true, "A copy of "+source+" to "+remote+" on one is reading "+source+
		": wait for it with its paths and that server, or stop it with cancel."))
	// the pipe of a live portal of this rat, reached under another spelling: the keys of the jobs
	// are strings and miss it, and the mkfifo is what finds it. The spelling is a route through a
	// symbolic link among the directories (see routeToOneFile), which reaches one file wherever
	// these tests run: under a case or a normalisation spelling, two names of one file on some file
	// systems and two files on others, this state would go undriven on the file systems that keep
	// them apart, the very sentence it is here for never reached.
	held, reached := routeToOneFile(t, bt.local, "open.pipe")
	bt.expect(t, downloadTool, transferArgs("two", held, other, map[string]any{"local_pipe": true}), false,
		"The portal is open: ")
	// its remote path is its own: the copy up still under way on one holds the key of that server
	// and that remote path, which would answer before anything on disk is looked at
	expectNoAdvice(t, bt.expect(t, uploadTool, transferArgs("one", reached,
		filepath.Join(bt.servers["one"].remote, "into.bin"), map[string]any{"local_pipe": true}), true,
		held+" is already the pipe of the portal from "+other+" to "+held+" on two, and "+reached+" is that pipe: "+
			"close that portal with cancel, or give another local_path."))
	expectFIFO(t, filepath.Join(bt.local, held))
}

// expectNoAdvice fails the test if text tells the agent to remove something by hand: the advice is
// true of a pipe nothing of this rat holds and destroys an agent's own data anywhere else.
func expectNoAdvice(t *testing.T, text string) {
	t.Helper()
	if strings.Contains(text, "removed by hand") {
		t.Errorf("expected nothing told to be removed by hand, got %q", text)
	}
}

// TestRefusalTrueOfWhatHoldsThePath guards that what a refusal says is true of the state that
// produced it: the same file at the same path is described when nothing of this rat is behind it
// and attributed to the job behind it when one is. The file here is the source of a copy up, a
// regular file, which checkLocal would wave through for a download with overwrite and refuse
// without it — two sentences about a file rat itself is reading at that moment, neither saying so.
func TestRefusalTrueOfWhatHoldsThePath(t *testing.T) {
	shortWait(t, time.Second)
	bt := startBridgeTransfersTest(t, "one", "two")
	local := "source.bin"
	randomFile(t, filepath.Join(bt.local, local), 1<<20, 0o644)
	remote := filepath.Join(bt.servers["two"].remote, "copy.bin")
	// nothing of this rat holds or reads it: the file is described, as it always was
	bt.expect(t, downloadTool, transferArgs("two", local, remote, nil), true,
		local+" exists: set overwrite to replace it.")
	// a copy up of that file under way: both calls are answered about the copy, whatever overwrite
	// says, overwrite being about a file nobody told the agent rat was reading
	bt.stalling(t, "one")
	held := filepath.Join(bt.servers["one"].remote, "held.bin")
	bt.expect(t, uploadTool, transferArgs("one", local, held, nil), false, "Still copying ")
	reading := "A copy of " + local + " to " + held + " on one is reading " + local + ": wait for it with its paths " +
		"and that server, or stop it with cancel."
	for _, more := range []map[string]any{nil, {"overwrite": true}} {
		if text, isError := bt.call(t, downloadTool, transferArgs("two", local, remote, more)); !isError ||
			text != reading {
			t.Errorf("%v: expected %q, got %v: %q", more, reading, isError, text)
		}
	}
	if got := bt.servers["two"].fake.count(); got != 0 {
		t.Errorf("expected the refused downloads to ask nothing of two, got %d requests", got)
	}
}

// makeFIFO makes a named pipe at path, as a rat that was killed leaves one behind.
func makeFIFO(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestPortalJoinedOnlyByItsOwnEnds guards the other order and the other difference: a plain copy
// does not join the portal of its paths, and a portal with a pipe at each end is not the portal
// with one, each refused with what the job under way is. The pipe of the portal holding the key is
// left untouched, a refusal touching nothing.
func TestPortalJoinedOnlyByItsOwnEnds(t *testing.T) {
	shortWait(t, time.Second)
	bt := startBridgeTransfersTest(t, "one", "two")
	remote := filepath.Join(bt.servers["one"].remote, "dst.bin")
	portal := transferArgs("one", "in.pipe", remote, map[string]any{"local_pipe": true})
	bt.expect(t, uploadTool, portal, false, "The portal is open: ")
	expectFIFO(t, filepath.Join(bt.local, "in.pipe"))
	// the plain copy of the same paths on the same server: the source of an upload is its local
	// path, so the two share their key and their copy, and differ only in their ends
	bt.expect(t, uploadTool, transferArgs("one", "in.pipe", remote, nil), true, "A transfer to "+remote+" from in.pipe "+
		"on one is under way, as a portal with a pipe on your machine and not as a copy of files: stop it with "+
		"cancel, or let it end, then call again.")
	// a pipe at each end, where the portal under way has one on this machine alone
	bt.expect(t, uploadTool, transferArgs("one", "in.pipe", remote, map[string]any{"local_pipe": true,
		"remote_pipe": true}), true, "A transfer to "+remote+" from in.pipe on one is under way, as a portal with a "+
		"pipe on your machine and not as a portal with a pipe at each end: stop it with cancel, or let it end, then "+
		"call again.")
	expectFIFO(t, filepath.Join(bt.local, "in.pipe"))
}
