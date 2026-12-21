package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Two spellings of one local path: names an agent may give for one file that differ in case, in
// Unicode normalisation, or by the route they take through the directories, and what rat does when
// two jobs arrive under two of them. Whether two names reach one file is the file system's answer
// and not rat's, so these tests ask it the question the code asks and assert the answer that is
// correct where they run: refused where the two names are one file, both copies served where they
// are two. They never skip. The second half is not a weaker test of the same thing but the guard
// against the opposite mistake, which folding the names in rat itself would make: on a file system
// that keeps them apart, out.bin and Out.bin genuinely are two files, and two honest jobs must not
// begin refusing each other.

// namesOneFile asks the file system of dir whether first and second reach one file: the question a
// job asks of it as it claims its local path. A file is created under first, with no look before
// it, and looked up under second, the two compared as a claim compares its own (os.SameFile). It
// leaves nothing behind, and it fails the test rather than answering when the file system cannot
// be asked at all.
//
// Asked of the two names a test uses, in the directory it uses them in, rather than answered once
// for the machine: a file system may fold case and not normalisation, and one directory of a path
// may be a symbolic link where its siblings are not.
func namesOneFile(t *testing.T, dir, first, second string) bool {
	t.Helper()
	path := filepath.Join(dir, first)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("asking whether %s and %s of %s are one file: %v", first, second, dir, err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	// removed before the answer is returned, not at the end of the test: what follows asks rat for
	// those very names, and a probe left there would be the file it meets
	defer func() {
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
	}()
	made, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.Lstat(filepath.Join(dir, second))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// nothing is at the other name: two names, two files
		return false
	case err != nil:
		t.Fatalf("asking whether %s and %s of %s are one file: %v", first, second, dir, err)
	}
	return os.SameFile(made, other)
}

// TestDownloadHoldsOneFileWhateverTheSpelling guards that a download is refused where its local
// path names the file a download under way holds under another spelling, with a sentence naming
// the transfer that holds it — the remote path it copies from and its server — and the name that
// file has, so that the agent knows which call to wait for or to cancel; and that nothing of the
// refused copy is asked of its own server. Where the two names are two files of that file system,
// both copies are served instead, each whole under the name its call gave.
//
// Two spellings of one path are two keys (see key) and the jobs map cannot tell them apart: what
// answers is the claim a download holds on its destination, which the file system arbitrates.
// Without it the second download runs to the end, pays for its whole copy and is then told a
// refusal about a path nothing it asked for ever wrote — or, with overwrite, replaces the first
// copy while both calls are told done.
func TestDownloadHoldsOneFileWhateverTheSpelling(t *testing.T) {
	shortWait(t, 300*time.Millisecond)
	bt := startBridgeTransfersTest(t, "one", "two")
	oneFile := namesOneFile(t, bt.local, "out.bin", "Out.bin")
	bt.stalling(t, "one")
	held := filepath.Join(bt.servers["one"].remote, "src.bin")
	randomFile(t, held, 1<<20, 0o644)
	other := filepath.Join(bt.servers["two"].remote, "src.bin")
	content := randomFile(t, other, 1<<10, 0o644)
	// the fake of one stalls after its first chunk: its download holds out.bin for the call that
	// follows, a download under way rather than one that ended
	bt.expect(t, downloadTool, transferArgs("one", "out.bin", held, nil), false, "Still copying "+held+" to out.bin")
	text, isError := bt.call(t, downloadTool, transferArgs("two", "Out.bin", other, nil))
	if !oneFile {
		served := "Downloaded " + other + " to Out.bin (1 KiB): created."
		if isError || text != served {
			t.Errorf("Out.bin being another file than out.bin here, expected %q, got %v: %q", served, isError, text)
		}
		expectContent(t, filepath.Join(bt.local, "Out.bin"), content, 0o644)
		if got := bt.servers["two"].fake.count(); got != 1 {
			t.Errorf("expected the one transfer request of the copy served, got %d", got)
		}
		return
	}
	// the whole sentence, not a prefix: what it says of the transfer holding the file is the
	// guarantee, the agent having no other way to learn which of its calls to cancel
	refusal := "A transfer to out.bin from " + held + " on one is under way, and Out.bin is that file: wait for it " +
		"with its paths and that server, or stop it with cancel."
	if !isError || text != refusal {
		t.Errorf("Out.bin being out.bin here, expected the refusal %q, got %v: %q", refusal, isError, text)
	}
	// refused, and not served alongside the download holding the file: its own server is never asked
	if got := bt.servers["two"].fake.count(); got != 0 {
		t.Errorf("expected the refused download to ask nothing of two, got %d requests", got)
	}
}

// TestTransferRefusedAtAnotherSpellingOfAFile guards a transfer whose local path reaches a file the
// directory holds under another name, with no second job anywhere: it is refused, and the refusal
// names the name the file has, so that the agent can ask for it or choose a name of its own. Where
// the two names are two files of that file system, the second transfer is served and the directory
// holds both, each under the name its call gave.
//
// Lstat answers about the name it was asked for, so without reading the directory every sentence
// rat tells here is about a spelling nothing on disk answers to: an agent asking to download to
// Back.bin is told "Back.bin exists: set overwrite to replace it." about a file named back.bin, and
// with overwrite is told the copy replaced Back.bin while the directory holds back.bin and no
// Back.bin at all. Measured, sequentially and with no race.
func TestTransferRefusedAtAnotherSpellingOfAFile(t *testing.T) {
	tt := startTransfers(t)
	oneFile := namesOneFile(t, tt.local, "back.bin", "Back.bin")
	first := filepath.Join(tt.remote, "first.bin")
	kept := randomFile(t, first, 2<<10, 0o644)
	second := filepath.Join(tt.remote, "second.bin")
	other := randomFile(t, second, 1<<10, 0o644)
	tt.expect(t, downloadTool, map[string]any{"remote_path": first, "local_path": "back.bin"}, false,
		"Downloaded "+first+" to back.bin (2 KiB): created.")
	args := map[string]any{"remote_path": second, "local_path": "Back.bin", "overwrite": true}
	if !oneFile {
		tt.expect(t, downloadTool, args, false, "Downloaded "+second+" to Back.bin (1 KiB): created.")
		expectContent(t, filepath.Join(tt.local, "back.bin"), kept, 0o644&^umask())
		expectContent(t, filepath.Join(tt.local, "Back.bin"), other, 0o644&^umask())
		return
	}
	// with overwrite, which is what refreshing a file gives: refused all the same, the name being
	// the thing the agent got wrong, and told which name the file has
	refusal := "Back.bin reaches back.bin, which is the name this file system holds for it. Call download_file again " +
		"with back.bin, or give a name no file of that directory has."
	for _, call := range []map[string]any{{"remote_path": second, "local_path": "Back.bin"}, args} {
		if text, isError := tt.call(t, downloadTool, call); !isError || text != refusal {
			t.Errorf("expected %q, got %v: %q", refusal, isError, text)
		}
	}
	// nothing replaced, and the upload of that name refused the same way
	expectContent(t, filepath.Join(tt.local, "back.bin"), kept, 0o644&^umask())
	upRefusal := "Back.bin reaches back.bin, which is the name this file system holds for it. Call upload_file again " +
		"with back.bin, or give a name no file of that directory has."
	if text, isError := tt.call(t, uploadTool, map[string]any{"remote_path": filepath.Join(tt.remote, "up.bin"),
		"local_path": "Back.bin"}); !isError || text != upRefusal {
		t.Errorf("expected %q, got %v: %q", upRefusal, isError, text)
	}
	expectNoTemporary(t, tt.local)
}

// TestTransferRefusedAtAnotherNormalisationOfAFile guards that same refusal over the spelling
// nothing a reader sees tells apart: a transfer whose local path reaches a file the directory holds
// under the other Unicode normalisation of the very same name, with no second job anywhere. It is
// refused, and the refusal names the name the file has, so that the agent can ask for it. Where the
// two normalisations are two files of that file system, the second transfer is served and the
// directory holds both, each under the name its call gave.
//
// Driven beside the case spelling because the names this refusal compares are strings of bytes: the
// directory answers with the normalisation the file was created under, and a call giving the other
// one matches no entry, while the file system reaching one file by both is what makes a sentence
// about a name no entry carries necessary at all. Its answer reads as naming one file twice, the
// two spellings printing the same.
func TestTransferRefusedAtAnotherNormalisationOfAFile(t *testing.T) {
	tt := startTransfers(t)
	nfc, nfd := normalisations(t, "back.bin")
	oneFile := namesOneFile(t, tt.local, nfc, nfd)
	first := filepath.Join(tt.remote, "first.bin")
	kept := randomFile(t, first, 2<<10, 0o644)
	second := filepath.Join(tt.remote, "second.bin")
	other := randomFile(t, second, 1<<10, 0o644)
	tt.expect(t, downloadTool, map[string]any{"remote_path": first, "local_path": nfc}, false,
		"Downloaded "+first+" to "+nfc+" (2 KiB): created.")
	args := map[string]any{"remote_path": second, "local_path": nfd, "overwrite": true}
	if !oneFile {
		tt.expect(t, downloadTool, args, false, "Downloaded "+second+" to "+nfd+" (1 KiB): created.")
		expectContent(t, filepath.Join(tt.local, nfc), kept, 0o644&^umask())
		expectContent(t, filepath.Join(tt.local, nfd), other, 0o644&^umask())
		return
	}
	// with overwrite, which is what refreshing a file gives: refused all the same, the name being
	// the thing the agent got wrong, and told which normalisation the file is stored under
	refusal := nfd + " reaches " + nfc + ", which is the name this file system holds for it. Call download_file " +
		"again with " + nfc + ", or give a name no file of that directory has."
	for _, call := range []map[string]any{{"remote_path": second, "local_path": nfd}, args} {
		if text, isError := tt.call(t, downloadTool, call); !isError || text != refusal {
			t.Errorf("expected %q, got %v: %q", refusal, isError, text)
		}
	}
	// nothing replaced, and the upload of that name refused the same way
	expectContent(t, filepath.Join(tt.local, nfc), kept, 0o644&^umask())
	upRefusal := nfd + " reaches " + nfc + ", which is the name this file system holds for it. Call upload_file " +
		"again with " + nfc + ", or give a name no file of that directory has."
	if text, isError := tt.call(t, uploadTool, map[string]any{"remote_path": filepath.Join(tt.remote, "up.bin"),
		"local_path": nfd}); !isError || text != upRefusal {
		t.Errorf("expected %q, got %v: %q", upRefusal, isError, text)
	}
	expectNoTemporary(t, tt.local)
}

// normalisations returns one name in the two Unicode normalisations a file system may fold: NFC,
// where é is a single code point, and NFD, where it is an e followed by a combining accent. The
// same pair cmd/ratd spells for its own half of a transfer (see spellingsOf there), so that the two
// halves are tested on one input. It fails the test rather than answering if the two forms are one
// string of bytes, which would make every assertion below about a path compared with itself.
func normalisations(t *testing.T, name string) (nfc, nfd string) {
	t.Helper()
	nfc, nfd = "caf\u00e9-"+name, "cafe\u0301-"+name
	if nfc == nfd {
		t.Fatalf("the two normalisations of %s must be two strings of bytes, both are %q", name, nfc)
	}
	return nfc, nfd
}

// TestDownloadHoldsOneFileWhateverTheNormalisation guards the claim of a download over the spelling
// that differs in nothing a reader sees: one name written in two Unicode normalisations. A download
// whose local path reaches the file a download under way holds is refused, with a sentence naming
// the transfer that holds it — the remote path it copies from and its server — and the name the
// arriving call gave, and nothing of the refused copy is asked of its own server; where the two
// names are two files of that file system, both copies are served instead, each whole under the
// name its call gave.
//
// Driven beside the case spelling rather than folded into it because what an agent can see of the
// two differs: out.bin and Out.bin are two names on any screen, while é typed on one machine and é
// pasted from the listing of another are one name everywhere a human looks and two strings of bytes
// everywhere rat looks. So neither the agent nor a reader of rat's answer can tell that two calls
// spelled one path two ways, and the refusal below names a file with the same letters twice over.
// Nothing rat computes tells them apart either, the keys of its jobs being the strings themselves:
// the file system is the only thing that knows, and asking it is the whole of what rat does here.
func TestDownloadHoldsOneFileWhateverTheNormalisation(t *testing.T) {
	shortWait(t, 300*time.Millisecond)
	bt := startBridgeTransfersTest(t, "one", "two")
	nfc, nfd := normalisations(t, "out.bin")
	oneFile := namesOneFile(t, bt.local, nfc, nfd)
	bt.stalling(t, "one")
	held := filepath.Join(bt.servers["one"].remote, "src.bin")
	randomFile(t, held, 1<<20, 0o644)
	other := filepath.Join(bt.servers["two"].remote, "src.bin")
	content := randomFile(t, other, 1<<10, 0o644)
	// the fake of one stalls after its first chunk: its download holds the NFC name for the call
	// that follows, a download under way rather than one that ended
	bt.expect(t, downloadTool, transferArgs("one", nfc, held, nil), false, "Still copying "+held+" to "+nfc)
	text, isError := bt.call(t, downloadTool, transferArgs("two", nfd, other, nil))
	if !oneFile {
		served := "Downloaded " + other + " to " + nfd + " (1 KiB): created."
		if isError || text != served {
			t.Errorf("the two normalisations being two files here, expected %q, got %v: %q", served, isError, text)
		}
		expectContent(t, filepath.Join(bt.local, nfd), content, 0o644)
		if got := bt.servers["two"].fake.count(); got != 1 {
			t.Errorf("expected the one transfer request of the copy served, got %d", got)
		}
		return
	}
	// the two names print the same, so this sentence reads as naming one file twice: compared as
	// the bytes they are, which is the only way the two spellings are two at all
	refusal := "A transfer to " + nfc + " from " + held + " on one is under way, and " + nfd + " is that file: " +
		"wait for it with its paths and that server, or stop it with cancel."
	if !isError || text != refusal {
		t.Errorf("the two normalisations being one file here, expected the refusal %q, got %v: %q", refusal, isError,
			text)
	}
	// refused, and not served alongside the download holding the file: its own server is never asked
	if got := bt.servers["two"].fake.count(); got != 0 {
		t.Errorf("expected the refused download to ask nothing of two, got %d requests", got)
	}
}
