package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// What a job of rat holds on the machine of the harness, so that two calls reaching one file are
// not two jobs writing it.
//
// The jobs are found by their paths, as strings (see key and portalHolding), and two strings are
// not two files: out.bin and Out.bin are one file on a file system that folds case, café.bin
// written two ways one file on one that folds Unicode normalisation, and real/out.bin and
// link/out.bin one file wherever a directory of the path is a symbolic link, which rat follows on
// purpose (see fullPath). Nothing rat can compute tells those pairs apart — folding case in the
// keys would be one line and wrong on Linux, where out.bin and Out.bin are two files and two honest
// jobs would start refusing each other — so the file system is asked instead: a job takes a claim,
// which is a file the file system answers for, and a job arriving looks its own path up and finds
// the claim of whoever holds that file, under whatever name.
//
// A claim is held by an open descriptor of the file claimed, and identity is asked of that
// descriptor (see pinFile and claim.names). Holding the file matters as much as naming it: a file
// system gives the numbers of a file removed to the next file created (measured on ext4: the very
// next one, every time, and 2,000 times out of 2,000), so a claim that remembered the numbers alone
// would answer for a stranger once its file was deleted underneath — and place, which recognises
// its own claim by those numbers in order to replace it, would then rename over that stranger, in a
// directory shared with the commands of agents by design. A descriptor keeps the inode alive: its
// numbers are given to no other file while the claim is held. This is what internal/pipe already
// does for the pipe of a portal, and for this reason (see pin there).
//
// Three kinds of claim, one registry:
//
//   - a plain download holds its destination from before its first byte: the placeholder it creates
//     at the final name, or, where a file is already there and overwrite was given, that file (see
//     takeClaim). Either is a file from the moment the claim is taken, so the file system can
//     answer for every kind of job arriving — where otherwise nothing at all exists at a
//     download's destination until its last byte, and the file system has nothing to arbitrate for
//     the whole copy;
//   - a portal holds its pipe, which mkfifo creates and refuses an existing name for in one call
//     (see makePipe);
//   - a plain upload holds nothing and reads its source, which its own open holds from prepare
//     until its job ends. Reading is not holding: two uploads of one local file to two servers both
//     read it and both arrive. What is refused is a job that would create or replace a file another
//     job is reading, which would otherwise leave two answers about one path disagreeing — the
//     upload told its copy done for a version that path no longer holds, the download told
//     "replaced" with the permission bits of the file the upload is still reading — and neither
//     saying so.

// claim is the claim of one live job on one file: what the registry answers with when the local
// path of another job reaches that file.
type claim struct {
	job *job
	// reads tells that the job reads the file rather than holding it (a plain upload), which
	// decides what a refusal may say of it
	reads bool
	// placeholder tells that the file is the one this download created at its destination to take
	// the name: what place must recognise and replace instead of refusing it as what it is, a file
	// of no kind a transfer copies, and what every other ending of the download removes
	placeholder bool
	// path is the full path the claim was taken at, for the removal of a placeholder
	path string
	// pin is the descriptor holding the file, nil where none could be taken: a system whose open
	// refuses the kind or the permissions of the file (see pinFile). Identity then rests on info,
	// and a file system that hands a removed file's numbers on could make it answer for a stranger
	pin pinnedFile
	// info is what the file claimed was taken as, which answers where pin is nil, and is nil where
	// a descriptor of this claim holds the file: the descriptor is then the only thing identity is
	// asked of, a look of the path answering about whatever is at it now. A download without one
	// takes it from a look of the placeholder it created; a portal takes it from the pipe itself
	// (pipe.Made), whose descriptor is internal/pipe's own and not reachable here
	info fs.FileInfo
}

// names tells whether info, an os.Lstat of the path a job asks for, names the file this claim
// holds: asked of the descriptor the claim keeps open, never of the claim's own path, which would
// answer about whatever is at that path now rather than about what is held.
func (c *claim) names(info fs.FileInfo) bool {
	if c.pin != nil {
		return c.pin.sameFile(info)
	}
	return c.info != nil && os.SameFile(info, c.info)
}

// holdsItsPlaceholder tells whether the descriptor of this claim, taken on a placeholder, holds the
// placeholder its download created and not a file that took the name as the descriptor was being
// taken: the one question about what was created, where every other question here is about what is
// at the path now. A placeholder names itself (see claimTarget), so reading the link the descriptor
// holds answers it — where a system lets a link be read through a descriptor at all. Where none
// does, the answer is true and the look of the path beside it is all there is: a file that took the
// name inside that one open is then held as this download's own.
//
// Asked of a placeholder claim, and true of one no descriptor holds: there is nothing to read, and
// the identity of such a claim is the look of what was created, taken when it was known.
func (c *claim) holdsItsPlaceholder() bool {
	return c.pin == nil || c.pin.holdsLink(claimTarget(c.path))
}

// pinnedFile is a descriptor rat keeps open on the file a claim holds, which answers whether
// another path reaches that file. Taken by pinFile, written once per system (claim_linux.go,
// claim_darwin.go, claim_other.go), the call being the only thing that differs.
type pinnedFile interface {
	// sameFile tells whether info, an os.Lstat of a path, names the file the descriptor holds.
	// False where the descriptor can no longer be asked, which refuses nothing that should have
	// been refused and is therefore the answer that fails safe here.
	sameFile(info fs.FileInfo) bool
	// holdsLink tells whether the descriptor holds a symbolic link leading to target, read through
	// the descriptor itself, which is what tells the placeholder a download created from a file
	// that took its name meanwhile (see claim.holdsItsPlaceholder). Only a system that can read a
	// link through a descriptor answers it; the others return true, having nothing to read, and
	// leave the question to the look their caller makes beside it
	holdsLink(target string) bool
	// release closes the descriptor, after which the numbers of the file may go to another file
	release()
}

// openPin is the pinnedFile of a file its job already holds open for its own work: the source of a
// plain upload, opened by prepare and held until the job ends. Its release closes nothing, the job
// owning that file and closing it itself.
type openPin struct {
	file *os.File
}

func (p openPin) sameFile(info fs.FileInfo) bool {
	held, err := p.file.Stat()
	return err == nil && os.SameFile(info, held)
}

// holdsLink is asked of no claim of this kind: what was created is a question about a download's
// placeholder, and the source of an upload is a file of the agent's own, opened and never created.
func (p openPin) holdsLink(string) bool { return true }

func (p openPin) release() {}

// hold records c as the claim of its job, until released.
//
// against, when given, is a look of the file c holds: a live claim of another job naming that file
// is returned instead and nothing is recorded, the lookup and the record being one step under one
// lock. It is given by the one claim no atomic create guards — a download replacing a file already
// there (see takeClaim) — where two of them reaching that file by two names would otherwise both
// find no holder and both record a claim on it. Everywhere else the create that took the name is
// what refused every other job, and nothing is looked up here.
func (t *transfers) hold(c *claim, against fs.FileInfo) *claim {
	t.claimsMu.Lock()
	defer t.claimsMu.Unlock()
	if against != nil {
		for _, other := range t.claims {
			// a reader counts as much as a holder: what the job of c does with that file is create
			// or replace it, which no job reading it may meet (see claimOn)
			if other.job != c.job && other.names(against) {
				return other
			}
		}
	}
	t.claims[c.job] = c
	return nil
}

// release lets go of the claim of j: a placeholder is removed first, if its path still names it, so
// that a download that did not finish leaves its destination as it found it; then the descriptor is
// closed, so that no claim outlives its job. It does nothing for a job holding no claim, and
// nothing twice, so that every ending of a job may call it.
//
// Called after the act the claim authorises, never before: place still holds the claim as it
// renames over it.
func (t *transfers) release(j *job) {
	t.claimsMu.Lock()
	c := t.claims[j]
	delete(t.claims, j)
	t.claimsMu.Unlock()
	if c == nil {
		return
	}
	if c.placeholder {
		// as pipe.Remove does of a pipe: what is at the path now may be the file this download put
		// there, or someone else's, and neither is rat's to delete. Two things are asked of the
		// descriptor for that, not one: that the path names the file it holds, and that what it
		// holds is the placeholder this download made — a claim refused for holding a file it did
		// not make is still recorded here, and its file is at the path, so the first question alone
		// would have the removal delete a file of someone else's
		switch info, err := os.Lstat(c.path); {
		case err == nil && c.names(info) && c.holdsItsPlaceholder():
			if err := os.Remove(c.path); err != nil {
				t.logger.Warn("failed to remove the placeholder of a download", "path", c.path, "error", err)
			}
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			// the one state a live rat leaves a placeholder in: the path can not be looked at, so
			// nothing tells whether what is there is this download's to remove, and the name is
			// left taken by a file an agent meets like any other of its kind
			t.logger.Warn("the placeholder of a download could not be looked at: it is left at its path", "path",
				c.path, "error", err)
		}
	}
	if c.pin != nil {
		c.pin.release()
	}
}

// claimOn returns the claim naming the file info, an os.Lstat of the path a call gave, of a live job
// of this rat other than arriving, and nil when none does. The look is the caller's: a claim is
// taken with one atomic create and nothing else, and only a refusal pays for the lookup it needs in
// order to name the holder.
//
// claiming tells what the arriving job would do with that file: create or replace it, which no
// other job may be holding or reading; or read it, which only a holder refuses. Two jobs reading
// one file are no collision — one local file uploaded to the same remote path on two servers is two
// copies and both arrive — so a job that reads looks for a holder and passes a reader by.
func (t *transfers) claimOn(info fs.FileInfo, arriving *job, claiming bool) *claim {
	t.claimsMu.Lock()
	defer t.claimsMu.Unlock()
	for _, c := range t.claims {
		if c.job == arriving || (c.reads && !claiming) {
			continue
		}
		if c.names(info) {
			return c
		}
	}
	return nil
}

// heldText refuses q, whose local path reaches the file the job of c holds or reads, and tells
// which call that is — the paths it copies between and its server — so that the agent knows which
// of its own calls to wait for or to cancel. The name the call gave is told as well when the file
// answers to another one: the agent asked about a name the directory does not hold.
func heldText(q transferRequest, c *claim) string {
	holder := c.job.request
	also := ""
	if q.local != holder.local {
		also = q.local
	}
	switch {
	case c.reads:
		return sourceReadText(holder, also)
	case holder.localPipe:
		return portalHeldText(holder.local, c.job, also)
	default:
		return transferHeldText(holder, also)
	}
}

// transferHeldText tells the transfer of holder under way at its destination, and how to reach it
// again: the answer to a call at its key (see join), and to one that reached its destination under
// another name, also, which is then told as well.
func transferHeldText(holder transferRequest, also string) string {
	return fmt.Sprintf("A transfer to %s from %s%s is under way%s: wait for it with its paths%s, or stop it with "+
		"cancel.", holder.destination(), holder.source(), holder.onServer(), alsoThat(also, "file"),
		holder.andItsServer())
}

// sourceReadText tells that the copy of holder is reading the file a call asks to create or replace
// there, and how to reach that copy. Its source is read and not held, so nothing here says the file
// is rat's, nor that removing it is safe: it is the agent's own file, which the copy is sending.
func sourceReadText(holder transferRequest, also string) string {
	return fmt.Sprintf("A copy of %s to %s%s is reading %s%s: wait for it with its paths%s, or stop it with cancel.",
		holder.local, holder.remote, holder.onServer(), holder.local, alsoThat(also, "file"), holder.andItsServer())
}

// alsoThat tells the name a call gave for a file the sentence already names, nothing when the call
// gave that same name. what is what the sentence calls it there ("file", "pipe").
func alsoThat(also, what string) string {
	if also == "" {
		return ""
	}
	return fmt.Sprintf(", and %s is that %s", also, what)
}

// endsText tells what a transfer copies between, for a call sharing the paths and the server of a
// job of another kind: which of its ends is a pipe, and where that pipe is.
func (q transferRequest) endsText() string {
	switch {
	case q.localPipe && q.remotePipe:
		return "a portal with a pipe at each end"
	case q.localPipe:
		return "a portal with a pipe on your machine"
	case q.remotePipe:
		return "a portal with a pipe on the machine of the terminals"
	default:
		return "a copy of files"
	}
}

// otherKindText refuses q, whose paths and server are those of the live job j, which copies between
// other ends: it is not the transfer q asks for, so q does not join it (see join), and calling again
// with the same paths would be refused the same way. What is actionable is the cancel, which finds a
// job by its paths whatever its ends.
func otherKindText(q transferRequest, j *job) string {
	return fmt.Sprintf("A transfer to %s from %s%s is under way, as %s and not as %s: stop it with cancel, or let it "+
		"end, then call again.", j.request.destination(), j.request.source(), j.request.onServer(),
		j.request.endsText(), q.endsText())
}

// spellingHeld returns the name the directory of local holds for the file local reaches, when that
// is not the name local gave for it, and empty otherwise: the call named the file exactly, or the
// directory could not be read, or no entry of it answers to the file — a refusal then standing
// without the spelling rather than being withheld. info is the look of that file.
//
// Lstat can not answer this: it returns the spelling it was asked for, out.bin and OUT.BIN alike.
// Only an entry of the directory carries the name the file system stores. Directory components are
// not compared: a path through a differently spelled directory is answered about all the same.
func (t *transfers) spellingHeld(local string, info fs.FileInfo) string {
	dir, name := filepath.Split(t.fullPath(local))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	stored := ""
	for _, entry := range entries {
		if entry.Name() == name {
			// the file system stores the name the call gave: nothing to tell
			return ""
		}
		if stored != "" {
			continue
		}
		if other, err := entry.Info(); err == nil && os.SameFile(info, other) {
			stored = entry.Name()
		}
	}
	return stored
}

// spellingText tells that local, the name a call gave, reaches a file the directory holds under
// stored, another name: the call asked about a name no file of that directory has, and a sentence
// about local alone would leave an agent believing in a file that exists under no such spelling.
// The caller adds what to do, which differs with what it was about to do there.
func spellingText(local, stored string) string {
	return fmt.Sprintf("%s reaches %s, which is the name this file system holds for it.", local, stored)
}

// claimTarget is what the placeholder of a download points at: the last element of its own path,
// which makes the link name itself.
//
// A symbolic link is the kind of file the placeholder is. It is created atomically and refuses an
// occupied name (EEXIST), checkLocal refuses it as it refuses any link at the end of a path, the
// rename that ends the copy replaces it, and a descriptor of its own can hold it on every system
// rat is released for (see pinFile). A link leading nowhere is what its sentence needs: linkRefusal
// tells the path to use instead when a link leads under the transfers directory, which would be
// advice about rat's own live claim, and a link naming itself resolves nowhere on any system
// (measured: "too many levels of symbolic links"), where a link to a name that merely does not
// exist would take that form the day a file of that name appeared. A link naming itself is also
// what tells the descriptor holds the link rat made: read through the descriptor, its target is
// this same name, where a file that took the name while the descriptor was being taken has no such
// target (see claim.holdsItsPlaceholder). Rejected: an empty regular file,
// which prepare and checkLocal accept, so an upload at a download's destination would read it and
// be told "created" after sending nothing; and a Unix socket, which macOS can not open at all.
func claimTarget(full string) string {
	return filepath.Base(full)
}

// takeClaim takes the claim of the download of j on its destination, before any byte of its body is
// written: the placeholder, created atomically at the final name, where prepare found nothing
// there; that file, opened and held, where prepare found one and overwrite was given. It returns
// the claim, recorded by the transfers, or why the download is refused.
//
// found is what prepare saw at the destination, nil where it saw nothing. Which of the two forms
// the claim takes is decided here and not there: between the two lie the request to ratd and its
// answer, a round trip rather than an instant, so a name free at the look may be taken by now. A
// create that fails because something is at the name refuses the download, whatever overwrite says:
// of the two behaviours the claim allows, this is the one that refuses rather than replacing a file
// no look of that call ever saw, and the agent calling again finds that file at prepare and is
// answered about it as about any file already there.
//
// The claim is assembled in one order, which is what keeps a window from opening between its steps:
// the file is held open first, the claim is recorded as soon as it holds anything that answers for
// it, and only then is it checked. So a refusal told after the name was taken leaves the claim
// recorded, which the release ending every download lets go of, removing the placeholder with it:
// nothing of this download is left at the name by a refusal, and nothing is left outside the
// registry for a refusal of its own to have to undo.
//
// Every refusal of the claim itself is told as the claim and with the reason the system gave,
// nothing having been written, created or touched — which is what "Writing %s failed" would say of
// none of those states.
func (t *transfers) takeClaim(j *job, found fs.FileInfo) (*claim, string) {
	local, full := j.request.local, t.fullPath(j.request.local)
	if found != nil {
		// The file prepare found, opened before a claim on it exists and identified by the
		// descriptor: the claim is on whatever was opened, so no look taken before the open can
		// hand it a file it never saw, and nothing here refuses one for being other than a look
		// said. There is no create to collide at this name, the file being there already, so what
		// answers for a second job reaching it is the registry, asked as the claim is recorded.
		pin, err := pinFile(full)
		if err != nil {
			// No descriptor for the kind or the permissions of this file (a file of mode 0, a
			// socket): its identity rests on the look below, as the pipe of a portal's does outside
			// Linux, rather than the download being withdrawn for want of a descriptor.
			t.logger.Warn("the file a transfer claims could not be held open: its identity rests on what is on disk",
				"path", full, "error", err)
		}
		// no claim after all: the descriptor goes back, a refusal leaving nothing of this download
		refuse := func(text string) (*claim, string) {
			if pin != nil {
				pin.release()
			}
			return nil, text
		}
		info, err := os.Lstat(full)
		if err != nil {
			// What failed is the claim, and what the agent is told is that and the reason the
			// system gave: "Writing" says a write failed at the destination, which is false of the
			// state this look fails in most — the file prepare saw is gone, the name is free, and
			// the very same call made again lands there.
			return refuse(t.localFailure(err, "Claiming", local))
		}
		c := &claim{job: j, path: full, pin: pin}
		if pin == nil {
			c.info = info
		}
		if holder := t.hold(c, info); holder != nil {
			return refuse(heldText(j.request, holder))
		}
		return c, ""
	}
	if err := symlinkLocal(claimTarget(full), full); err != nil {
		switch {
		case claimUnsupported(err):
			// This file system holds no placeholder: the download takes no claim and copies as it
			// did before there were claims, rather than being withdrawn where it works. Nothing it
			// could collide with can exist at that name either — a file system that refuses a
			// symbolic link refuses a pipe as well, so no portal can be there (measured on FAT,
			// which gives EPERM to both).
			t.logger.Warn("the destination of a download could not be claimed: this file system holds no placeholder",
				"path", full, "error", err)
			return nil, ""
		case errors.Is(err, fs.ErrExist):
			// something is at the name that prepare did not see: a job of this rat, which is named,
			// or a file of its own, which the next call meets at prepare
			info, lookErr := os.Lstat(full)
			if lookErr != nil {
				// The claim again, and the reason this look gave, not the one the create gave: the
				// create said a file is there and this look does not find it, so "file exists"
				// would be told of a name that holds nothing at all.
				return nil, t.localFailure(lookErr, "Claiming", local)
			}
			if holder := t.claimOn(info, j, true); holder != nil {
				return nil, heldText(j.request, holder)
			}
			return nil, fmt.Sprintf("%s appeared while %s was being asked for: %s. Nothing was copied and nothing "+
				"there was touched: call %s again.", local, j.request.remote, appearedText(info), j.request.tool)
		}
		// The create itself failing, for a reason that is neither a name taken nor a file system
		// holding no placeholder: nothing was created and no byte was written, so what the agent is
		// told is the claim that failed, as it is told of the three looks below and beside it.
		return nil, t.localFailure(err, "Claiming", local)
	}
	pin, err := pinFile(full)
	if err != nil {
		// The placeholder is a kind an open can hold on every system rat is released for (see
		// claimTarget), so this open fails for one of two reasons. A system that refuses the kind
		// all the same, which is Windows, where it resolves the link and finds nothing, so that
		// every claim of a download there is unpinned; or, on Linux and macOS, the placeholder
		// just created being gone again — its name removed, or its directory no longer
		// searchable — which is this state reached by timing rather than by platform. Either way
		// the claim is taken on the look alone rather than the download being refused for want of
		// a descriptor.
		t.logger.Warn("the placeholder of a download could not be held open: its identity rests on what is on disk",
			"path", full, "error", err)
	}
	// Recorded before it is checked, and before the look that checks it: from here on every ending
	// of this download releases the claim and removes the placeholder with it, where a claim
	// recorded only once checked leaves the placeholder at the final name in no registry, with
	// nothing that will ever remove it. It is also the shortest this window can be: until the claim
	// is recorded, a job arriving at this name finds nothing of this rat holding it, and only the
	// open stands between the name being taken and the registry answering for it.
	c := &claim{job: j, placeholder: true, path: full, pin: pin}
	t.hold(c, nil)
	made, err := os.Lstat(full)
	switch {
	case !c.holdsItsPlaceholder():
		// The descriptor holds a file this download did not make: something took the name between
		// the create and the open, no system call doing both at once. Read from the descriptor
		// itself, which is the only thing that answers about what was created — a look of the path
		// answers about what is at it now, and that is the same file as the one held here, which
		// is why the comparison below sees nothing wrong with it. The download lets go rather than
		// holding what it did not make; what took the name is left there, this claim naming nothing
		// of its own and the release ending this download removing nothing (see
		// holdsItsPlaceholder). The pipe of a portal has no such answer, a FIFO naming nothing:
		// what takes its name as it is made is held as the pipe (see internal/pipe).
		return nil, takenText(local)
	case err != nil:
		// Made and not found: the claim could not be taken, and the look is what failed, told as the
		// system told it. Not takenText, which says another file holds the name and is false of the
		// state this look fails in most, the placeholder removed and the name free.
		return nil, t.localFailure(err, "Claiming", local)
	case pin != nil && !pin.sameFile(made):
		// The name answers to another file than the descriptor holds: it was taken after the
		// descriptor was, where the case above is about a name taken before. The placeholder this
		// download made is still what it holds, and nothing of it was lost, but the name it took
		// is another file's now and the download lets go rather than copying towards it. Where no
		// link can be read through a descriptor this is the only one of the two windows anything
		// sees, and a file that took the name before the open is held as this download's own.
		return nil, takenText(local)
	case pin == nil:
		// the identity of a claim no descriptor holds is the look of what was created, recorded now
		// that it is known, in place of the entry taken before the look
		c = &claim{job: j, placeholder: true, path: full, info: made}
		t.hold(c, nil)
	}
	return c, ""
}

// takenText refuses a claim whose path was taken between the file being created and the descriptor
// holding it: what is at the name was opened by nothing of rat's, and nothing of it was touched.
func takenText(local string) string {
	return fmt.Sprintf("%s was taken by something else as rat claimed it: nothing was opened.", local)
}

// appearedText tells what is at a path a download found free when it looked: enough for an agent to
// know what it has to deal with, and nothing about removing it — nothing on disk tells a file rat
// left behind from a file of the user's own.
func appearedText(info fs.FileInfo) string {
	mode := info.Mode()
	switch {
	case mode&fs.ModeSymlink != 0:
		return "a symbolic link is there"
	case mode.IsDir():
		return "a directory is there"
	case !mode.IsRegular():
		return "what is there is not a regular file (" + kindText(mode) + ")"
	default:
		return "a file is there"
	}
}
