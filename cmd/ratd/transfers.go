package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hekmon/rat/cmd/ratd/tools"
	"github.com/hekmon/rat/connect"
	"github.com/hekmon/rat/internal/stamp"
	"github.com/hekmon/rat/internal/tempname"
	"github.com/hekmon/rat/internal/version"
	"github.com/hekmon/rat/mtls"
	"golang.org/x/sys/unix"
)

// The file transfers of rat copy files by path between the machine of a harness and this one (see
// File transfers in the README): their bytes travel over two endpoints next to the MCP one, never
// through MCP, the file being the body and headers describing it (see package connect for the
// contract). ratd reads and writes the files itself, as it does for write_file and read_file.

// direction tells a transfer's way: an upload writes a file here, a download reads one.
type direction string

const (
	upload   direction = "upload"
	download direction = "download"
)

// errSymbolicLink is the error of a transfer whose path ends with a symbolic link (see
// linkRefusal).
var errSymbolicLink = errors.New("symbolic link")

// errChanged is the error of a download whose file changed while being read.
var errChanged = errors.New("file changed while read")

// errNoTrueSize is the error of a download whose file tells a size that is not that of its
// content (see noTrueSizeRefusal).
var errNoTrueSize = errors.New("size not that of the content")

// addTransfers serves the file transfers on mux, behind the same client checks as MCP requests.
// GET also answers HEAD, with the headers of a download and no body. A POST or a GET asking
// Rat-Pipe opens a portal (see uploadPipe and downloadPipe), which DELETE closes (see closePortal).
func (d *daemon) addTransfers(mux *http.ServeMux) {
	mux.Handle(http.MethodPost+" "+connect.UploadPath, d.transferHandler(upload, d.upload))
	mux.Handle(http.MethodGet+" "+connect.DownloadPath, d.transferHandler(download, d.download))
	mux.Handle(http.MethodDelete+" "+connect.DownloadPath, d.closePortal(download))
	mux.Handle(http.MethodDelete+" "+connect.UploadPath, d.closePortal(upload))
}

// transferHandler returns the handler of the transfers going way, which serve runs, writing the
// answer itself and returning what the log line tells. It names the session by the client
// certificate, as for an MCP request, records it in the status with the transfer in flight, tells
// the version of ratd in every answer, has the stop cut its connection at once (see links), and
// logs it in one line, as a tool call: the path and the size, never the content.
func (d *daemon) transferHandler(way direction, serve func(http.ResponseWriter, *http.Request) result) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set(connect.HeaderVersion, version.Module())
		var session string
		if req.TLS != nil {
			session = mtls.PeerName(*req.TLS)
		}
		if session == "" {
			http.Error(w, "A client certificate naming the session is required.", http.StatusBadRequest)
			return
		}
		start := time.Now()
		d.status.see(session, start)
		d.status.transferStarted()
		defer d.status.transferEnded()
		d.links.register(req)
		r := serve(w, req)
		attrs := []any{"session", session, "remote", req.RemoteAddr, "direction", way, "outcome", r.outcome.String(),
			"duration", time.Since(start)}
		attrs = append(attrs, r.attrs...)
		if r.err != nil {
			attrs = append(attrs, "error", r.err)
		}
		d.logger.Log(context.Background(), r.level, "transfer", attrs...)
	})
}

// refuse answers status with the text of r, a refused or failed transfer, for rat to relay to the
// agent, and returns r for the log line.
func refuse(w http.ResponseWriter, status int, r result) result {
	http.Error(w, r.text, status)
	r.outcome = failed
	r.attrs = append(r.attrs, "status", status)
	return r
}

// transferStatus returns the HTTP status of a transfer that failed with err, a file operation:
// its text tells the rest.
func transferStatus(err error) int {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return http.StatusNotFound
	case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.EROFS):
		return http.StatusForbidden
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT), errors.Is(err, syscall.EFBIG):
		return http.StatusInsufficientStorage
	case errors.Is(err, syscall.ENOTDIR), errors.Is(err, syscall.EISDIR), errors.Is(err, fs.ErrExist),
		errors.Is(err, syscall.ELOOP):
		// the path meets what it can not go through: a file, a link leading nowhere where a
		// directory must be created, links looping
		return http.StatusConflict
	case errors.Is(err, syscall.ENAMETOOLONG), errors.Is(err, syscall.EILSEQ):
		// the path the request names can be no file: a name too long, or one that is not UTF-8
		// where the file system takes UTF-8 alone (APFS); a mistake of the client, not of ratd
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

// transferPath returns the path a transfer request names (connect.HeaderPath), absolute and clean,
// or the refusal of a missing, undecodable or relative one, and, for a path ratd makes something
// at (made: the file an upload writes, the pipe of a portal whichever way it goes), of one naming
// a directory by its form (see destinationPath).
func transferPath(req *http.Request, made bool) (string, *result) {
	value := req.Header.Get(connect.HeaderPath)
	if value == "" {
		return "", &result{outcome: failed, err: connect.ErrHeader,
			text: connect.HeaderPath + " is missing: a transfer names its file on the machine of the terminals."}
	}
	named, err := connect.DecodePath(value)
	if err != nil {
		return "", &result{outcome: failed, err: err, text: err.Error() + "."}
	}
	resolve := absolutePath
	if made {
		resolve = destinationPath
	}
	path, err := resolve(named)
	if err != nil {
		return "", &result{outcome: failed, err: err, text: pathRefusal(named, err)}
	}
	return path, nil
}

// errStopping is the error of a transfer cut because ratd stops (see links).
var errStopping = errors.New("cut: ratd stopping")

// cutError returns err, a transfer's connection failing, as errStopping when ratd stops.
func (d *daemon) cutError(err error) error {
	select {
	case <-d.stopping:
		return errStopping
	default:
		return err
	}
}

// targetError returns err, of a file operation of an upload to path, naming path rather than the
// temporary file: the agent never sees it.
func targetError(err error, path string) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return &fs.PathError{Op: pathErr.Op, Path: path, Err: pathErr.Err}
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		return &fs.PathError{Op: linkErr.Op, Path: path, Err: linkErr.Err}
	}
	return err
}

// linkRefusal refuses a transfer of path, a symbolic link: a transfer copies files, and never
// follows a link at the end of its path (the links among the directories above are followed, as
// any program does). A rename would replace the link itself, where write_file follows it, and
// both would surprise. The text tells the path the link leads to, every link resolved, for the
// agent to use it; for a link leading nowhere, where it leads as written.
func linkRefusal(path string, way direction) *result {
	r := &result{outcome: failed, err: errSymbolicLink}
	real, err := filepath.EvalSymlinks(path)
	if err == nil {
		r.text = fmt.Sprintf("%s is a symbolic link to %s, which transfers do not follow: use that path instead.",
			path, real)
		return r
	}
	target, readErr := os.Readlink(path)
	if readErr != nil {
		r.text = fmt.Sprintf("%s is a symbolic link, which transfers do not follow.", path)
		return r
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(path), target)
	}
	// links looping: EvalSymlinks tells it too many links, the system ELOOP
	_, statErr := os.Stat(path)
	switch {
	case errors.Is(statErr, syscall.ELOOP) && way == upload:
		r.text = fmt.Sprintf("%s is a symbolic link to %s, a loop of links leading to no file: remove the link in a "+
			"terminal, then upload again.", path, target)
	case errors.Is(statErr, syscall.ELOOP):
		r.text = fmt.Sprintf("%s is a symbolic link to %s, a loop of links leading to no file.", path, target)
	case !errors.Is(err, fs.ErrNotExist):
		r.text = fmt.Sprintf("%s is a symbolic link to %s, which transfers do not follow: use that path instead.",
			path, target)
	case way == upload:
		r.text = fmt.Sprintf("%s is a symbolic link to %s, which does not exist: transfers do not follow links, "+
			"upload to that path to create the file.", path, target)
	default:
		r.text = fmt.Sprintf("%s is a symbolic link to %s, which does not exist: there is no file to download.",
			path, target)
	}
	return r
}

// transferNotRegular refuses a transfer of path, described by info, which is not a regular file:
// a directory, a FIFO (it would block, and never end), a device (/dev/zero never ends).
func transferNotRegular(path string, info fs.FileInfo, way direction) *result {
	mode := info.Mode()
	if mode.IsDir() {
		text := fmt.Sprintf("%s is a directory, not a file.", path)
		if way == download {
			text = fmt.Sprintf("%s is a directory, not a file: transfers copy one file, archive it first (tar).", path)
		}
		return &result{outcome: failed, err: syscall.EISDIR, text: text}
	}
	return &result{outcome: failed, err: fmt.Errorf("not a regular file: %s", mode.Type()), text: fmt.Sprintf(
		"%s is not a regular file (%s): transfers only copy regular files.", path, kindText(mode))}
}

// upload writes the file of req at the path it names, all or nothing: into a temporary file next
// to it, put in its place once complete (see placeFile), the file replaced keeping its own
// permission bits, and its setuid or setgid bit told lost (connect.HeaderNote).
// What the headers alone refuse is refused before the client sends any byte, when it waits for
// ratd's go-ahead (Expect: 100-continue): a file existing without Rat-Overwrite, a symbolic link,
// what is not a regular file, a file its directory holds under another name than the one asked
// for (see spellingRefusal), a path another transfer of ratd holds (see portals), a path the
// system fails to look at (a name too long), a body that is not bytes. A body cut short (the
// client failing it, its file having changed, or the connection lost) leaves no file. Missing
// directories are created, as write_file does, and named in the answer, a 201 or a failure leaving
// them, for an agent to catch a typo. With Rat-In-Place, a file replaced is written into instead
// (see uploadInPlace); without it, one ratd's user can write but
// not replace by a new file (its directory refusing a new file, the sticky bit a file of another
// user) is refused telling the agent to set in_place: before any byte is sent when the temporary
// file can not be created, once they all came when the rename is refused. With Rat-Pipe, the
// upload is a portal instead (see uploadPipe).
func (d *daemon) upload(w http.ResponseWriter, req *http.Request) result {
	pipe, err := connect.ParsePipe(req.Header.Get(connect.HeaderPipe))
	if err != nil {
		return refuse(w, http.StatusBadRequest, result{err: err, text: err.Error() + "."})
	}
	if pipe {
		return d.uploadPipe(w, req)
	}
	if refused := octetStreamRefusal(req); refused != nil {
		return refuse(w, http.StatusUnsupportedMediaType, *refused)
	}
	path, refused := transferPath(req, true)
	if refused != nil {
		return refuse(w, http.StatusBadRequest, *refused)
	}
	attrs := []any{"path", path}
	overwrite, err := connect.ParseOverwrite(req.Header.Get(connect.HeaderOverwrite))
	if err != nil {
		return refuse(w, http.StatusBadRequest, result{err: err, attrs: attrs, text: err.Error() + "."})
	}
	inPlace, err := connect.ParseInPlace(req.Header.Get(connect.HeaderInPlace))
	if err != nil {
		return refuse(w, http.StatusBadRequest, result{err: err, attrs: attrs, text: err.Error() + "."})
	}
	mode, err := connect.ParseMode(req.Header.Get(connect.HeaderMode))
	if err != nil {
		return refuse(w, http.StatusBadRequest, result{err: err, attrs: attrs, text: err.Error() + "."})
	}
	created, refused := d.createDirectories(filepath.Dir(path))
	if refused != nil {
		return refuse(w, transferStatus(refused.err), withAttrs(*refused, attrs))
	}
	// From now on, a failure names the directories created, which it leaves, as the answer of a
	// file created does: an agent catches a typo the same way.
	fail := func(status int, r result) result {
		if len(created) > 0 {
			r.text += " " + createdText(created)
		}
		return refuse(w, status, r)
	}
	writeFailure := func(err error) result {
		err = targetError(err, path)
		return fail(transferStatus(err), withAttrs(d.fileFailure(err, "Writing "+path, written, false), attrs))
	}
	// A new file denied a place at path (its directory refusing a new file, the sticky bit refusing
	// to replace a file of another user) does not mean that the file there can not be written, which
	// writeFailure would tell of any permission denied: ratd's user may write into it, which
	// access(2) checks, a missing file failing it. The agent is then told to ask for that
	// (in_place), rather than told a falsehood it would believe. A file its own permission refuses
	// too is told so: in_place would only bring a second refusal.
	placeFailure := func(err error) result {
		if !errors.Is(err, fs.ErrPermission) || unix.Access(path, unix.W_OK) != nil {
			return writeFailure(err)
		}
		return fail(http.StatusForbidden, result{err: err, attrs: attrs, text: fmt.Sprintf(
			"Permission denied: an upload puts a new file in place of %[1]s, which %[2]s refuses to %[3]s, the "+
				"user the terminals run as: set in_place to write into %[1]s itself, which a copy cut or canceled "+
				"leaves partly written.", path, filepath.Dir(path), d.user)})
	}
	// The place of the file is checked now, before any byte is sent, and again once they all came.
	// A failure to look is refused now too, rather than met when placing the file, once all the
	// bytes came: the temporary file, under a name of its own, may not meet it (a name too long,
	// the temporary one cut to fit: see package tempname). It is looked at once its directories
	// are there: under one missing, the system stops at it, telling the file missing whatever its
	// name. Directories are only created for a file that can not exist yet, so only a failure to
	// look can refuse it then, leaving them, as a write failing later does.
	session := mtls.PeerName(*req.TLS)
	writesInPlace := false
	switch info, err := os.Lstat(path); {
	case err == nil:
		if r := d.checkReplaced(path, info, overwrite, session); r != nil {
			return fail(refusalStatus(r), withAttrs(*r, attrs))
		}
		// in_place means nothing where no file is there to write into: the upload then puts a new
		// one in place, as without it
		writesInPlace = inPlace
	case !errors.Is(err, fs.ErrNotExist):
		return writeFailure(err)
	}
	// The claim of the upload, taken before any byte is read: the go-ahead the client waits for
	// goes with the first read of the body, so a second transfer meeting this path is refused for
	// nothing rather than after a whole copy. It holds the path until this upload is answered,
	// nothing being created at the path before the file is put in place, and a second upload or a
	// portal meeting it there is told which transfer holds it (see portals).
	held := &claim{path: path, session: session, inPlace: writesInPlace}
	if holder := d.portals.add(held); holder != nil {
		return fail(http.StatusConflict, result{err: fs.ErrExist, attrs: attrs,
			text: heldText(path, holder, session, "uploading")})
	}
	defer d.portals.remove(held)
	if writesInPlace {
		return d.uploadInPlace(w, req, path, attrs, fail, writeFailure)
	}
	tmp, err := createTemporary(path, mode)
	if err != nil {
		return placeFailure(err)
	}
	// Whatever happens next, the temporary file goes: put in place, it is already gone, or left
	// as a second name of the file (see placeFile).
	defer func() {
		if err := os.Remove(tmp.Name()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			d.logger.Warn("failed to remove the temporary file of an upload", "path", tmp.Name(), "error", err)
		}
	}()
	// The mode of a file created, the umask of ratd taken, which the answer tells, rather than what
	// a look at the file once placed finds: a file moved at once (a watcher of a spool directory)
	// would leave it untold, and one replaced meanwhile would tell the mode of another.
	tmpInfo, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		return writeFailure(err)
	}
	// Reading the body sends the go-ahead the client waits for.
	body := &readErrors{r: req.Body}
	n, err := io.Copy(tmp, body)
	// a network file system may only report a failed write when closing
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	attrs = append(attrs, "bytes", n)
	switch {
	case body.err != nil:
		// The client cut its body, rat failing it on purpose (its file changed, a cancel), or the
		// connection was lost, or ratd stops (see links): nobody may be left to read an answer.
		return fail(http.StatusBadRequest, result{err: d.cutError(body.err), attrs: attrs,
			text: fmt.Sprintf("The upload to %s was cut before its end: nothing was written.", path)})
	case err != nil:
		return writeFailure(err)
	}
	replaced, found, refused, err := d.placeFile(tmp.Name(), path, overwrite, session)
	switch {
	case refused != nil:
		return fail(refusalStatus(refused), withAttrs(*refused, attrs))
	case err != nil:
		return placeFailure(err)
	}
	modeSet := tmpInfo.Mode()
	if replaced {
		modeSet = found.Perm()
	}
	w.Header().Set(connect.HeaderMode, connect.FormatMode(modeSet))
	attrs = append(attrs, "replaced", replaced, "directories_created", len(created))
	if replaced {
		setNote(w, connect.SpecialBitsNote(found))
		w.WriteHeader(http.StatusNoContent)
		return result{attrs: append(attrs, "status", http.StatusNoContent)}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusCreated)
	if len(created) > 0 {
		_, _ = io.WriteString(w, createdText(created))
	}
	return result{attrs: append(attrs, "status", http.StatusCreated)}
}

// octetStreamRefusal refuses the body of req, an upload, unless it is bytes: no Content-Type reads
// as bytes (RFC 9110). Another one is refused: a client sending a form (curl -d @file strips the
// new lines of the file) must find out.
func octetStreamRefusal(req *http.Request) *result {
	declared := req.Header.Get("Content-Type")
	if declared == "" {
		return nil
	}
	if media, _, err := mime.ParseMediaType(declared); err != nil || media != connect.OctetStream {
		return &result{err: connect.ErrHeader, text: fmt.Sprintf("Content-Type %q: files travel as %s.", declared,
			connect.OctetStream)}
	}
	return nil
}

// inPlaceOpening is called with the path of an upload in place once looked at, before it is
// opened: a hook for tests, which replace the file there.
var inPlaceOpening = func(string) {}

// uploadInPlace writes the body of req into the file at path, an existing regular file an upload
// with overwrite replaces, rather than put a new file in its place (Rat-In-Place), as cp writes
// one: the file keeps its hard links, owner, permission bits and extended attributes (the system
// clearing its setuid and setgid bits on a write, which the answer tells), and its directory needs
// no write permission (a file of ratd's user in a directory of root, one of another user under the
// sticky bit of /tmp), the file's own deciding instead, but a body cut short leaves it partly
// written. It is opened without following a link at the end of the path nor blocking, and refused
// if what was opened is not a regular file (the path may name another file by then), before the
// go-ahead: a refusal leaves the file as it was. A write in place into it through ratd under way is
// waited for, before the go-ahead too (see fileLocks), a stop of ratd ending the wait with the file
// as it was; an upload putting a new file at that path, or a portal, is refused instead, the claim
// of this one holding the path while it writes (see portals). It is emptied only once the body
// comes, its first bytes or its end (see emptiedOnWrite): a connection lost before, the go-ahead
// received or not, leaves it as it was too.
// fail and writeFailure are those of upload.
func (d *daemon) uploadInPlace(w http.ResponseWriter, req *http.Request, path string, attrs []any,
	fail func(int, result) result, writeFailure func(error) result) result {
	inPlaceOpening(path)
	attrs = append(attrs, "in_place", true)
	// O_NOFOLLOW refuses a link as the last part of the path only (ELOOP), following those above
	file, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		if info, lookErr := os.Lstat(path); lookErr == nil && info.Mode()&fs.ModeSymlink != 0 {
			return fail(http.StatusConflict, withAttrs(*linkRefusal(path, upload), attrs))
		}
	}
	if err != nil {
		return writeFailure(err)
	}
	opened, err := checkOpened(file)
	var notRegular *notRegularError
	switch {
	case errors.As(err, &notRegular):
		return fail(http.StatusConflict, withAttrs(*transferNotRegular(path, notRegular.info, upload), attrs))
	case err != nil:
		return writeFailure(err)
	}
	// One write in place at a time into a file (see fileLocks), held until the file is closed. Waited
	// for before the go-ahead: the client sends no byte meanwhile, and a stop or the client leaving
	// ending the wait leaves the file as it was.
	release, err := d.inPlace.lock(req.Context(), path, opened, d.stopping)
	defer release()
	if err != nil {
		_ = file.Close()
		return fail(http.StatusBadRequest, result{err: err, attrs: attrs,
			text: fmt.Sprintf("The upload to %s was cut before its end: nothing was written.", path)})
	}
	// Reading the body sends the go-ahead the client waits for. Emptying the file before would leave
	// it empty when the connection is lost before the go-ahead reaches the client, which then can
	// not tell ratd was reached at all.
	into := &emptiedOnWrite{file: file}
	body := &readErrors{r: req.Body}
	n, err := io.Copy(into, body)
	if err == nil {
		// an empty body, which writes nothing: the file emptied all the same, its new content
		err = into.empty()
	}
	// The setuid and setgid bits the write cleared, looked at through the file still open. Told from
	// the look before the bytes alone, a bit the system kept would be told lost: for a writer it lets
	// keep them (root), and for an empty body on macOS, where emptying a file clears nothing. A look
	// failing tells them all lost, what the system does but for those.
	lost := opened.Mode() & (fs.ModeSetuid | fs.ModeSetgid)
	if lost != 0 && err == nil {
		if after, statErr := file.Stat(); statErr == nil {
			lost &^= after.Mode()
		}
	}
	// a network file system may only report a failed write when closing
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	attrs = append(attrs, "bytes", n)
	switch {
	case body.err != nil && !into.emptied:
		// as for a file put in place, nobody may be left to read the answer (see upload)
		return fail(http.StatusBadRequest, result{err: d.cutError(body.err), attrs: attrs,
			text: fmt.Sprintf("The upload to %s was cut before its end: nothing was written.", path)})
	case body.err != nil:
		return fail(http.StatusBadRequest, result{err: d.cutError(body.err), attrs: attrs, text: fmt.Sprintf(
			"The upload to %s was cut before its end: written in place, it is partly written (%s).", path,
			sizeText(int(n)))})
	case err != nil:
		err = targetError(err, path)
		// partial once emptied only: a failure to empty it leaves it as it was
		return fail(transferStatus(err), withAttrs(d.fileFailure(err, "Writing "+path, written, into.emptied),
			attrs))
	}
	w.Header().Set(connect.HeaderMode, connect.FormatMode(opened.Mode()))
	// the one answer of a file written into: asked in place, a file put in place of one that
	// appeared meanwhile answers 204 too (see upload)
	w.Header().Set(connect.HeaderInPlace, "true")
	setNote(w, connect.SpecialBitsNote(lost))
	w.WriteHeader(http.StatusNoContent)
	return result{attrs: append(attrs, "replaced", true, "status", http.StatusNoContent)}
}

// setNote sets note, what ratd tells the agent of a file an upload replaced, in the header of the
// answer, a 204 carrying no body (see connect.HeaderNote): nothing when it is empty.
func setNote(w http.ResponseWriter, note string) {
	if note != "" {
		w.Header().Set(connect.HeaderNote, connect.EncodeError(note))
	}
}

// emptiedOnWrite writes into file, written in place, emptying it before its first write: until the
// body of the upload comes, the file is left as it was.
type emptiedOnWrite struct {
	file    *os.File
	emptied bool
}

func (w *emptiedOnWrite) Write(p []byte) (int, error) {
	if err := w.empty(); err != nil {
		return 0, err
	}
	return w.file.Write(p)
}

// empty empties the file, once.
func (w *emptiedOnWrite) empty() error {
	if w.emptied {
		return nil
	}
	if err := truncateFile(w.file, 0); err != nil {
		return err
	}
	w.emptied = true
	return nil
}

// truncateFile is (*os.File).Truncate, a variable for tests needing a file that fails to be
// emptied, which hardly happens once it is open for writing.
var truncateFile = (*os.File).Truncate

// checkReplaced refuses an upload of session replacing the file at path, described by info (from
// Lstat): a symbolic link, what is not a regular file, a regular file without overwrite, and one
// its directory holds under another name, whatever overwrite says (see spellingRefusal). Every
// refusal names what holds the file where a transfer of this ratd does — the pipe of a portal, and
// the cancel that frees it, rather than a FIFO and nothing else — or, without such a claim, the
// name the directory holds for it: an agent told only what it asked for is told of a file no name
// of its own.
func (d *daemon) checkReplaced(path string, info fs.FileInfo, overwrite bool, session string) *result {
	// One look at the file met, which the refusals below name. A claim holding it names its own
	// path, which is the name the directory holds for the file (a portal makes its pipe under its
	// own spelling), so the directory is read only where no claim answers.
	tell, other := "", ""
	if holder := d.portals.holding(info); holder != nil {
		tell = heldText(path, holder, session, "uploading")
	} else if other = spellingOnDisk(path, info); other != "" {
		tell = spellingText(other)
	}
	told := func(r *result) *result {
		if tell != "" {
			r.text += " " + tell
		}
		return r
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return told(linkRefusal(path, upload))
	case !info.Mode().IsRegular():
		return told(transferNotRegular(path, info, upload))
	case !overwrite:
		r := existsRefusal(path)
		return told(&r)
	case other != "":
		r := spellingRefusal(path, other)
		return &r
	}
	return nil
}

// existsRefusal refuses an upload to path, an existing file, without overwrite.
func existsRefusal(path string) result {
	return result{outcome: failed, err: fs.ErrExist, text: fmt.Sprintf("%s exists: set overwrite to replace it.", path)}
}

// errSpelling is the error of a transfer meeting a file its directory holds under another name
// (see spellingRefusal).
var errSpelling = errors.New("another name on disk")

// spellingRefusal refuses a transfer to path, where the file it met is named other and no file is
// named as the call named it: replacing it would answer the agent about a name that holds no file,
// and leave the file it did not ask for replaced. Told rather than silently taken: a success
// sentence for a path that names nothing is the one an agent can not check.
func spellingRefusal(path, other string) result {
	return result{outcome: failed, err: errSpelling, text: fmt.Sprintf("No file is named %s. %s", path,
		spellingText(other))}
}

// spellingText tells, of the file a transfer met, the name its directory holds for it: the name the
// call gave matched that file by case or by Unicode normalisation (APFS folds both, ext4 neither)
// and carries no file of its own, so the path to use is the one the directory holds.
func spellingText(other string) string {
	return fmt.Sprintf("The file there is %s, which the name given matched by case or by Unicode normalisation: use "+
		"that path.", other)
}

// spellingOnDisk returns the path of the file info describes under the name its directory holds,
// when that name is not the last element of path as the call wrote it, and "" otherwise: where the
// directory holds the name given, where it can not be read, and where no entry of it names that
// file any more, the refusal then standing without the name. Lstat can not answer this, returning
// the name asked for whichever one the file carries.
//
// A path through a symbolic link among its directories, and another name of one file (a hard
// link), are left out by construction: the directory the path leads to holds the name given, which
// is a true name of the file it reaches. Directory components are not compared either: only the
// last one is.
//
// Only a refusal, or a replacement about to be told, pays for the read: a transfer meeting no file
// at its path reads no directory.
func spellingOnDisk(path string, info fs.FileInfo) (other string) {
	dir, name := filepath.Split(path)
	parent, err := os.Open(dir)
	if err != nil {
		return ""
	}
	defer parent.Close()
	// Read in batches, stopping at the name given: the usual answer is that the directory holds it,
	// and a directory of many thousand entries is not read to its end for nothing. The names of the
	// others are kept, the file being told from them by identity afterwards, once the name given is
	// known to be absent: comparing names would have to fold case and normalisation itself, which
	// is the file system's answer to give.
	var others []string
	for {
		entries, err := parent.ReadDir(512)
		for _, entry := range entries {
			if entry.Name() == name {
				return ""
			}
			others = append(others, entry.Name())
		}
		if err != nil {
			// the end of the directory, or a read failing: what was read is all there is to compare
			break
		}
	}
	for _, entry := range others {
		found := filepath.Join(dir, entry)
		if at, err := os.Lstat(found); err == nil && os.SameFile(at, info) {
			return found
		}
	}
	return ""
}

// refusalStatus returns the HTTP status of r, a refusal of checkReplaced: 412 for a file existing
// without overwrite, the precondition of the request failing, 409 for what can not be replaced.
func refusalStatus(r *result) int {
	if errors.Is(r.err, fs.ErrExist) {
		return http.StatusPreconditionFailed
	}
	return http.StatusConflict
}

// readErrors reads r, keeping the error it failed with, other than its end: an upload tells a
// body cut short from a write failing.
type readErrors struct {
	r   io.Reader
	err error
}

func (e *readErrors) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF {
		e.err = err
	}
	return n, err
}

// createTemporary creates the temporary file of an upload to path: next to it, for the rename to
// stay within its file system, hidden and named after it (.NAME.rat-RANDOM, see package tempname),
// with the permission bits of mode minus the umask, as any new file. A ratd killed during an
// upload leaves it behind.
func createTemporary(path string, mode fs.FileMode) (*os.File, error) {
	dir, name := filepath.Split(path)
	for {
		file, err := os.OpenFile(filepath.Join(dir, tempname.For(name)), os.O_WRONLY|os.O_CREATE|os.O_EXCL,
			mode.Perm())
		if !errors.Is(err, fs.ErrExist) {
			return file, err
		}
	}
}

// linkFile is os.Link, a variable for tests needing a file system without hard links.
var linkFile = os.Link

// renameFile is os.Rename, a variable for tests needing a rename that fails once made.
var renameFile = os.Rename

// placeFile puts tmp, a complete temporary file next to path, in its place, and tells whether it
// replaced a file. A file found there is replaced with overwrite only, and keeps its nine
// permission bits, tmp taking them first; its mode as looked at then, special bits included, is
// returned as found, for the caller to tell what was lost from that one look: the setuid, setgid
// and sticky bits are never put back, as with cp. On the new file, which belongs to the user
// writing it, a setuid bit would be for that user, not for the owner it was set for.
// checkReplaced refuses the others. Without a file there, tmp is linked under its name, which fails
// if a file appeared since it was checked, where a rename would replace it; that file is then
// looked at again. On a file system without hard links (FAT, some network ones), it is renamed: a
// file appearing in between is then replaced. A link or a rename failing is no proof: on NFS, one
// the server made fails all the same when its reply is lost, the request sent again then failing
// (link(2), BUGS: "Use stat(2) to find out if the link got created"); tmp found at path tells it
// placed. On success, tmp may remain as a second name of the file, for the caller to remove.
func (d *daemon) placeFile(tmp, path string, overwrite bool, session string) (replaced bool, found fs.FileMode,
	refused *result, err error) {
	tmpInfo, err := os.Lstat(tmp)
	if err != nil {
		return false, 0, nil, err
	}
	for range 2 {
		info, err := os.Lstat(path)
		switch {
		case err == nil && os.SameFile(info, tmpInfo):
			// linked, the link failing all the same
			return false, 0, nil, nil
		case err == nil:
			if r := d.checkReplaced(path, info, overwrite, session); r != nil {
				return false, 0, r, nil
			}
			if err = os.Chmod(tmp, info.Mode().Perm()); err != nil {
				return false, 0, nil, err
			}
			return true, info.Mode(), nil, renameInPlace(tmp, path, tmpInfo)
		case !errors.Is(err, fs.ErrNotExist):
			return false, 0, nil, err
		}
		err = linkFile(tmp, path)
		switch {
		case err == nil:
			return false, 0, nil, nil
		case errors.Is(err, fs.ErrExist):
			continue
		case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.EMLINK), errors.Is(err, errors.ErrUnsupported):
			// a file system without hard links: FAT refuses with EPERM, FUSE without link (sshfs)
			// with ENOSYS, others with EMLINK, ENOTSUP or EOPNOTSUPP, ENOSYS and the last two told
			// by ErrUnsupported
			return false, 0, nil, renameInPlace(tmp, path, tmpInfo)
		default:
			return false, 0, nil, err
		}
	}
	r := existsRefusal(path)
	return false, 0, &r, nil
}

// renameInPlace renames tmp, looked at as tmpInfo, over path, a rename failing with tmp found at
// path told done (see placeFile).
func renameInPlace(tmp, path string, tmpInfo fs.FileInfo) error {
	err := renameFile(tmp, path)
	if err != nil {
		if info, lookErr := os.Lstat(path); lookErr == nil && os.SameFile(info, tmpInfo) {
			return nil
		}
	}
	return err
}

// downloadOpened is called with the path of a download once its file is opened and checked: a
// hook for tests, which change the file there.
var downloadOpened = func(string) {}

// download sends the file at the path req names, as it was when opened: its size then is told
// (Rat-Size), and that many bytes sent, so that a file growing forever (a log) still ends. The
// body is chunked: once sent, the file is stamped again (see package stamp), and a file that
// changed while being read, or failed to be, or ended before its size, unchanged (a file the
// system makes as it is read), is told in the Rat-Error trailer, which makes the download fail. A
// file showing no size yet giving bytes is refused before. A symbolic link at the end of the path
// is refused, and so is what is not a regular file, both looked at before opening, as opening
// acts on what is not a regular file: it releases a command waiting to write into a FIFO, whose
// next write then fails once the refusal closes it, and a device may act on it (a tape rewinds).
// The file opened is checked again, as it may have been replaced meanwhile, opened without
// blocking (a FIFO without a writer would block forever). With Rat-Pipe, the download is a portal
// instead (see downloadPipe).
func (d *daemon) download(w http.ResponseWriter, req *http.Request) result {
	pipe, err := connect.ParsePipe(req.Header.Get(connect.HeaderPipe))
	if err != nil {
		return refuse(w, http.StatusBadRequest, result{err: err, text: err.Error() + "."})
	}
	if pipe {
		return d.downloadPipe(w, req)
	}
	path, refused := transferPath(req, false)
	if refused != nil {
		return refuse(w, http.StatusBadRequest, *refused)
	}
	attrs := []any{"path", path}
	// a failure to look at it is left to the open, which tells it
	if info, err := os.Lstat(path); err == nil {
		// a download of what it does not copy names, as an upload does, the name the directory
		// holds for the file met, where it is not the one asked for (see spellingText)
		told := func(r *result) result {
			if other := spellingOnDisk(path, info); other != "" {
				r.text += " " + spellingText(other)
			}
			return withAttrs(*r, attrs)
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			return refuse(w, http.StatusConflict, told(linkRefusal(path, download)))
		case !info.Mode().IsRegular():
			return refuse(w, http.StatusConflict, told(transferNotRegular(path, info, download)))
		}
	}
	// O_NOFOLLOW refuses a link as the last part of the path only (ELOOP), following those above
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		if info, lerr := os.Lstat(path); lerr == nil && info.Mode()&fs.ModeSymlink != 0 {
			return refuse(w, http.StatusConflict, withAttrs(*linkRefusal(path, download), attrs))
		}
	}
	if err != nil {
		return refuse(w, transferStatus(err), withAttrs(d.fileFailure(err, "Reading "+path, read, false), attrs))
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return refuse(w, transferStatus(err), withAttrs(d.fileFailure(err, "Reading "+path, read, false), attrs))
	}
	if !info.Mode().IsRegular() {
		return refuse(w, http.StatusConflict, withAttrs(*transferNotRegular(path, info, download), attrs))
	}
	downloadOpened(path)
	opened := stamp.Of(info)
	// A file showing no size may hold bytes yet: one the system makes as it is read (/proc,
	// cgroups), which a copy of its size would send empty, told complete. A read tells it apart
	// from a file truly empty before anything is sent; a file filling meanwhile changed.
	if info.Size() == 0 {
		n, err := file.Read(make([]byte, 1))
		switch {
		case n > 0:
			switch changed, lookFailed := d.lookedAgain(file, path, opened); {
			case lookFailed != nil:
				return refuse(w, transferStatus(lookFailed.err), withAttrs(*lookFailed, attrs))
			case changed:
				return refuse(w, http.StatusConflict, withAttrs(changedRefusal(path), attrs))
			}
			return refuse(w, http.StatusConflict, withAttrs(noTrueSizeRefusal(path), attrs))
		case err != nil && !errors.Is(err, io.EOF):
			return refuse(w, transferStatus(err), withAttrs(d.fileFailure(err, "Reading "+path, read, false), attrs))
		}
	}
	header := w.Header()
	header.Set("Content-Type", connect.OctetStream)
	header.Set(connect.HeaderMode, connect.FormatMode(info.Mode()))
	header.Set(connect.HeaderSize, strconv.FormatInt(info.Size(), 10))
	header.Set("Trailer", connect.HeaderError)
	w.WriteHeader(http.StatusOK)
	attrs = append(attrs, "status", http.StatusOK)
	if req.Method == http.MethodHead {
		return result{attrs: append(attrs, "bytes", 0)}
	}
	source := &readErrors{r: file}
	n, err := io.CopyN(w, source, info.Size())
	attrs = append(attrs, "bytes", n)
	var failure result
	switch {
	case source.err != nil:
		failure = d.fileFailure(source.err, "Reading "+path, read, false)
	case errors.Is(err, io.EOF):
		// shorter than when opened: truncated or replaced in place while being read, or, unchanged,
		// a file the system makes as it is read, its size telling nothing of its content (/sys)
		switch changed, lookFailed := d.lookedAgain(file, path, opened); {
		case lookFailed != nil:
			failure = *lookFailed
		case changed:
			failure = changedRefusal(path)
		default:
			failure = noTrueSizeRefusal(path)
		}
	case err != nil:
		// writing failed: the client left, or ratd stops (see links); nobody reads a trailer
		return result{outcome: failed, err: d.cutError(err), attrs: attrs}
	default:
		switch changed, lookFailed := d.lookedAgain(file, path, opened); {
		case lookFailed != nil:
			failure = *lookFailed
		case changed:
			failure = changedRefusal(path)
		}
	}
	if failure.text == "" {
		return result{attrs: attrs}
	}
	header.Set(connect.HeaderError, connect.EncodeError(failure.text))
	failure.outcome, failure.attrs = failed, attrs
	return failure
}

// statOnceRead looks at the file of a download once read: os.File.Stat, a variable for tests
// making the look fail.
var statOnceRead = (*os.File).Stat

// lookedAgain looks at file, opened at path with the stamp opened, once read, and tells whether it
// changed since. A look failing is told as a read failing (lookFailed), with the reason of the
// system, rather than as a change the file may not have.
func (d *daemon) lookedAgain(file *os.File, path string, opened stamp.Stamp) (changed bool, lookFailed *result) {
	now, err := statOnceRead(file)
	if err != nil {
		r := d.fileFailure(err, "Reading "+path, read, false)
		return false, &r
	}
	return !stamp.Of(now).Equal(opened), nil
}

// changedRefusal fails the download of path, changed while it was read.
func changedRefusal(path string) result {
	return result{outcome: failed, err: errChanged, text: fmt.Sprintf("%s changed while it was read: it may still "+
		"be written. Download it again once it is complete.", path)}
}

// noTrueSizeRefusal fails the download of path, a file whose size is not that of its content: one
// the system makes as it is read (/proc shows 0, /sys a page), which a download, sending the size
// a file had when opened, can not copy, and read_file reads to its end.
func noTrueSizeRefusal(path string) result {
	return result{outcome: failed, err: errNoTrueSize, text: fmt.Sprintf("%s tells a size that is not that of its "+
		"content: a file the system makes as it is read, as in /proc and /sys. Read it with %s if it is text, or "+
		"copy it in a terminal (cat %s > ~/copy) and download the copy.", path, tools.ReadFile, shellWord(path))}
}

// shellWord returns s quoted for bash, between single quotes: a path for a command to copy as is
// into a terminal, spaces and all.
func shellWord(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
