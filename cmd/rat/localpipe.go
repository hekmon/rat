package main

import (
	"fmt"
	"time"
)

// A portal with a local pipe: download_file with local_pipe copies a remote file into a named pipe
// rat makes at local_path, for a command of the agent to read (see pipes-contract.draft.md, and
// runDownloadIntoPipe in localpipe_unix.go for how it runs). This file holds what every system
// rat is built for needs of it, the texts the job machinery tells; the pipe itself is Unix only
// (package pipe), Windows refusing local_pipe (see localpipe_other.go).

// localPipeDescription tells, after downloadPortalDescription, what download_file does with
// local_pipe: the command reading runs in the background of the shell, which otherwise waits on
// it, and to stop midway it goes first, a close ending its input (Q2).
const localPipeDescription = " With local_pipe, the destination is a portal rather than a file: rat creates a named " +
	"pipe at local_path on your machine (nothing may exist there, its directory must; overwrite means nothing " +
	"then) and answers as soon as it is ready, before anything flowed, with the full path of the pipe. Then start " +
	"the command reading it in the background of your shell, which otherwise waits on it (for example: tar -x < " +
	"PIPE &, PIPE being that path), and call download_file again with the same paths to follow the copy. Done " +
	"means the remote file was delivered whole into the pipe and its end closed, the command seeing the end of " +
	"its input: its exit status tells what it made of it. To stop midway, stop the command reading first, then " +
	"cancel: cancel closes the portal, deleting the pipe, a command still reading it seeing the end of its input " +
	"on a stream that is not whole."

// localPipeReadyText tells the portal of j, a download into a local pipe, open: the pipe made at
// its full path (Q14), nothing flowed, the command reading it the agent's to start, in the
// background of its shell.
func (t *transfers) localPipeReadyText(j *job) string {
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
