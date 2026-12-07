//go:build unix

package main

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hekmon/rat/cmd/ratd/tools"
	"github.com/hekmon/rat/mtls"
)

// TestRealRatdServedByTheBridge guards the requests the bridge sends against ratd itself, rather
// than a fake answering what a test wrote: a tool call of its own protocol version, with no
// handshake before it, is served, and server/discover gives the instructions ratd wrote. What the
// bridge sends is written by rat alone, so nothing else tells that a ratd serves it.
func TestRealRatdServedByTheBridge(t *testing.T) {
	home := t.TempDir()
	bundle := filepath.Join(t.TempDir(), "bundle")
	if _, err := mtls.Generate(bundle, "test-rat-bridge", []string{"alice"}); err != nil {
		t.Fatal(err)
	}
	addr, _ := startRealRatd(t, buildRatd(t), bundle, home)
	file := serversFile(t, aServer{name: "real", address: addr, bundle: mtls.ClientDir(bundle, "alice")})
	p := startBridge(t, file, slog.LevelInfo)

	// the instructions ratd wrote, indented under a first line telling it answers: the version it
	// tells is the one stamped in the binary built for the test, where the test binary tells its own
	text, isError := textOf(t, p.exchange(t, aCall(1, tools.ListServers, `{}`)))
	if isError || !strings.HasPrefix(text, "real: answers.") ||
		!strings.Contains(text, "\n  rat gives you persistent terminals on ") {
		t.Errorf("expected the instructions of ratd indented, got %q (error %v)\n%s", text, isError, p.logs)
	}
	if !strings.HasSuffix(text, " you find a fresh main.\n") {
		t.Errorf("expected the instructions of ratd whole, got %q", text)
	}

	// a call of each kind: one taking no argument of ratd's, one taking arguments, one writing
	if text, isError := textOf(t, p.exchange(t, aCall(2, tools.ListWindows, `{"server":"real"}`))); isError ||
		!strings.Contains(text, "main: bash in ") {
		t.Errorf("expected the window of ratd listed, got %q (error %v)\n%s", text, isError, p.logs)
	}
	path := filepath.Join(home, "written.txt")
	if text, isError := textOf(t, p.exchange(t, aCall(3, tools.WriteFile,
		fmt.Sprintf(`{"path":%q,"content":"a line\n","server":"real"}`, path)))); isError ||
		!strings.Contains(text, path) {
		t.Errorf("expected the file written by ratd, got %q (error %v)\n%s", text, isError, p.logs)
	}
	if text, isError := textOf(t, p.exchange(t, aCall(4, tools.ReadFile,
		fmt.Sprintf(`{"path":%q,"server":"real"}`, path)))); isError || !strings.Contains(text, "a line") {
		t.Errorf("expected the file read by ratd, got %q (error %v)\n%s", text, isError, p.logs)
	}

	// a tool ratd knows nothing of: its refusal reaches the agent in rat's own sentence
	if text, isError := textOf(t, p.exchange(t, aCall(5, tools.ListWindows, `{"server":"nowhere"}`))); !isError ||
		text != fmt.Sprintf(unknownServerText, `"nowhere"`, "real") {
		t.Errorf("expected the name refused by rat, got %q (error %v)", text, isError)
	}
}
