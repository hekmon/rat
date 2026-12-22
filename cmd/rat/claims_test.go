package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hekmon/rat/connect"
)

// What a download holds at its destination while it copies, and what it leaves there when it ends.

// freeAtPlacing makes every download of a test that found its destination free reach place with
// nothing of its own there, as a download did before it took its destination at the start of its
// copy: the hook called once the body is whole, before the file is put in place, removes the
// placeholder that download holds. It is what keeps the tests of place's own branches — the link,
// its errnos, a reply lost — exercising them, where a claim at the final name would have place
// recognise and replace it, leaving those tests green while reaching none of their code.
//
// A download with overwrite is left alone: its claim is the file it replaces, the agent's own, and
// place reaches it through the branch that replaces a file found.
//
// dir is read when the hook runs rather than when it is set, the hook going up before rat starts
// (cleanups run in reverse order) and the transfers directory being known only after.
func freeAtPlacing(t *testing.T, dir *string) {
	t.Helper()
	hook := downloaded
	downloaded = func(j *job) {
		if j.request.overwrite {
			return
		}
		if err := os.Remove(filepath.Join(*dir, j.request.local)); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { downloaded = hook })
}

// expectGone fails the test unless nothing is at path, which os.Lstat answers for a name that holds
// nothing at all, a symbolic link leading nowhere included.
func expectGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("expected nothing at %s, got %v", path, err)
	}
}

// TestDownloadClaimsItsDestinationBeforeItsBody guards that a download holds its destination from
// before the first byte of its body: while the copy runs, the final name is taken by a file that is
// not the copy and is not a regular file, so that the file system can answer for it, and the
// temporary file is beside it, still the only thing the bytes go into. It guards as well that
// checkLocal refuses what is there, which is what makes another job meet it rather than read it or
// replace it.
//
// Without it nothing at all exists at a download's destination until its last byte — measured: the
// directory holds only the temporary file — so two names of one file are two jobs for the whole
// copy, and the file system, the one thing that can tell two names of one file apart, has nothing
// to be asked about.
func TestDownloadClaimsItsDestinationBeforeItsBody(t *testing.T) {
	shortWait(t, 300*time.Millisecond)
	tt := startTransfers(t)
	stall := make(chan struct{})
	release := sync.OnceFunc(func() { close(stall) })
	t.Cleanup(release)
	tt.fake.set(func(f *fakeTransfers) { f.stall = stall })
	remote := filepath.Join(tt.remote, "big.bin")
	content := randomFile(t, remote, 1<<20, 0o644)
	args := map[string]any{"remote_path": remote, "local_path": "big.bin"}
	tt.expect(t, downloadTool, args, false, "Still copying "+remote+" to big.bin")
	claimed := filepath.Join(tt.local, "big.bin")
	info, err := os.Lstat(claimed)
	if err != nil {
		t.Fatalf("expected the destination held while the copy runs, got %v", err)
	}
	if info.Mode().IsRegular() {
		t.Error("expected what holds the destination not to be a regular file: an upload would read it as the copy")
	}
	// the bytes still go into the temporary file alone: what holds the name is not the copy
	found := false
	entries, err := os.ReadDir(tt.local)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		found = found || strings.Contains(entry.Name(), ".rat-")
	}
	if !found {
		t.Errorf("expected the temporary file of the copy beside the name it holds, got %v", entries)
	}
	// what checkLocal says of it is what another job of this rat meets only when nothing live holds
	// the path: here the claim answers first, and the sentence names the job (see
	// TestOneFileOneJobAcrossKinds)
	tr := &transfers{dir: tt.local}
	if refused := tr.checkLocal("big.bin", info, transferRequest{tool: uploadTool}); refused == "" {
		t.Error("expected checkLocal to refuse what holds a download's destination")
	}
	release()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if text, _ := tt.call(t, downloadTool, args); !strings.HasPrefix(text, "Still copying") {
			break
		}
	}
	expectContent(t, claimed, content, 0o644&^umask())
	expectNoTemporary(t, tt.local)
}

// TestDownloadReleasesItsClaimOnEveryEnding guards that a download that does not finish leaves its
// destination exactly as it found it, whichever way its body ended: cut, failed by ratd, or
// canceled. Nothing is left at the final name, so the sentence each of those endings tells — that
// the destination is as it was — is true, and the next call finds a free name rather than a
// leftover of rat's that nothing on disk explains.
//
// A download refused once its claim was recorded ends the same way, the release of every ending
// being what lets that claim go (see takeClaim), and is guarded where the refusals themselves are:
// nothing at the name after a look of the claim that failed (TestDownloadClaimLookFailures), and
// the file that took the name left as it was (TestDownloadClaimRefusesAFileThatTookItsName).
func TestDownloadReleasesItsClaimOnEveryEnding(t *testing.T) {
	shortWait(t, 300*time.Millisecond)
	tt := startTransfers(t)
	remote := filepath.Join(tt.remote, "app.bin")
	randomFile(t, remote, 100<<10, 0o644)
	args := map[string]any{"remote_path": remote, "local_path": "end.bin"}
	// cut midway
	tt.fake.set(func(f *fakeTransfers) { f.cut = true })
	tt.expect(t, downloadTool, args, true, "The copy of "+remote+" to end.bin was cut: unexpected EOF. end.bin is as "+
		"it was.")
	expectGone(t, filepath.Join(tt.local, "end.bin"))
	// failed by the trailer of ratd, the body whole
	failure := remote + " changed while it was read: it may still be written. Download it again once it is complete."
	tt.fake.set(func(f *fakeTransfers) { f.cut, f.failWith = false, failure })
	tt.expect(t, downloadTool, args, true, failure)
	expectGone(t, filepath.Join(tt.local, "end.bin"))
	// canceled once the file came whole, the last moment a cancel is in time
	tt.fake.set(func(f *fakeTransfers) { f.failWith = "" })
	hook := downloaded
	downloaded = func(j *job) { j.askCancel() }
	tt.expect(t, downloadTool, args, false, "Canceled the copy of "+remote+" to end.bin after 100 KiB of 100 KiB: "+
		"end.bin is as it was.")
	downloaded = hook
	expectGone(t, filepath.Join(tt.local, "end.bin"))
	expectNoTemporary(t, tt.local)
}

// TestDownloadPlacesOverItsOwnClaim guards that a download to a name that was free is told created,
// keeps the permission bits of the remote file minus the umask, and carries neither the sentence
// about permissions kept nor the note about special bits: what place finds at the name is this
// download's own claim, which it recognises and replaces, rather than a file it must report
// replacing.
//
// Told nothing of its own claim, place would refuse it as what it is — a file of no kind a transfer
// copies — and every plain download would fail; told of it but reporting it as a file found, every
// fresh download would say it replaced something and carry a permissions sentence about bits that
// came from nowhere the agent can see.
func TestDownloadPlacesOverItsOwnClaim(t *testing.T) {
	tt := startTransfers(t)
	remote := filepath.Join(tt.remote, "app.bin")
	content := randomFile(t, remote, 1<<10, 0o750)
	text := tt.expect(t, downloadTool, map[string]any{"remote_path": remote, "local_path": "fresh.bin"}, false,
		"Downloaded "+remote+" to fresh.bin (1 KiB): created.")
	if text != "Downloaded "+remote+" to fresh.bin (1 KiB): created." {
		t.Errorf("expected nothing told of a file replaced, got %q", text)
	}
	expectContent(t, filepath.Join(tt.local, "fresh.bin"), content, 0o750&^umask())
	// a file already there, with overwrite: the claim is that file, and what is told of it is what
	// a file found deserves
	other := filepath.Join(tt.remote, "other.bin")
	second := randomFile(t, other, 1<<10, 0o644)
	tt.expect(t, downloadTool, map[string]any{"remote_path": other, "local_path": "fresh.bin", "overwrite": true},
		false, "Downloaded "+other+" to fresh.bin (1 KiB): replaced. It kept its permissions ("+
			connect.FormatMode(0o750&^umask())+"), not those of the remote file (0644).")
	expectContent(t, filepath.Join(tt.local, "fresh.bin"), second, 0o750&^umask())
	expectNoTemporary(t, tt.local)
}

// TestDownloadClaimLeftByAKilledRatIsMetLikeAnyFile guards what an agent is told of a claim no live
// job holds — the one a rat that was killed leaves at the destination of every download that was
// under way: what the file is, and nothing about rat having made it, nor about removing it being
// safe. Nothing on disk tells a live claim from an abandoned one, and under one transfers directory
// shared by two rats the live one may be the other rat's, so a sentence saying it is safe to remove
// would be told in exactly the case where it is false.
func TestDownloadClaimLeftByAKilledRatIsMetLikeAnyFile(t *testing.T) {
	tt := startTransfers(t)
	remote := filepath.Join(tt.remote, "app.bin")
	randomFile(t, remote, 1<<10, 0o644)
	// the claim of a download this rat never ran, as a killed one leaves it
	left := filepath.Join(tt.local, "left.bin")
	if err := os.Symlink(claimTarget(left), left); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{downloadTool, uploadTool} {
		text := tt.expect(t, tool, map[string]any{"remote_path": remote, "local_path": "left.bin",
			"overwrite": true}, true, "left.bin is a symbolic link, which transfers do not follow.")
		if strings.Contains(text, "rat") || strings.Contains(text, "remove") {
			t.Errorf("%s: expected nothing said of rat nor of removing it, got %q", tool, text)
		}
	}
	// still there: refused is refused, and what to do with it is the agent's
	if _, err := os.Lstat(left); err != nil {
		t.Errorf("expected the file left alone, got %v", err)
	}
}

// TestDownloadWithoutAPlaceholder guards a download into a directory of a file system that holds no
// placeholder, which FAT is: the copy lands whole, told created, and nothing is left behind, rather
// than being refused for want of a claim. Nothing it could collide with can be at that name there
// either — such a file system refuses a pipe as it refuses a symbolic link — so what the claim would
// have arbitrated cannot arise.
//
// Refusing instead would withdraw a copy that works today, on the file systems where the hazard a
// claim exists for cannot happen at all.
func TestDownloadWithoutAPlaceholder(t *testing.T) {
	// set before rat starts, and restored once it stopped (cleanups run in reverse order)
	symlink := symlinkLocal
	t.Cleanup(func() { symlinkLocal = symlink })
	for _, refusal := range []error{syscall.EPERM, syscall.ENOTSUP, syscall.ENOSYS} {
		symlinkLocal = func(oldname, newname string) error {
			return &os.LinkError{Op: "symlink", Old: oldname, New: newname, Err: refusal}
		}
		t.Run(refusal.Error(), func(t *testing.T) {
			tt := startTransfers(t)
			remote := filepath.Join(tt.remote, "app.bin")
			content := randomFile(t, remote, 1<<10, 0o644)
			tt.expect(t, downloadTool, map[string]any{"remote_path": remote, "local_path": "flat.bin"}, false,
				"Downloaded "+remote+" to flat.bin (1 KiB): created.")
			expectContent(t, filepath.Join(tt.local, "flat.bin"), content, 0o644&^umask())
			expectNoTemporary(t, tt.local)
		})
	}
	// a failure that is not the file system refusing the kind is a failure of the download, told as
	// the system tells it: the copy is not quietly left without the claim that answers for its name.
	// It is told as the claim that failed, with the reason the create gave, as every other refusal
	// of the claim is: nothing was created at the destination and no byte was written there, which
	// is what a write that failed would say of it.
	symlinkLocal = func(oldname, newname string) error {
		return &os.LinkError{Op: "symlink", Old: oldname, New: newname, Err: syscall.EIO}
	}
	tt := startTransfers(t)
	remote := filepath.Join(tt.remote, "app.bin")
	randomFile(t, remote, 1<<10, 0o644)
	tt.expect(t, downloadTool, map[string]any{"remote_path": remote, "local_path": "failed.bin"}, true,
		"Claiming failed.bin failed: input/output error.")
	expectGone(t, filepath.Join(tt.local, "failed.bin"))
	expectNoTemporary(t, tt.local)
}

// TestDownloadFileGoneAtTheClaim guards a download with overwrite whose destination is removed
// between the look of its local side and the claim it takes there, which the request to ratd and
// its answer lie between: it is refused, and what it is told is the claim that could not be taken
// and the reason the system gave for it, never a write that failed — nothing was written, and the
// name is free, which is the state the very same call, made again, lands in. It is the other half
// of TestDownloadFileAppearedAtTheClaim, which guards the file that appears where none was.
func TestDownloadFileGoneAtTheClaim(t *testing.T) {
	tt := startTransfers(t)
	remote := filepath.Join(tt.remote, "app.bin")
	content := randomFile(t, remote, 1<<10, 0o644)
	local := filepath.Join(tt.local, "x.bin")
	randomFile(t, local, 10, 0o644)
	// the fake removes the file as the download is asked for, before it answers: after the look of
	// prepare, before the claim
	tt.fake.set(func(f *fakeTransfers) {
		f.meanwhile = func() {
			if err := os.Remove(local); err != nil {
				t.Error(err)
			}
		}
	})
	args := map[string]any{"remote_path": remote, "local_path": "x.bin", "overwrite": true}
	tt.expect(t, downloadTool, args, true, "Claiming x.bin failed: no such file or directory.")
	expectGone(t, local)
	expectNoTemporary(t, tt.local)
	// the state that refusal describes is the one the next call lands in: a free name, which it
	// creates, rather than a destination a write failed at
	tt.fake.set(func(f *fakeTransfers) { f.meanwhile = nil })
	tt.expect(t, downloadTool, args, false, "Downloaded "+remote+" to x.bin (1 KiB): created.")
	expectContent(t, local, content, 0o644&^umask())
	expectNoTemporary(t, tt.local)
}

// TestDownloadClaimLookFailures guards the two other refusals a download's claim gives when the
// look of the name it claims fails, each told as the claim that could not be taken and with the
// reason that look gave: the create refusing a name whose file is gone by the look, and the
// placeholder created and not found at the name a moment later. Neither state is a write that
// failed, and neither is a name another file holds — what the create said of the first ("file
// exists") and what the second was told of a name taken by something else are both false of a name
// that holds nothing at all, which is what each look here fails on.
func TestDownloadClaimLookFailures(t *testing.T) {
	// set before rat starts, and restored once it stopped (cleanups run in reverse order)
	symlink := symlinkLocal
	t.Cleanup(func() { symlinkLocal = symlink })
	for _, create := range []struct {
		name string
		at   func(oldname, newname string) error
	}{
		{name: "the name taken at the create and free at the look", at: func(oldname, newname string) error {
			return &os.LinkError{Op: "symlink", Old: oldname, New: newname, Err: fs.ErrExist}
		}},
		{name: "the placeholder made and not found", at: func(string, string) error { return nil }},
	} {
		symlinkLocal = create.at
		t.Run(create.name, func(t *testing.T) {
			tt := startTransfers(t)
			remote := filepath.Join(tt.remote, "app.bin")
			randomFile(t, remote, 1<<10, 0o644)
			tt.expect(t, downloadTool, map[string]any{"remote_path": remote, "local_path": "x.bin"}, true,
				"Claiming x.bin failed: no such file or directory.")
			expectGone(t, filepath.Join(tt.local, "x.bin"))
			expectNoTemporary(t, tt.local)
		})
	}
}

// routeToOneFile makes, in the transfers directory dir, a directory and a symbolic link to it, so
// that two local paths given to rat — through the directory and through the link — name one file
// whatever the file system: a route is the one spelling every file system measured folds, where
// case and Unicode normalisation are one file on some and two on others. It returns the two paths
// of name, relative to the transfers directory, and fails the test rather than answering where
// neither can be made.
func routeToOneFile(t *testing.T, dir, name string) (string, string) {
	t.Helper()
	if err := os.Mkdir(filepath.Join(dir, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	return filepath.Join("real", name), filepath.Join("link", name)
}

// heldByADownloadAtAnotherName runs a download to held, a second spelling of the file the download
// of the test is about to claim, and leaves it holding that file: the hook called once its body is
// whole, before it is put in place, keeps it there until the test releases it. It is run from
// inside the request of the first download, where that one holds nothing of its own yet — the claim
// is taken once the answer of its own server came — so the two arrive in the order the collision
// needs, with no sleep and no retry anywhere.
//
// It returns the function releasing the holder, which the test calls once it has its refusal: it
// returns once that download is answered, so that what the test asserts of the destination
// afterwards is of a copy that ended.
func heldByADownloadAtAnotherName(t *testing.T, tt *transferTest, held, remote string) func() {
	t.Helper()
	holding, goOn, answered := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() {
		close(goOn)
		<-answered
	})
	hook := downloaded
	downloaded = func(j *job) {
		if j.request.local != held {
			return
		}
		close(holding)
		<-goOn
	}
	t.Cleanup(func() {
		release()
		downloaded = hook
	})
	tt.fake.set(func(f *fakeTransfers) {
		f.meanwhile = func() {
			// the holder's own request must not come back here: this one waits for it, and a second
			// call of the hook would wait for the first to return
			tt.fake.set(func(f *fakeTransfers) { f.meanwhile = nil })
			go func() {
				defer close(answered)
				tt.expect(t, downloadTool, map[string]any{"remote_path": remote, "local_path": held,
					"overwrite": true}, false, "Downloaded "+remote+" to "+held)
			}()
			<-holding
		}
	})
	return release
}

// TestDownloadOverwritingIsRefusedAtAFileHeldByAnotherName guards the claim of a download with
// overwrite over a file already there, which is the one claim no atomic create guards: it is
// refused where a download under way holds that same file under another name, with the sentence
// naming the transfer that holds it, even though that download arrived after it — inside the
// request to ratd and its answer, where the first holds nothing yet. The copy of the holder is left
// whole, and the refused download writes nothing there.
//
// Without the registry asked as this claim is recorded, the two names are two keys the jobs map can
// not tell apart and nothing else arbitrates them: both downloads replace that one file and both
// calls are told they did, one of the two copies lost — measured, the directory holding the second
// copy alone while both agents were told "replaced".
func TestDownloadOverwritingIsRefusedAtAFileHeldByAnotherName(t *testing.T) {
	shortWait(t, 10*time.Second)
	tt := startTransfers(t)
	first, second := routeToOneFile(t, tt.local, "out.bin")
	randomFile(t, filepath.Join(tt.local, first), 10, 0o644)
	held := filepath.Join(tt.remote, "held.bin")
	content := randomFile(t, held, 2<<10, 0o644)
	refreshed := filepath.Join(tt.remote, "refreshed.bin")
	randomFile(t, refreshed, 1<<10, 0o644)
	release := heldByADownloadAtAnotherName(t, tt, second, held)
	refusal := "A transfer to " + second + " from " + held + " is under way, and " + first + " is that file: wait " +
		"for it with its paths, or stop it with cancel."
	text, isError := tt.call(t, downloadTool, map[string]any{"remote_path": refreshed, "local_path": first,
		"overwrite": true})
	if !isError || text != refusal {
		t.Errorf("expected the refusal %q, got %v: %q", refusal, isError, text)
	}
	release()
	// the copy of the download that held the file, whole, and nothing of the refused one: its claim
	// was never taken, so it wrote neither that file nor a temporary beside it
	expectContent(t, filepath.Join(tt.local, first), content, 0o644)
	expectNoTemporary(t, filepath.Join(tt.local, "real"))
}

// TestDownloadClaimMeetsAClaimAtAnotherName guards the other form of the same collision: a download
// to a name that was free, whose placeholder the file system refuses because a download under way
// holds that file under another name. The refusal names that transfer, where what is on disk — a
// placeholder of rat's own — would otherwise be described to the agent as the symbolic link it is.
func TestDownloadClaimMeetsAClaimAtAnotherName(t *testing.T) {
	shortWait(t, 10*time.Second)
	tt := startTransfers(t)
	first, second := routeToOneFile(t, tt.local, "fresh.bin")
	held := filepath.Join(tt.remote, "held.bin")
	randomFile(t, held, 2<<10, 0o644)
	other := filepath.Join(tt.remote, "other.bin")
	randomFile(t, other, 1<<10, 0o644)
	release := heldByADownloadAtAnotherName(t, tt, second, held)
	refusal := "A transfer to " + second + " from " + held + " is under way, and " + first + " is that file: wait " +
		"for it with its paths, or stop it with cancel."
	text, isError := tt.call(t, downloadTool, map[string]any{"remote_path": other, "local_path": first})
	if !isError || text != refusal {
		t.Errorf("expected the refusal %q, got %v: %q", refusal, isError, text)
	}
	release()
}

// TestDownloadClaimMeetsWhatAppeared guards what a download is told of each kind of file that may
// appear at its destination between the look of its local side and the claim it takes there: the
// kind is named, and nothing is said of removing it — nothing on disk tells a file rat left behind
// from a file of the user's own, and under one transfers directory shared by two rats what is there
// may be the live claim of the other. The file is left exactly as it appeared.
//
// TestDownloadFileAppearedAtTheClaim guards the regular file, which is the kind an agent meets when
// another program writes the file it was downloading; these are the kinds whose sentence no other
// test reaches.
func TestDownloadClaimMeetsWhatAppeared(t *testing.T) {
	for _, appeared := range []struct {
		name string
		told string
		make func(t *testing.T, path string)
	}{
		{name: "a symbolic link", told: "a symbolic link is there", make: func(t *testing.T, path string) {
			if err := os.Symlink("elsewhere.bin", path); err != nil {
				t.Error(err)
			}
		}},
		{name: "a directory", told: "a directory is there", make: func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o755); err != nil {
				t.Error(err)
			}
		}},
	} {
		t.Run(appeared.name, func(t *testing.T) {
			tt := startTransfers(t)
			remote := filepath.Join(tt.remote, "app.bin")
			randomFile(t, remote, 1<<10, 0o644)
			local := filepath.Join(tt.local, "x.bin")
			// as the download is asked for, before it is answered: after the look of prepare, before
			// the claim
			tt.fake.set(func(f *fakeTransfers) { f.meanwhile = func() { appeared.make(t, local) } })
			tt.expect(t, downloadTool, map[string]any{"remote_path": remote, "local_path": "x.bin"}, true,
				"x.bin appeared while "+remote+" was being asked for: "+appeared.told+". Nothing was copied and "+
					"nothing there was touched: call download_file again.")
			if _, err := os.Lstat(local); err != nil {
				t.Errorf("expected what appeared left as it was, got %v", err)
			}
			expectNoTemporary(t, tt.local)
		})
	}
}

// TestDownloadClaimsAFileNoDescriptorCanHold guards a download with overwrite over a file its own
// open refuses — a file of mode 0, which its owner cannot open on a system whose pin is an ordinary
// open, while a rename over it succeeds all the same: the copy is served, its claim taken on the
// look of that file rather than refused for want of a descriptor, which would withdraw a
// replacement that works.
//
// Which half of it runs is the system's: on Linux the pin needs no permission on the file (O_PATH)
// and the claim is pinned as any other, where on macOS the open fails and the claim keeps the look
// alone. The copy landing is what both must answer.
func TestDownloadClaimsAFileNoDescriptorCanHold(t *testing.T) {
	tt := startTransfers(t)
	remote := filepath.Join(tt.remote, "app.bin")
	content := randomFile(t, remote, 1<<10, 0o644)
	local := filepath.Join(tt.local, "locked.bin")
	randomFile(t, local, 10, 0o644)
	if err := os.Chmod(local, 0); err != nil {
		t.Fatal(err)
	}
	tt.expect(t, downloadTool, map[string]any{"remote_path": remote, "local_path": "locked.bin",
		"overwrite": true}, false, "Downloaded "+remote+" to locked.bin (1 KiB): replaced.")
	// the bits of the file replaced are kept, which is what place reports of any file it finds
	if err := os.Chmod(local, 0o644); err != nil {
		t.Fatal(err)
	}
	expectContent(t, local, content, 0o644)
	expectNoTemporary(t, tt.local)
}
