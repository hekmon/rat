//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// What a download's claim can be asked of the descriptor that holds it, which is not the same
// question on every system: Linux reads the link itself through the descriptor.

// TestDownloadClaimRefusesAFileThatTookItsName guards that a download holds the placeholder it
// created and nothing else. Something unlinks that placeholder and puts its own file at the name
// inside the one open that was to hold it — a command of the agent's own in a terminal, a cleanup
// script, a human tidying the transfers directory — and the download is refused, the file found at
// the name left exactly as it was: neither renamed over by the copy nor deleted when the refusal
// lets the claim go.
//
// What tells the two apart is the link read through the descriptor: a placeholder names itself, and
// a file that took the name does not, where a look of the path answers about what is at the name,
// which here is the very file the descriptor holds. Without that reading the stranger passes for
// this download's own placeholder: the copy is renamed over it and the agent told "created" of a
// name a file was at, and every other ending of the download deletes it while telling the agent its
// destination is as it was.
func TestDownloadClaimRefusesAFileThatTookItsName(t *testing.T) {
	// set before rat starts, and restored once it stopped (cleanups run in reverse order)
	symlink := symlinkLocal
	t.Cleanup(func() { symlinkLocal = symlink })
	stranger := []byte("a file of someone else's")
	symlinkLocal = func(oldname, newname string) error {
		if err := os.Symlink(oldname, newname); err != nil {
			return err
		}
		// the placeholder gone and the name taken, inside the call that creates it: what follows
		// the create in takeClaim is the open, so this is the window the open itself leaves
		if err := os.Remove(newname); err != nil {
			return err
		}
		return os.WriteFile(newname, stranger, 0o644)
	}
	tt := startTransfers(t)
	remote := filepath.Join(tt.remote, "app.bin")
	randomFile(t, remote, 1<<10, 0o644)
	tt.expect(t, downloadTool, map[string]any{"remote_path": remote, "local_path": "x.bin"}, true,
		"x.bin was taken by something else as rat claimed it: nothing was opened.")
	expectContent(t, filepath.Join(tt.local, "x.bin"), stranger, 0o644&^umask())
	expectNoTemporary(t, tt.local)
}
