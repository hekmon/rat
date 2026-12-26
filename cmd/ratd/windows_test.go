package main

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hekmon/rat/mtls"
	"github.com/hekmon/rat/tmux"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// toolsSession is the tmux session of the client the tool tests act for.
const toolsSession = "alice"

// toolsRemote is the address of the client the tool tests act for, connected in memory (TEST-NET-1,
// RFC 5737).
const toolsRemote = "192.0.2.1:50000"

// connectTools starts a tmux server for tenant, with a fresh home, and returns an MCP client
// connected in memory to the tools of session alice (tools need nothing from HTTP), the controller
// and the logs of ratd. All is stopped when the test ends.
func connectTools(t *testing.T, tenant string) (*mcp.ClientSession, *tmux.Controller, *logBuffer, string) {
	t.Helper()
	return connectToolsWith(t, tenant, terminalsHold)
}

// connectToolsWith is connectTools, for ratd having found terminals in its terminals.
func connectToolsWith(t *testing.T, tenant string, terminals tmux.TerminalsCheck) (*mcp.ClientSession, *tmux.Controller,
	*logBuffer, string) {
	t.Helper()
	requireTmux(t)
	controller, err := tmux.New(tenant)
	if err != nil {
		t.Fatal(err)
	}
	// the stop registered before the home is taken, and the home before the server reads it
	t.Cleanup(func() { _ = controller.StopServer(context.Background()) })
	home := testHome(t)
	if err = controller.StartServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	session, logs := connectDaemon(t, controller, terminals)
	return session, controller, logs, home
}

// testHome sets HOME to a fresh directory until the test ends, and returns it, symbolic links
// resolved (the temporary directory of macOS is behind one).
//
// A test from which a tmux server starts sets HOME to a directory of its own, by this call or with
// a t.Setenv of its own, and when it is set decides two things.
//
// Before the start: the server reads HOME once, there, and carries it into every terminal it
// opens, whose bash reads the startup files it finds under that home and writes the commands it
// read back into it as it exits. A test left at the home of whoever runs it is not the same test
// on two machines, and it rewrites that machine's own history file.
//
// After the stop of that server is registered: cleanups run in reverse order of registration, so
// the directory is then removed before the stop, and the writes the terminals make as they are
// hung up land nowhere — as long as this call makes the first temporary directory of the test,
// testing making one directory per test and registering its removal at that first call, every
// later call being a subdirectory of it. Called the other way round, or after a temporary
// directory the test made before the stop was registered, it is removed at the stop instead,
// racing those writes, which nothing orders against it: no level of rat waits for a terminal's
// shell, and a write landing between the last read of the directory and the removal of the
// directory itself makes testing report a cleanup it could not finish. A test whose tmux server
// is started for it, by run or by ratd as a process, has only the first of the two and takes that
// race.
func testHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

// terminalsHold is the check of terminals where everything holds: the tests run bash with no
// startup file of theirs.
var terminalsHold = tmux.TerminalsCheck{BracketedPaste: true, Prompts: true, Statuses: true, Pipelines: true}

// connectDaemon returns an MCP client connected in memory to the tools of session alice, for
// ratd with the terminals of controller, having found terminals in them, and the logs of ratd. All
// is stopped when the test ends.
func connectDaemon(t *testing.T, controller *tmux.Controller, terminals tmux.TerminalsCheck) (*mcp.ClientSession, *logBuffer) {
	t.Helper()
	logs := &logBuffer{}
	d, err := newDaemon(slog.New(slog.NewTextHandler(logs, nil)), &mtls.Side{Tenant: "t"}, controller, terminals, defaultReadBudget)
	if err != nil {
		t.Fatal(err)
	}
	return connectTo(t, d), logs
}

// connectTo returns an MCP client connected in memory to the tools of session alice of d. All is
// stopped when the test ends.
func connectTo(t *testing.T, d *daemon) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := d.newServer(toolsSession, toolsRemote).Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serverSession.Close() })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// callTool calls tool with args, and returns the text of its result and whether it is an error.
func callTool(t *testing.T, session *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	var text strings.Builder
	for _, content := range result.Content {
		if c, ok := content.(*mcp.TextContent); ok {
			text.WriteString(c.Text)
		}
	}
	return text.String(), result.IsError
}

// expectTool calls tool with args, and fails the test if its result is not expected, or does not
// contain each of parts.
func expectTool(t *testing.T, session *mcp.ClientSession, tool string, args map[string]any, isError bool, parts ...string) string {
	t.Helper()
	text, gotError := callTool(t, session, tool, args)
	if gotError != isError {
		t.Errorf("%s %v: expected IsError %v, got %v: %s", tool, args, isError, gotError, text)
	}
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%s %v: expected %q in:\n%s", tool, args, part, text)
		}
	}
	return text
}

// TestListWindows guards the description of the windows: a missing session created with a header
// saying so, then each window with its command, absolute directory, activity, how its last command
// exited once bash is back at its prompt, and history or full-screen program.
func TestListWindows(t *testing.T) {
	session, controller, _, home := connectTools(t, "test-ratd-list")
	ctx := context.Background()
	expectTool(t, session, "list_windows", nil, false,
		"[your terminals did not exist: main was just created", "\nmain: bash in "+home+", active ")
	if text := expectTool(t, session, "list_windows", nil, false); strings.HasPrefix(text, "[") {
		t.Errorf("expected no header once the session exists, got:\n%s", text)
	}
	if err := controller.SendText(ctx, toolsSession, tmux.FirstWindow, "seq 1 100", true); err != nil {
		t.Fatal(err)
	}
	expectTool(t, session, "create_window", map[string]any{"name": "fs"}, false)
	if err := controller.SendText(ctx, toolsSession, "fs", `printf '\033[?1049h'; sleep 30`, true); err != nil {
		t.Fatal(err)
	}
	eventually(t, "history and full-screen program listed", func() bool {
		text, _ := callTool(t, session, "list_windows", nil)
		return strings.Contains(text, ", last command exited with status 0 (") && strings.Contains(text, " rows of history") &&
			strings.Contains(text, "fs: sleep in "+home) && strings.Contains(text, ", full-screen program")
	})
	if err := controller.SendText(ctx, toolsSession, tmux.FirstWindow, "false", true); err != nil {
		t.Fatal(err)
	}
	eventually(t, "exit status listed", func() bool {
		text, _ := callTool(t, session, "list_windows", nil)
		return strings.Contains(text, "main: bash in "+home+", active ") &&
			strings.Contains(text, ", last command exited with status 1 (") && !strings.Contains(text, "status 0")
	})
	if text, _ := callTool(t, session, "list_windows", nil); strings.Contains(text, "fs: sleep in "+home+", active ") &&
		strings.Contains(text[strings.Index(text, "fs: "):], "exited") {
		t.Errorf("expected no exit status for a command running:\n%s", text)
	}
}

// TestListWindowsStatusesUntold guards that the exit status of commands is not told when the
// terminals do not record it right (a command of bash startup files changing it): neither in the
// description of the windows, nor in the description of the tool.
func TestListWindowsStatusesUntold(t *testing.T) {
	session, controller, _, _ := connectToolsWith(t, "test-ratd-nostatus", tmux.TerminalsCheck{BracketedPaste: true, Prompts: true})
	expectTool(t, session, "list_windows", nil, false)
	if err := controller.SendText(context.Background(), toolsSession, tmux.FirstWindow, "false", true); err != nil {
		t.Fatal(err)
	}
	eventually(t, "prompt recorded", func() bool {
		w, err := controller.Window(context.Background(), toolsSession, tmux.FirstWindow)
		return err == nil && w.Prompt.Status == 1
	})
	if text := expectTool(t, session, "list_windows", nil, false); strings.Contains(text, "exited") {
		t.Errorf("expected no exit status, got:\n%s", text)
	}
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == "list_windows" && strings.Contains(tool.Description, "exit") {
			t.Errorf("expected no exit status in the description, got %q", tool.Description)
		}
	}
}

// TestListWindowsNewLine guards that a window inside a directory named with a new line takes nothing
// from the others: every tool describing windows still works, each window stays on its line, and
// the directory is told quoted, exact.
func TestListWindowsNewLine(t *testing.T) {
	session, _, _, home := connectTools(t, "test-ratd-newline")
	expectTool(t, session, "create_window", map[string]any{"name": "odd"}, false)
	expectTool(t, session, "send_text", map[string]any{"window": "odd", "text": `d=$'new\nline'; mkdir "$d"; cd "$d"`, "enter": true}, false)
	quoted := strconv.Quote(filepath.Join(home, "new\nline"))
	eventually(t, "directory listed", func() bool {
		text, isError := callTool(t, session, "list_windows", nil)
		return !isError && strings.Contains(text, "odd: bash in "+quoted+", active ")
	})
	if text := expectTool(t, session, "list_windows", nil, false); strings.Count(text, "\n") != 1 {
		t.Errorf("expected main and odd on a line each, got:\n%s", text)
	}
	expectTool(t, session, "wait_window", map[string]any{"window": "main", "max_seconds": 5}, false, "main: ")
	expectTool(t, session, "create_window", map[string]any{"name": "odd"}, false,
		"Window odd already exists, not created: it runs bash in "+quoted+".")
	expectTool(t, session, "create_window", map[string]any{"name": "other"}, false, "Window other created")
}

// TestCreateWindow guards creating windows: main in a missing session is created by creating the
// session, an existing window is not recreated but described, and an invalid name, digits only
// included, is refused with the naming rule. Its description tells a new window is ready for input,
// and invites to close the windows an agent is done with, as the instructions do: clients may not
// pass the instructions on.
func TestCreateWindow(t *testing.T) {
	session, _, _, home := connectTools(t, "test-ratd-create")
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == "create_window" && (!strings.Contains(tool.Description, "Returns once bash shows its prompt") ||
			!strings.Contains(tool.Description, "close the windows you are done with (close_window)")) {
			t.Errorf("expected create_window to tell it waits for the prompt, and to point to closing windows, got %q",
				tool.Description)
		}
	}
	expectTool(t, session, "create_window", map[string]any{"name": "main"}, false,
		"Window main created: bash is ready in "+home+".")
	if text := expectTool(t, session, "list_windows", nil, false); strings.Count(text, "\n") != 0 {
		t.Errorf("expected main alone, got:\n%s", text)
	}
	expectTool(t, session, "create_window", map[string]any{"name": "build"}, false, "Window build created")
	expectTool(t, session, "create_window", map[string]any{"name": "build"}, false,
		"Window build already exists, not created: it runs bash in "+home+".")
	expectTool(t, session, "create_window", map[string]any{"name": "a b"}, true, `Invalid window name "a b": `+nameRule)
	// tmux would read it as the index of another window
	expectTool(t, session, "create_window", map[string]any{"name": "1"}, true, `Invalid window name "1": `+nameRule)
}

// setFirstPromptWait bounds how long create_window waits for a first prompt until the test ends.
func setFirstPromptWait(t *testing.T, wait time.Duration) {
	t.Helper()
	previous := firstPromptWait
	firstPromptWait = wait
	t.Cleanup(func() { firstPromptWait = previous })
}

// TestCreateWindowReady guards that a window takes input as soon as create_window returns: a text of
// several lines sent right after it, without Enter, waits on the command line. Sent while bash
// starts, it would be read as typed, each new line running the line before it.
func TestCreateWindowReady(t *testing.T) {
	session, controller, _, home := connectTools(t, "test-ratd-ready")
	expectTool(t, session, "list_windows", nil, false)
	expectTool(t, session, "create_window", map[string]any{"name": "build"}, false,
		"Window build created: bash is ready in "+home+".")
	// echo ra''n prints what its command line, on the screen, does not show
	expectTool(t, session, "send_text", map[string]any{"window": "build", "text": "echo ra''n-one\necho ra''n-two", "enter": false}, false)
	eventually(t, "text on the command line", screenOf(controller, "build", "echo ra''n-two"))
	// a moment for a line read as typed to run
	time.Sleep(300 * time.Millisecond)
	if snapshot, err := controller.Capture(context.Background(), toolsSession, "build", 0); err != nil ||
		strings.Contains(snapshot.Content, "ran-one") {
		t.Errorf("expected the text to wait on the command line, got %v:\n%s", err, snapshot.Content)
	}
}

// TestCreateWindowHeldUp guards a bash its startup files hold up: create_window waits for its prompt
// for a bounded time, then tells the window exists, and how to wait for the prompt.
func TestCreateWindowHeldUp(t *testing.T) {
	setFirstPromptWait(t, 200*time.Millisecond)
	session, _, _, home := connectTools(t, "test-ratd-heldup")
	if err := os.WriteFile(filepath.Join(home, ".bash_profile"), []byte("sleep 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	expectTool(t, session, "create_window", map[string]any{"name": "slow"}, false,
		"Window slow created in "+home+", but bash has shown no prompt yet: wait for it (wait_window) before sending text.")
	expectTool(t, session, "wait_window", map[string]any{"window": "slow", "max_seconds": 5}, false,
		"slow: bash is at its prompt, waiting for input.")
}

// TestCreateWindowExited guards a bash exiting while it starts, its window closing with it: the
// agent is told at once, rather than told a window was created that no longer exists.
func TestCreateWindowExited(t *testing.T) {
	session, _, _, home := connectTools(t, "test-ratd-exited")
	expectTool(t, session, "wait_window", map[string]any{"window": "main", "max_seconds": 5}, false, "waiting for input")
	if err := os.WriteFile(filepath.Join(home, ".bash_profile"), []byte("exit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	expectTool(t, session, "create_window", map[string]any{"name": "gone"}, true,
		"Window gone closed while bash was starting: its startup files may end it.")
}

// TestCreateWindowStopping guards that stopping ratd does not wait for a window to start: what
// agents wait for never delays the stop.
func TestCreateWindowStopping(t *testing.T) {
	requireTmux(t)
	controller, err := tmux.New("test-ratd-createstop")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = controller.StopServer(context.Background()) })
	home := testHome(t)
	if err := os.WriteFile(filepath.Join(home, ".bash_profile"), []byte("sleep 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = controller.StartServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	d, err := newDaemon(slog.New(slog.DiscardHandler), &mtls.Side{Tenant: "t"}, controller, terminalsHold, defaultReadBudget)
	if err != nil {
		t.Fatal(err)
	}
	stopping := make(chan struct{})
	close(stopping)
	d.stopping = stopping
	start := time.Now()
	expectTool(t, connectTo(t, d), "create_window", map[string]any{"name": "w"}, false, "bash has shown no prompt yet")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("expected create_window to return at once when ratd stops, took %s", elapsed)
	}
}

// TestCloseWindow guards closing windows: nothing to close is a message that creates nothing, and
// closing the last window tells a fresh main comes next. Its description tells what keeps running
// once the window is closed: an agent would otherwise take a command it detached for stopped.
func TestCloseWindow(t *testing.T) {
	session, controller, _, _ := connectTools(t, "test-ratd-close")
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == "close_window" && !strings.Contains(tool.Description, "Keeps running until you kill it: a command "+
			"detached from the window (nohup, setsid, disown), or left in the background by a script.") {
			t.Errorf("expected close_window to tell what keeps running, got %q", tool.Description)
		}
	}
	expectTool(t, session, "close_window", map[string]any{"name": "build"}, false, "No window build: nothing to close.")
	if sessions, err := controller.ListSessions(context.Background()); err != nil || slices.Contains(sessions, toolsSession) {
		t.Errorf("expected no session created, got %v, %v", sessions, err)
	}
	expectTool(t, session, "create_window", map[string]any{"name": "build"}, false)
	if text := expectTool(t, session, "close_window", map[string]any{"name": "build"}, false, "Window build closed."); strings.Contains(text, "last") {
		t.Errorf("main remains: expected no last window note, got %q", text)
	}
	expectTool(t, session, "close_window", map[string]any{"name": "build"}, false, "No window build: nothing to close.")
	expectTool(t, session, "close_window", map[string]any{"name": "main"}, false,
		"Window main closed. It was your last window: a fresh main will be there on your next call.")
}

// TestToolFailures guards the failures told to agents, and the log line of each call: tmux
// restarting, then tmux not answering in time (its server stopped by a signal), logged as a
// warning.
func TestToolFailures(t *testing.T) {
	const tenant = "test-ratd-failures"
	session, controller, logs, _ := connectTools(t, tenant)
	expectTool(t, session, "create_window", map[string]any{"name": "build"}, false)
	if !strings.Contains(logs.String(), "msg=tool session=alice remote="+toolsRemote+" tool=create_window window=build outcome=ok") {
		t.Errorf("expected the call to be logged:\n%s", logs)
	}

	timeout := toolTimeout
	toolTimeout = 500 * time.Millisecond
	t.Cleanup(func() { toolTimeout = timeout })
	out, err := exec.Command("tmux", "-L", "rat-"+tenant, "display-message", "-p", "#{pid}").Output()
	if err != nil {
		t.Fatal(err)
	}
	pid := strings.TrimSpace(string(out))
	if err = exec.Command("kill", "-STOP", pid).Run(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command("kill", "-CONT", pid).Run() })
	expectTool(t, session, "list_windows", nil, true, "The terminals did not answer in time: retrying may work.")
	if !strings.Contains(logs.String(), "level=WARN msg=tool session=alice remote="+toolsRemote+" tool=list_windows outcome=error") {
		t.Errorf("expected the timeout to be logged as a warning:\n%s", logs)
	}
	_ = exec.Command("kill", "-CONT", pid).Run()

	if err = controller.StopServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	expectTool(t, session, "close_window", map[string]any{"name": "build"}, true,
		"The terminals are restarting after a failure, and every window was lost.")
}

// TestToolsAnnotations guards the hints of the tools, set explicitly: the specification reads a
// missing destructive or open world hint as true. Only the inputs reach an open world.
func TestToolsAnnotations(t *testing.T) {
	session, _, _, _ := connectTools(t, "test-ratd-hints")
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	expected := map[string]mcp.ToolAnnotations{
		"list_windows":  {ReadOnlyHint: true, OpenWorldHint: ptr(false)},
		"create_window": {DestructiveHint: ptr(false), IdempotentHint: true, OpenWorldHint: ptr(false)},
		"close_window":  {DestructiveHint: ptr(true), IdempotentHint: true, OpenWorldHint: ptr(false)},
		"send_text":     {DestructiveHint: ptr(true), OpenWorldHint: ptr(true)},
		"send_keys":     {DestructiveHint: ptr(true), OpenWorldHint: ptr(true)},
		"read_window":   {ReadOnlyHint: true, OpenWorldHint: ptr(false)},
		"wait_window":   {ReadOnlyHint: true, OpenWorldHint: ptr(false)},
		"write_file":    {DestructiveHint: ptr(true), IdempotentHint: true, OpenWorldHint: ptr(false)},
		"read_file":     {ReadOnlyHint: true, OpenWorldHint: ptr(false)},
	}
	for _, tool := range tools.Tools {
		want, ok := expected[tool.Name]
		if !ok {
			continue
		}
		delete(expected, tool.Name)
		got := tool.Annotations
		if got == nil || got.ReadOnlyHint != want.ReadOnlyHint || got.IdempotentHint != want.IdempotentHint ||
			!equalHint(got.DestructiveHint, want.DestructiveHint) || !equalHint(got.OpenWorldHint, want.OpenWorldHint) {
			t.Errorf("%s: unexpected annotations %+v", tool.Name, got)
		}
	}
	if len(expected) > 0 {
		t.Errorf("tools missing: %v", expected)
	}
}

// ptr returns a pointer to v, for the optional fields of the tool annotations.
func ptr[T any](v T) *T {
	return &v
}

// equalHint tells whether two optional hints are equal, unset ones included.
func equalHint(a, b *bool) bool {
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}
