//go:build !unix

package main

import "context"

// noLocalPipes refuses local_pipe on the systems rat is released for outside Unix (Windows), whose
// named pipes live outside the file system and which package pipe does not serve (Q10): refused by
// request, before anything is made or asked.
const noLocalPipes = "local_pipe is not available on Windows: rat makes no local pipe there. Copy from or to a " +
	"file instead."

// runDownloadIntoPipe is never run outside Unix, local_pipe being refused there (see noLocalPipes):
// it tells that refusal all the same.
func (t *transfers) runDownloadIntoPipe(ctx context.Context, j *job) (string, bool, bool) {
	return noLocalPipes, true, false
}

// runUploadFromPipe is never run outside Unix, as runDownloadIntoPipe.
func (t *transfers) runUploadFromPipe(ctx context.Context, j *job) (string, bool, bool) {
	return noLocalPipes, true, false
}

// runUploadPipeToPipe is never run outside Unix, as runDownloadIntoPipe.
func (t *transfers) runUploadPipeToPipe(ctx context.Context, j *job) (string, bool, bool) {
	return noLocalPipes, true, false
}
