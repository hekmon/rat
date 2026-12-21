package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hekmon/rat/connect"
	"golang.org/x/sys/unix"
)

// claimAt returns the claim ratd holds at path, nil without one: what a transfer under way holds,
// a portal's or an upload's (see portals). The first of them where two uploads writing in place
// share the path, which claimsAt counts.
func claimAt(d *daemon, path string) *claim {
	if held := claimsAt(d, path); len(held) > 0 {
		return held[0]
	}
	return nil
}

// claimsAt returns every claim ratd holds at path, in the order they were taken.
func claimsAt(d *daemon, path string) []*claim {
	d.portals.mu.Lock()
	defer d.portals.mu.Unlock()
	return append([]*claim(nil), d.portals.open[path]...)
}

// oneFile tells whether path and other name one file on the file system under them, by asking it
// the question the code asks: it creates a file at path, looks at both names and compares what
// they are. Measured answers, which this never assumes: APFS folds case and Unicode normalisation,
// so both reach one file; ext4 and overlayfs fold neither, and the two names are two files; a path
// through a symbolic link among its directories reaches one file on every file system measured. A
// spelling test asserts what is correct where it runs — refused where the names are one file, both
// served where they are two — and skips nothing.
func oneFile(t *testing.T, path, other string) bool {
	t.Helper()
	if err := os.WriteFile(path, []byte("probe"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	at, err := os.Lstat(other)
	return err == nil && os.SameFile(info, at)
}

// spelling is a pair of paths which may name one file: the one a transfer asks for, and another
// spelling of it.
type spelling struct {
	what, path, other string
}

// spellings prepares, under home, the directories the pairs of spellingsOf live in — one per pair,
// so that two cases of one test never meet on one path — and the symbolic link a route leads
// through, and returns the pairs for name.
func spellings(t *testing.T, home, name string) []spelling {
	t.Helper()
	for _, dir := range []string{filepath.Join(home, "case"), filepath.Join(home, "nfc"),
		filepath.Join(home, "real")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(home, "real"), filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}
	return spellingsOf(home, name)
}

// spellingsOf returns the three ways two paths under home may name one file (see the Spelling of a
// transfer): another case, another Unicode normalisation, and a route through a symbolic link
// among the directories, which real and link both lead to. home must be prepared by spellings.
func spellingsOf(home, name string) []spelling {
	// the same name in NFC (one code point for é) and in NFD (e and a combining accent), which a
	// file system folding normalisation reaches one file by
	nfc, nfd := "caf\u00e9-"+name, "cafe\u0301-"+name
	return []spelling{
		{"case", filepath.Join(home, "case", name), filepath.Join(home, "case", strings.ToUpper(name))},
		{"normalisation", filepath.Join(home, "nfc", nfc), filepath.Join(home, "nfc", nfd)},
		{"route", filepath.Join(home, "real", name), filepath.Join(home, "link", name)},
	}
}

// spellingOf returns the pair of what, one of spellingsOf's three, for name under home.
func spellingOf(t *testing.T, home, name, what string) spelling {
	t.Helper()
	for _, tc := range spellingsOf(home, name) {
		if tc.what == what {
			return tc
		}
	}
	t.Fatalf("no spelling named %s", what)
	return spelling{}
}

// openAnswer opens a portal at path through client and returns the answer with, for a refusal, its
// sentence: the body of a portal opened waits for a command, so only a refused one is read.
func (pt *portalTest) openAnswer(t *testing.T, client *http.Client, path string) (*http.Response, string) {
	t.Helper()
	resp, _ := pt.open(t, client, path)
	if resp.StatusCode == http.StatusOK {
		return resp, ""
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

// TestPortalOneClaimWhateverTheSpelling guards that the portals of ratd are one claim whether two
// paths are one string or one file: a second portal at another spelling of the path of one open is
// refused where that spelling reaches the same file, and the refusal names the portal holding the
// pipe, its session and the cancel that frees it, rather than telling only that something exists.
// Where the two names are two files, both portals are served, each with its own pipe, which is the
// right answer there: two honest portals must not refuse each other.
func TestPortalOneClaimWhateverTheSpelling(t *testing.T) {
	pt := startPortals(t)
	for _, tc := range spellings(t, pt.home, "out.pipe") {
		t.Run(tc.what, func(t *testing.T) {
			one := oneFile(t, tc.path, tc.other)
			resp, _ := pt.open(t, pt.alice, tc.path)
			made := expectPipe(t, tc.path)
			again, text := pt.openAnswer(t, pt.alice, tc.other)
			if one {
				expectRefused(t, "a portal at the "+tc.what+" spelling", again, text, nil, http.StatusConflict,
					tc.other+" is the pipe of the portal open at "+tc.path+": close it with cancel before opening "+
						"another there.")
				// another session is told whose it is: its own cancel would find none
				byBob, text := pt.openAnswer(t, pt.bob, tc.other)
				expectRefused(t, "a portal of another session", byBob, text, nil, http.StatusConflict,
					tc.other+" is held by a portal of another session, which alone can close it: use another path.")
			} else {
				// two names, two files: the second portal makes its own pipe and is served
				if again.StatusCode != http.StatusOK {
					t.Fatalf("expected the second portal served, the two names being two files, got %s: %q",
						again.Status, text)
				}
				other := expectPipe(t, tc.other)
				if os.SameFile(made, other) {
					t.Errorf("expected two pipes, got one at %s and %s", tc.path, tc.other)
				}
				if closed, text := pt.closePortal(t, pt.alice, tc.other); closed.StatusCode != http.StatusOK {
					t.Fatalf("closing the second portal: %s: %q", closed.Status, text)
				}
			}
			if closed, text := pt.closePortal(t, pt.alice, tc.path); closed.StatusCode != http.StatusOK {
				t.Fatalf("closing the portal: %s: %q", closed.Status, text)
			}
			if _, err := readBody(t, resp.Body); err != nil {
				t.Errorf("expected the body of the portal ended, got %v", err)
			}
			expectPacked(t, tc.path, made)
		})
	}
}

// TestTwoUploadsAtOnePath guards that two uploads to one remote path are one claim: the second is
// refused, naming the upload under way and whose session it is, and refused before it sends a byte
// of its body — where without a claim both would run and the second would learn only once ratd
// placed its file, a whole copy sent for a refusal one look gives for nothing. The first lands
// whole.
func TestTwoUploadsAtOnePath(t *testing.T) {
	pt := startPortals(t)
	path := filepath.Join(pt.home, "app.bin")
	body, feed := io.Pipe()
	first := make(chan error, 1)
	go func() {
		resp, _, err := sendTransfer(pt.alice, newUpload(t, pt.r.addr, path, body, "0644", false))
		if err == nil && resp.StatusCode != http.StatusCreated {
			t.Errorf("expected the first upload created, got %s", resp.Status)
		}
		first <- err
	}()
	eventually(t, "the first upload holding its path", func() bool { return claimAt(pt.r.d, path) != nil })
	for _, tc := range []struct {
		what   string
		client *http.Client
		text   string
	}{
		{"of its own session", pt.alice,
			"An upload to " + path + " is under way: wait for it to end, or cancel it, before using that path."},
		{"of another session", pt.bob,
			path + " is held by an upload of another session: wait for it to end, or use another path."},
	} {
		second := &fileBody{content: []byte("second")}
		resp, text, err := sendTransfer(tc.client, newUpload(t, pt.r.addr, path, second, "0644", true))
		expectRefused(t, "a second upload "+tc.what, resp, text, err, http.StatusConflict, tc.text)
		if taken := second.taken.Load(); taken != 0 {
			t.Errorf("expected the second upload %s refused before its body, got %d bytes taken", tc.what, taken)
		}
	}
	if _, err := feed.Write([]byte("whole")); err != nil {
		t.Fatal(err)
	}
	if err := feed.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-first; err != nil {
		t.Fatalf("the first upload: %v", err)
	}
	expectFile(t, path, "whole", 0o644&^umask())
	expectNoTemporary(t, pt.home)
	// the path is free once the upload is answered: the claim goes with it
	if c := claimAt(pt.r.d, path); c != nil {
		t.Errorf("expected nothing holding %s once the upload ended, got %v", path, c)
	}
}

// TestPortalAtUploadUnderWay guards a portal arriving at the path of an upload under way: refused,
// naming the upload rather than making its pipe where the upload is about to put its file, which
// would leave both holding one path and the upload refused once its whole body had been sent.
func TestPortalAtUploadUnderWay(t *testing.T) {
	pt := startPortals(t)
	path := filepath.Join(pt.home, "in.pipe")
	body, feed := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, _, err := sendTransfer(pt.alice, newUpload(t, pt.r.addr, path, body, "0644", false))
		done <- err
	}()
	eventually(t, "the upload holding its path", func() bool { return claimAt(pt.r.d, path) != nil })
	resp, text := pt.openAnswer(t, pt.alice, path)
	expectRefused(t, "a portal at the path of an upload", resp, text, nil, http.StatusConflict,
		"An upload to "+path+" is under way: wait for it to end, or cancel it, before using that path.")
	if _, err := os.Lstat(path); err == nil {
		t.Errorf("expected nothing made at %s by the refused portal", path)
	}
	if err := feed.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("the upload: %v", err)
	}
	// looked at before it is read: a pipe the refused portal made would hold the read of the file
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("expected the file of the upload at %s, got %v, %v", path, info, err)
	}
	expectFile(t, path, "", 0o644&^umask())
}

// TestUploadAtPortalPipe guards an upload meeting the pipe of a portal: it is told that a portal
// holds the path, whose session it is and that cancel frees it, and not only that what is there is
// not a regular file — whatever overwrite says, a pipe being refused before the flag is read. At
// another name of the pipe the refusal names the portal's own path, which is where the pipe is and
// what a cancel takes.
func TestUploadAtPortalPipe(t *testing.T) {
	pt := startPortals(t)
	path := filepath.Join(pt.home, "in.pipe")
	resp, _ := pt.open(t, pt.alice, path)
	made := expectPipe(t, path)
	notRegular := path + " is not a regular file (a FIFO): transfers only copy regular files. "
	for _, tc := range []struct {
		what      string
		overwrite bool
	}{{"without overwrite", false}, {"with overwrite", true}} {
		sent := &fileBody{content: []byte("data")}
		answer, text, err := sendTransfer(pt.alice, newUpload(t, pt.r.addr, path, sent, "0644", tc.overwrite))
		expectRefused(t, "an upload at a portal's pipe "+tc.what, answer, text, err, http.StatusConflict,
			notRegular+"A portal is open at "+path+": close it with cancel before uploading there.")
		if taken := sent.taken.Load(); taken != 0 {
			t.Errorf("expected the upload %s refused before its body, got %d bytes taken", tc.what, taken)
		}
	}
	byBob, text, err := sendTransfer(pt.bob, newUpload(t, pt.r.addr, path, &fileBody{content: []byte("data")},
		"0644", true))
	expectRefused(t, "an upload of another session", byBob, text, err, http.StatusConflict,
		notRegular+path+" is held by a portal of another session, which alone can close it: use another path.")
	if closed, text := pt.closePortal(t, pt.alice, path); closed.StatusCode != http.StatusOK {
		t.Fatalf("closing the portal: %s: %q", closed.Status, text)
	}
	if _, err := readBody(t, resp.Body); err != nil {
		t.Errorf("expected the body of the portal ended, got %v", err)
	}
	expectPacked(t, path, made)
}

// TestUploadAtPortalPipeSpelled guards the same refusal reached by identity rather than by the
// string: an upload asking for another spelling of the path of a portal, which reaches its pipe
// where the file system says the two names are one file. The upload is refused, naming the portal
// and its own path; where the two names are two files, the upload is served, which is correct
// there, and the pipe is left alone.
func TestUploadAtPortalPipeSpelled(t *testing.T) {
	pt := startPortals(t)
	for _, tc := range spellings(t, pt.home, "in.pipe") {
		t.Run(tc.what, func(t *testing.T) {
			one := oneFile(t, tc.path, tc.other)
			resp, _ := pt.open(t, pt.alice, tc.path)
			made := expectPipe(t, tc.path)
			answer, text, err := sendTransfer(pt.alice, newUpload(t, pt.r.addr, tc.other,
				&fileBody{content: []byte("data")}, "0644", true))
			if one {
				expectRefused(t, "an upload at the "+tc.what+" spelling of a pipe", answer, text, err,
					http.StatusConflict, tc.other+" is not a regular file (a FIFO): transfers only copy regular files. "+
						tc.other+" is the pipe of the portal open at "+tc.path+": close it with cancel before "+
						"uploading there.")
			} else if err != nil || answer.StatusCode != http.StatusCreated {
				t.Fatalf("expected the upload served, the two names being two files, got %v, %v: %q", answer, err, text)
			}
			if info, err := os.Lstat(tc.path); err != nil || !os.SameFile(info, made) {
				t.Errorf("expected the pipe of the portal left at %s, got %v, %v", tc.path, info, err)
			}
			if closed, text := pt.closePortal(t, pt.alice, tc.path); closed.StatusCode != http.StatusOK {
				t.Fatalf("closing the portal: %s: %q", closed.Status, text)
			}
			if _, err := readBody(t, resp.Body); err != nil {
				t.Errorf("expected the body of the portal ended, got %v", err)
			}
			expectPacked(t, tc.path, made)
		})
	}
}

// TestUploadMeetsPortalWhilePlacing guards the one pair the claim can not close, two different
// spellings of a path nothing has created yet, and what its refusal must say: an upload under way
// at one name, a portal opened at another name of it, which the registry tells apart by their
// strings and which no file exists under yet, so both run; the upload then meets the pipe where it
// puts its file, once its whole body came, and is told there which portal holds the path and that
// cancel frees it. The pipe is left alone and the portal closes normally.
func TestUploadMeetsPortalWhilePlacing(t *testing.T) {
	pt := startPortals(t)
	// the route, which reaches one file on every file system measured: the upload asks for the
	// directory itself, the portal for the one the symbolic link leads to
	real := filepath.Join(pt.home, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(pt.home, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	path, other := filepath.Join(real, "data.csv"), filepath.Join(link, "data.csv")
	body, feed := io.Pipe()
	answered := make(chan refusedOpen, 1)
	go func() {
		resp, text, err := sendTransfer(pt.alice, newUpload(t, pt.r.addr, path, body, "0644", true))
		answered <- refusedOpen{resp, text, err}
	}()
	eventually(t, "the upload holding its path", func() bool { return claimAt(pt.r.d, path) != nil })
	resp, _ := pt.open(t, pt.alice, other)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected the portal opened at the other spelling, got %s", resp.Status)
	}
	made := expectPipe(t, other)
	if _, err := feed.Write([]byte("rows")); err != nil {
		t.Fatal(err)
	}
	if err := feed.Close(); err != nil {
		t.Fatal(err)
	}
	refused := <-answered
	expectRefused(t, "an upload meeting a pipe where it places its file", refused.resp, refused.body, refused.err,
		http.StatusConflict, path+" is not a regular file (a FIFO): transfers only copy regular files. "+path+
			" is the pipe of the portal open at "+other+": close it with cancel before uploading there.")
	if info, err := os.Lstat(path); err != nil || !os.SameFile(info, made) {
		t.Errorf("expected the pipe of the portal left, got %v, %v", info, err)
	}
	expectNoTemporary(t, pt.home)
	if closed, text := pt.closePortal(t, pt.alice, other); closed.StatusCode != http.StatusOK {
		t.Fatalf("closing the portal: %s: %q", closed.Status, text)
	}
	if _, err := readBody(t, resp.Body); err != nil {
		t.Errorf("expected the body of the portal ended, got %v", err)
	}
	expectPacked(t, other, made)
}

// TestTransferSpelledOtherwise guards a transfer meeting a file whose name is not the spelling the
// call gave: it is refused, naming the name the directory holds, rather than answering about a name
// no file carries — an upload with overwrite told a file replaced where the directory holds another
// name and none of its own, which is a success sentence for a file that does not exist. Without
// overwrite the refusal of a file existing carries the name too, and a download of what it does not
// copy likewise. Where the two names are two files, both uploads are served at the name they were
// given — the first creating that file, the second replacing it — and the file at the other name is
// left as it was, which is correct there.
func TestTransferSpelledOtherwise(t *testing.T) {
	pt := startPortals(t)
	for _, tc := range spellings(t, pt.home, "app.bin") {
		t.Run(tc.what, func(t *testing.T) {
			one := oneFile(t, tc.path, tc.other)
			if err := os.WriteFile(tc.path, []byte("kept"), 0o644); err != nil {
				t.Fatal(err)
			}
			// A route is a name of its own: the directory the path leads through holds the name
			// given, so nothing is spelled otherwise there, where the two names are one file all
			// the same.
			spelled := ""
			if one && tc.what != "route" {
				spelled = " The file there is " + tc.path + ", which the name given matched by case or by Unicode " +
					"normalisation: use that path."
			}
			resp, text, err := sendTransfer(pt.alice, newUpload(t, pt.r.addr, tc.other,
				&fileBody{content: []byte("new")}, "0644", false))
			if one {
				expectRefused(t, "an upload without overwrite", resp, text, err, http.StatusPreconditionFailed,
					tc.other+" exists: set overwrite to replace it."+spelled)
			} else if err != nil || resp.StatusCode != http.StatusCreated {
				// two names, two files: nothing is at the name this call gave, so it creates the
				// file there, and the upload below meets what it left
				t.Fatalf("expected the upload created, the two names being two files, got %v, %v: %q", resp, err, text)
			}
			resp, text, err = sendTransfer(pt.alice, newUpload(t, pt.r.addr, tc.other,
				&fileBody{content: []byte("new")}, "0644", true))
			switch {
			case spelled != "":
				expectRefused(t, "an upload with overwrite", resp, text, err, http.StatusConflict,
					"No file is named "+tc.other+"."+spelled)
				expectFile(t, tc.path, "kept", 0o644)
			case one:
				// the file the route leads to is replaced, the agent told of the path it gave
				if err != nil || resp.StatusCode != http.StatusNoContent {
					t.Fatalf("expected the upload through the link served, got %v, %v: %q", resp, err, text)
				}
				expectFile(t, tc.path, "new", 0o644)
			default:
				// two names, two files: the upload above created the file at the name it gave, so
				// this one replaces it, the file at the other name left as it was
				if err != nil || resp.StatusCode != http.StatusNoContent {
					t.Fatalf("expected the upload replaced, the two names being two files, got %v, %v: %q", resp, err,
						text)
				}
				expectFile(t, tc.other, "new", 0o644&^umask())
				expectFile(t, tc.path, "kept", 0o644)
			}
			if spelled == "" {
				return
			}
			expectNoTemporary(t, pt.home)
			// a download of what it does not copy names the spelling too
			pipe := spellingOf(t, pt.home, "out.pipe", tc.what)
			if err := unix.Mkfifo(pipe.path, 0o644); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			resp, text, err = sendTransfer(pt.alice, newDownload(t, pt.r.addr, pipe.other).WithContext(ctx))
			expectRefused(t, "a download of a FIFO spelled otherwise", resp, text, err, http.StatusConflict,
				pipe.other+" is not a regular file (a FIFO): transfers only copy regular files. The file there is "+
					pipe.path+", which the name given matched by case or by Unicode normalisation: use that path.")
		})
	}
}

// TestUploadThroughLinkedDirectory guards what the spelling rule must never refuse: a path through
// a symbolic link among its directories, which transfers follow on purpose, is a true name of the
// file it reaches. An upload to it creates the file, and a second one replaces it, both told of the
// path they were given.
func TestUploadThroughLinkedDirectory(t *testing.T) {
	pt := startPortals(t)
	real := filepath.Join(pt.home, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(pt.home, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(link, "app.bin")
	resp, text, err := sendTransfer(pt.alice, newUpload(t, pt.r.addr, path, &fileBody{content: []byte("one")},
		"0644", false))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected the upload created, got %v, %v: %q", resp, err, text)
	}
	resp, text, err = sendTransfer(pt.alice, newUpload(t, pt.r.addr, path, &fileBody{content: []byte("two")},
		"0644", true))
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("expected the upload replaced, got %v, %v: %q", resp, err, text)
	}
	expectFile(t, filepath.Join(real, "app.bin"), "two", 0o644&^umask())
	if resp.Header.Get(connect.HeaderMode) == "" {
		t.Errorf("expected the mode of the file replaced, got %v", resp.Header)
	}
}

// TestThirdTransferRefusedAtTwoUploadsInPlace guards the one pair of transfers ratd lets share a
// remote path — two uploads writing in place, which fileLocks serialises — against everything else
// arriving there: both hold an entry of their own, so a third transfer meets one of them whichever
// of the two is still running, and is refused before its body. Both moments are driven: an upload
// arriving while the two are under way, which the first of the pair answers for, and one arriving
// once the first has been answered and the second is writing, which only the second's own entry
// answers for.
//
// With an entry for the first alone, the path is free the moment that one is answered, while the
// second is still writing into the file: a third upload then replaces the file under it and both
// are answered as done, the copy of one of them lost — which is what the exemption of the pair must
// not cost.
func TestThirdTransferRefusedAtTwoUploadsInPlace(t *testing.T) {
	waiting := waitingLocks(t)
	r, client, home := transferRatd(t)
	path := filepath.Join(home, "app.bin")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	// the first upload in place, its body fed by the test: it holds the lock of the file while the
	// rest of the test runs
	body, feed := io.Pipe()
	first := make(chan error, 1)
	go func() {
		_, _, err := sendTransfer(client, newUploadInPlace(t, r.addr, path, body, true))
		first <- err
	}()
	chunk := bytes.Repeat([]byte("a"), 64<<10)
	if _, err := feed.Write(chunk); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the first upload writing", func() bool {
		info, err := os.Stat(path)
		return err == nil && info.Size() >= int64(len(chunk))
	})
	// the second upload in place, which waits for that lock before its go-ahead
	secondBody, feedSecond := io.Pipe()
	second := make(chan error, 1)
	go func() {
		resp, text, err := sendTransfer(client, newUploadInPlace(t, r.addr, path, secondBody, true))
		if err == nil && resp.StatusCode != http.StatusNoContent {
			t.Errorf("expected the second upload written in place, got %s: %s", resp.Status, text)
		}
		second <- err
	}()
	expectWaiting(t, waiting, path)
	held := claimsAt(r.d, path)
	if len(held) != 2 {
		t.Errorf("expected both uploads writing in place to hold their path, %d claims held", len(held))
	}
	// the first of the two moments a third transfer may arrive in: both under way, which the first
	// of the pair answers for
	refused := "An upload to " + path + " is under way: wait for it to end, or cancel it, before using that path."
	early := &fileBody{content: []byte("early")}
	resp, text, err := sendTransfer(client, newUpload(t, r.addr, path, early, "0644", true))
	expectRefused(t, "an upload while both of the pair are under way", resp, text, err, http.StatusConflict, refused)
	if taken := early.taken.Load(); taken != 0 {
		t.Errorf("expected that upload refused before its body, got %d bytes taken", taken)
	}
	// the first ends: the second takes the lock and writes, holding the path by its own entry
	if err := feed.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-first; err != nil {
		t.Fatalf("the first upload: %v", err)
	}
	// Waited for by the entry of the first going, not by one entry being left: the second moment is
	// what this test is named for, and a wait for one entry left never reaches it where the second
	// holds none — the very state the third transfer below must fail on, which would otherwise be
	// reported as a wait that timed out, about a count, with nothing said of what a transfer
	// arriving there is served or refused.
	var firstHeld *claim
	if len(held) > 0 {
		firstHeld = held[0]
	}
	eventually(t, "the claim of the first upload in place released", func() bool {
		return !slices.Contains(claimsAt(r.d, path), firstHeld)
	})
	if left := claimsAt(r.d, path); len(left) != 1 {
		t.Errorf("expected the second upload holding its path alone, %d claims held", len(left))
	}
	third := &fileBody{content: []byte("third")}
	resp, text, err = sendTransfer(client, newUpload(t, r.addr, path, third, "0644", true))
	expectRefused(t, "a third upload", resp, text, err, http.StatusConflict, refused)
	if taken := third.taken.Load(); taken != 0 {
		t.Errorf("expected the third upload refused before its body, got %d bytes taken", taken)
	}
	if _, err := feedSecond.Write([]byte("new")); err != nil {
		t.Fatal(err)
	}
	if err := feedSecond.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatalf("the second upload: %v", err)
	}
	expectFile(t, path, "new", 0o644)
	if c := claimAt(r.d, path); c != nil {
		t.Errorf("expected nothing holding %s once both uploads ended, got %v", path, c)
	}
}
