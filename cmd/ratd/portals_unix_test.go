//go:build unix

package main

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/hekmon/rat/internal/pipe"
)

// goesThroughADeniedDirectory tells whether this run walks a directory whose mode denies everyone:
// the capability CAP_DAC_OVERRIDE on Linux, where the effective user says nothing (a container runs
// as uid 0 and holds it, and a run may drop it), the effective user elsewhere, no such capability
// existing there. A chmod denies nothing where it answers true, which is what a test of a pipe ratd
// could not hold has to tell apart.
func goesThroughADeniedDirectory(t *testing.T) bool {
	t.Helper()
	if runtime.GOOS != "linux" {
		return os.Geteuid() == 0
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(status), "\n") {
		set, found := strings.CutPrefix(line, "CapEff:")
		if !found {
			continue
		}
		caps, err := strconv.ParseUint(strings.TrimSpace(set), 16, 64)
		if err != nil {
			t.Fatalf("the effective capabilities of this run (%q): %v", line, err)
		}
		// CAP_DAC_OVERRIDE is bit 1, the one bit Docker's default set has over a set with it
		// dropped (00000000a80425fb against 00000000a80425f9)
		return caps&(1<<1) != 0
	}
	t.Fatalf("no CapEff in /proc/self/status: %q", status)
	return false
}

// TestPortalPipeLeftIsTold guards the one pipe a running ratd leaves on disk: the directory of the
// pipe loses every bit at the instant between the mkfifo and the hold, so ratd can neither hold the
// pipe it made, nor look at it to name it, nor remove it by its name — and what it could not remove
// is told, in the refusal the agent reads, with the path and the reason, and once in the journal,
// with what each step failed with. No portal is held at that path. Where the run goes through that
// directory all the same the chmod denies nothing: the hold succeeds, the opening succeeds, and
// there is nothing left to tell, which is asserted instead.
func TestPortalPipeLeftIsTold(t *testing.T) {
	pt := startPortals(t)
	held := filepath.Join(pt.home, "held")
	if err := os.Mkdir(held, 0o700); err != nil {
		t.Fatal(err)
	}
	allow := func() {
		if err := os.Chmod(held, 0o700); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(allow)
	path := filepath.Join(held, "out.pipe")
	pipe.Making = func(string) {
		if err := os.Chmod(held, 0); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { pipe.Making = func(string) {} })
	resp, cancel := pt.open(t, pt.alice, path)
	// the mode back before anything else: a look of the path needs it, the cleanup of the directory
	// needs it, and a second opening at that path would answer EACCES rather than "exists" without it
	allow()
	if goesThroughADeniedDirectory(t) {
		if resp.StatusCode != http.StatusOK || pt.portalAt(path) == nil {
			t.Fatalf("expected the portal open, every mode being open to this run, got %s", resp.Status)
		}
		cancel()
		return
	}
	body, err := readBody(t, resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	left := "Removing the pipe made at " + path + " failed: permission denied. Nothing removes it later: whatever " +
		"is at that path is removed by hand."
	if resp.StatusCode == http.StatusOK || !strings.Contains(string(body), left) {
		t.Errorf("expected the opening refused telling %q, got %s: %q", left, resp.Status, body)
	}
	warnings := 0
	for line := range strings.SplitSeq(pt.r.logs.String(), "\n") {
		if !strings.Contains(line, "failed to delete the pipe of a portal") {
			continue
		}
		warnings++
		if !strings.Contains(line, "path="+path) || !strings.Contains(line, "hold=") ||
			!strings.Contains(line, "look=") || !strings.Contains(line, "error=") {
			t.Errorf("expected the path, the hold, the look and the removal in the warning, got %q", line)
		}
	}
	if warnings != 1 {
		t.Errorf("expected one warning for the opening, got %d:\n%s", warnings, pt.r.logs)
	}
	if held := pt.portalAt(path); held != nil {
		t.Errorf("expected no portal held at %s", path)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode().Type() != fs.ModeNamedPipe {
		t.Errorf("expected the pipe still at %s, nothing of ratd having removed it, got %v, %v", path, info, err)
	}
	if err := os.Remove(path); err != nil {
		t.Error(err)
	}
}
