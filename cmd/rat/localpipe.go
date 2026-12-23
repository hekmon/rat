package main

import (
	"fmt"
	"time"
)

// A portal with a local pipe: download_file with local_pipe copies a remote file into a named pipe
// rat makes at local_path, for a command of the agent to read, or, with remote_pipe too, what a
// command of the agent writes into a pipe ratd makes; upload_file with local_pipe copies what a
// command of the agent writes into such a pipe to a remote file, or, with remote_pipe too, into a
// pipe ratd makes, for a command of the agent to read there. Both pipes together make a pipe into a
// pipe, one each way (see What a portal promises in cmd/ratd/README.md, whose promises, P, and
// limits, Q, the comments name, and runDownloadIntoPipe, runUploadFromPipe and runUploadPipeToPipe
// in localpipe_unix.go for how they run). This file holds what every system rat is built for needs
// of them, the texts the job machinery tells; the pipe itself is Unix only (package pipe), Windows
// refusing local_pipe (see localpipe_other.go).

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
	"cancel: cancel closes the portal, deleting the pipe and telling in its answer what it could not delete, a " +
	"command still reading it seeing the end of its input on a stream that is not whole."

// downloadPipeToPipeDescription tells, after downloadLocalPipeDescription, what download_file does
// with both local_pipe and remote_pipe: two commands to start, each where its pipe is; cancel
// closing both; to stop midway, the command reading goes first, a close ending its input (Q2).
const downloadPipeToPipeDescription = " With local_pipe and remote_pipe together, both ends are portals: rat creates " +
	"a named pipe at remote_path on the machine of the terminals, and another at local_path on your machine " +
	"(nothing may exist at either, their directories must), and what a command writes into the first is what a " +
	"command reads from the second. Start the command reading local_path in the background of your shell, and the " +
	"command writing into remote_path in a terminal. Done means all that was written was delivered into the local " +
	"pipe and its end closed. cancel closes both, deleting both pipes and telling in its answer what it could not " +
	"delete: to stop midway, stop the command reading first, then cancel."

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
	"no size: progress tells bytes only. cancel closes the portal before that, deleting the pipe and telling in its " +
	"answer what it could not delete, the command writing into it getting a broken pipe, and leaves the remote " +
	"file as a cancel leaves it."

// uploadPipeToPipeDescription tells, after uploadLocalPipeDescription, what upload_file does with
// both local_pipe and remote_pipe: two commands to start, each where its pipe is; cancel closing
// both; to stop midway, the command reading goes first, a close ending its input (Q2).
const uploadPipeToPipeDescription = " With local_pipe and remote_pipe together, both ends are portals: rat creates a " +
	"named pipe at local_path on your machine, and another at remote_path on the machine of the terminals (nothing " +
	"may exist at either, their directories must), and what a command writes into the first is what a command " +
	"reads from the second. Start the command reading remote_path in a terminal, and the command writing into " +
	"local_path in the background of your shell. Done means all that was written was delivered into the remote " +
	"pipe and its end closed. cancel closes both, deleting both pipes and telling in its answer what it could not " +
	"delete: to stop midway, stop the command reading first, then cancel."

// localPipeReadyText tells the portal of j, with a local pipe, open: the pipe made at its full
// path (Q14), nothing flowed, the command at it, reading for a download, writing for an upload, the
// agent's to start, in the background of its shell; with a remote pipe too, the command at each
// pipe, the remote one in a terminal.
func (t *transfers) localPipeReadyText(j *job) string {
	if j.request.upload() && j.request.remotePipe {
		// two pipes, two commands: each named where it runs, the local pipe by its full path
		return fmt.Sprintf("The portal is open: %[1]s is a pipe on your machine, and %[2]s a pipe on the machine of "+
			"the terminals; what a command writes into %[1]s is what a command reads from %[2]s, and nothing has "+
			"flowed yet. Start the command reading %[2]s in a terminal (for example: tar -x < %[2]s), and the command "+
			"writing into %[1]s in the background of your shell, which otherwise waits on it (for example: tar -c dir > "+
			"%[1]s &), then call %[3]s again with the same paths to follow it, or with cancel to close it.",
			t.fullPath(j.request.local), j.request.remote, j.request.tool)
	}
	if j.request.remotePipe {
		// the same, the other way
		return fmt.Sprintf("The portal is open: %[1]s is a pipe on the machine of the terminals, and %[2]s a pipe on "+
			"your machine; what a command writes into %[1]s is what a command reads from %[2]s, and nothing has flowed "+
			"yet. Start the command reading %[2]s in the background of your shell, which otherwise waits on it (for "+
			"example: tar -x < %[2]s &), and the command writing into %[1]s in a terminal (for example: tar -c dir > "+
			"%[1]s), then call %[3]s again with the same paths to follow it, or with cancel to close it.",
			j.request.remote, t.fullPath(j.request.local), j.request.tool)
	}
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
// does not tell whether a command is at the pipe (see How a portal waits). From a remote pipe, the
// bytes have no total (Q8), and a stall may be either command's.
func localPipeProgressText(j *job, before int64) string {
	j.syncMoved()
	moved, size := j.moved.Load(), j.size.Load()
	follow := fmt.Sprintf("Call %s again with the same paths to keep following it, or with cancel to close it.",
		j.request.tool)
	if j.request.remotePipe {
		return pipeFromPipeProgressText(j, before, follow)
	}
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

// pipeToPipeProgressText tells the progress of the portal of j, from a local pipe into a remote
// one, still under way after a wait, before being the bytes it had moved as the wait began, follow
// telling how to go on: the bytes read from the local pipe and handed to the upload, with no total
// (Q8), rat knowing neither what the command reading took of them, nor whether one reads; that
// nothing came through yet, which does not tell whether a command writes (see How a portal waits);
// and, once the command writing closed its end, that all of it was sent, the portal waiting for the
// command reading to take it.
func pipeToPipeProgressText(j *job, before int64, follow string) string {
	moved, local, remote := j.moved.Load(), j.request.local, j.request.remote
	switch {
	case !isReady(j):
		return fmt.Sprintf("Still opening the portal from %s to %s. %s", local, remote, follow)
	case j.streamSent.Load():
		return fmt.Sprintf("All that was written into %s (%s) was sent into the portal at %s: the command writing "+
			"closed its end, and the portal ends once the command reading %s took it. %s", local, sizeText(moved), remote,
			remote, follow)
	case moved == 0:
		return fmt.Sprintf("The portal from %s to %s is open, and nothing came through yet. %s", local, remote, follow)
	case moved == before:
		return fmt.Sprintf("The portal from %s to %s is open: %s sent so far, and nothing moved in the last %d seconds, "+
			"which a command writing into %s slowly or none writing, or a command reading %s slowly or none reading it, "+
			"would show. %s", local, remote, sizeText(moved), int(transferWait.Round(time.Second).Seconds()), local,
			remote, follow)
	}
	return fmt.Sprintf("Still sending what is written into %s into %s: %s sent so far, %s/s. The copy goes on while you "+
		"do something else: call %s again with the same paths for the rest, or with cancel to close it.", local, remote,
		sizeText(moved), sizeText(int64(j.rate(time.Now()))), j.request.tool)
}

// pipeFromPipeProgressText tells the progress of the portal of j, from a remote pipe into a local
// one, still under way after a wait, before being the bytes written into the local pipe as the wait
// began, follow telling how to go on: those bytes, with no total (Q8), what the command reading saw
// or will see before the end of its input (P11); and while none was, that nothing came through yet,
// which tells neither whether a command writes nor whether one reads (see How a portal waits).
func pipeFromPipeProgressText(j *job, before int64, follow string) string {
	moved, local, remote := j.moved.Load(), j.request.local, j.request.remote
	switch {
	case !isReady(j):
		return fmt.Sprintf("Still opening the portal from %s to %s. %s", remote, local, follow)
	case moved == 0:
		return fmt.Sprintf("The portal from %s to %s is open, and nothing came through yet. %s", remote, local, follow)
	case moved == before:
		return fmt.Sprintf("The portal from %s to %s is open: %s written into %s so far, and nothing moved in the last %d "+
			"seconds, which a command reading %s slowly or none reading it, or a command writing into %s slowly or none "+
			"writing, would show. %s", remote, local, sizeText(moved), local,
			int(transferWait.Round(time.Second).Seconds()), local, remote, follow)
	}
	return fmt.Sprintf("Still copying what is written into %s into the pipe %s: %s written, %s/s. The copy goes on while "+
		"you do something else: call %s again with the same paths for the rest, or with cancel to close it.", remote,
		local, sizeText(moved), sizeText(int64(j.rate(time.Now()))), j.request.tool)
}
