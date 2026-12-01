package main

import (
	"fmt"
	"time"
)

// A portal with a local pipe: download_file with local_pipe copies a remote file into a named pipe
// rat makes at local_path, for a command of the agent to read; upload_file with local_pipe copies
// what a command of the agent writes into such a pipe to a remote file (see
// pipes-contract.draft.md, and runDownloadIntoPipe and runUploadFromPipe in localpipe_unix.go for
// how they run). This file holds what every system rat is built for needs of them, the texts the
// job machinery tells; the pipe itself is Unix only (package pipe), Windows refusing local_pipe
// (see localpipe_other.go).

// downloadLocalPipeDescription tells, after downloadPortalDescription, what download_file does
// with local_pipe: the command reading runs in the background of the shell, which otherwise waits
// on it, and to stop midway it goes first, a close ending its input (Q2).
const downloadLocalPipeDescription = " With local_pipe, the destination is a portal rather than a file: rat creates a named " +
	"pipe at local_path on your machine (nothing may exist there, its directory must; overwrite means nothing " +
	"then) and answers as soon as it is ready, before anything flowed, with the full path of the pipe. Then start " +
	"the command reading it in the background of your shell, which otherwise waits on it (for example: tar -x < " +
	"PIPE &, PIPE being that path), and call download_file again with the same paths to follow the copy. Done " +
	"means the remote file was delivered whole into the pipe and its end closed, the command seeing the end of " +
	"its input: its exit status tells what it made of it. To stop midway, stop the command reading first, then " +
	"cancel: cancel closes the portal, deleting the pipe, a command still reading it seeing the end of its input " +
	"on a stream that is not whole."

// uploadLocalPipeDescription tells, after uploadPortalDescription, what upload_file does with
// local_pipe: the command writing runs in the background of the shell, which otherwise waits on
// it; the remote file keeps the options of a file (P7), a new one taking the bits of the pipe;
// there is no size (Q8); the exit status of the command tells whether what it wrote was all (Q3).
const uploadLocalPipeDescription = " With local_pipe, the source is a portal rather than a file: rat creates a named " +
	"pipe at local_path on your machine (nothing may exist there, its directory must) and answers as soon as it is " +
	"ready, before anything flowed, with the full path of the pipe. Then start the command writing into it in the " +
	"background of your shell, which otherwise waits on it (for example: tar -c dir > PIPE &, PIPE being that " +
	"path), and call upload_file again with the same paths to follow the copy. The remote file is written once " +
	"that command closes the pipe, its exit status telling whether what it wrote was all: overwrite and in_place " +
	"apply to it as to any upload, and a new one gets the permissions of the pipe, 0600 minus the umask. There is " +
	"no size: progress tells bytes only. cancel closes the portal before that, deleting the pipe, the command " +
	"writing into it getting a broken pipe, and leaves the remote file as a cancel leaves it."

// localPipeReadyText tells the portal of j, with a local pipe, open: the pipe made at its full
// path (Q14), nothing flowed, the command at it, reading for a download, writing for an upload, the
// agent's to start, in the background of its shell.
func (t *transfers) localPipeReadyText(j *job) string {
	if j.request.upload() {
		return fmt.Sprintf("The portal is open: %[1]s is a pipe on your machine, and what a command writes into it is "+
			"copied to %[2]s, on the machine of the terminals; nothing has flowed yet. Start that command in the "+
			"background of your shell, which otherwise waits on it (for example: tar -c dir > %[1]s &), then call "+
			"%[3]s again with the same paths to follow it, or with cancel to close it.", t.fullPath(j.request.local),
			j.request.remote, j.request.tool)
	}
	return fmt.Sprintf("The portal is open: %[1]s is a pipe on your machine, and what a command reads from it is "+
		"%[2]s, from the machine of the terminals; nothing has flowed yet. Start that command in the background of "+
		"your shell, which otherwise waits on it (for example: tar -x < %[1]s &), then call %[3]s again with the "+
		"same paths to follow it, or with cancel to close it.", t.fullPath(j.request.local), j.request.remote,
		j.request.tool)
}

// localPipeProgressText tells the progress of the portal of j, a download into a local pipe, still
// under way after a wait, before being the bytes written into the pipe as the wait began: the bytes
// written of the size of the file, what the command reading saw or will see before the end of its
// input (P11), not what came from ratd; and while none was, that nothing came through yet, which
// does not tell whether a command is at the pipe (see How a portal waits).
func localPipeProgressText(j *job, before int64) string {
	j.syncMoved()
	moved, size := j.moved.Load(), j.size.Load()
	follow := fmt.Sprintf("Call %s again with the same paths to keep following it, or with cancel to close it.",
		j.request.tool)
	switch {
	case !isReady(j):
		return fmt.Sprintf("Still opening the portal from %s to %s. %s", j.request.remote, j.request.local, follow)
	case moved == 0:
		return fmt.Sprintf("The portal from %s to %s is open, and nothing came through yet. %s", j.request.remote,
			j.request.local, follow)
	case moved == before:
		return fmt.Sprintf("Still copying %s into the pipe %s: %s of %s written, and nothing moved in the last %d "+
			"seconds, which a command reading the pipe slowly, or stopped, would show. %s", j.request.remote,
			j.request.local, sizeText(moved), sizeText(size), int(transferWait.Round(time.Second).Seconds()), follow)
	}
	return fmt.Sprintf("Still copying %s into the pipe %s: %s of %s written, %s/s. The copy goes on while you do "+
		"something else: call %s again with the same paths for the rest, or with cancel to close it.",
		j.request.remote, j.request.local, sizeText(moved), sizeText(size), sizeText(int64(j.rate(time.Now()))),
		j.request.tool)
}
