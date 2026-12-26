package tmux

import (
	"context"
	"errors"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/hekmon/rat/tmux/names"
)

// requireTmux fails the test if tmux is not installed: rat can not work without it,
// and a test run that tested nothing must not pass.
func requireTmux(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Fatal("tmux is required to run the tests:", err)
	}
}

// newTestController returns a controller on its own socket.
// The server is stopped (if still running) when the test ends.
//
// Every test that starts the server sets HOME to a directory of its own, and where it sets it
// decides two things. TestEveryTestStartingAServerSetsAHomeOfItsOwn sweeps the test files of the
// module for a test that sets none, a server no terminal is opened from included.
//
// Before StartServer: the server reads HOME once, there, and carries it into every terminal it
// opens, whose bash reads the startup files it finds under that home and writes the commands it
// read back into it as it exits. A test left at the home of whoever runs it is not the same test
// on two machines, and it rewrites that machine's own history file.
//
// Before or after this call: that decides when testing removes the directory, cleanups running in
// reverse order of registration. Taken before, it is removed at the stop, racing what the
// terminals write as they are hung up — nothing of rat waits for a terminal's shell, so the stop
// returning orders nothing, and a write landing between the last read of that directory and the
// removal of the directory itself makes testing report a cleanup it could not finish. Taken after
// this call, it is removed before the stop and those writes land nowhere instead — as long as it
// is the first temporary directory of the test: testing makes one directory per test and
// registers its removal at that first call, every later call being a subdirectory of it, so a
// test that took one before this call takes the race whichever way it takes its home. A shell's
// own history loses that race rarely; a second writer behind it loses it often, which is why
// TestCaptureFullScreen, where less writes after the shell, takes its home the second way.
func newTestController(t *testing.T, tenant string) *Controller {
	t.Helper()
	requireTmux(t)
	c, err := New("test-" + tenant)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.StopServer(context.Background()) })
	return c
}

// TestNewTenants guards that a tenant is the default one (empty) or follows the naming rule
// (package names), which keeps its socket in the tmux directory.
func TestNewTenants(t *testing.T) {
	for _, tenant := range []string{"", "alice", "-L"} {
		if _, err := New(tenant); err != nil {
			t.Errorf("tenant %q: %v", tenant, err)
		}
	}
	for _, tenant := range []string{"no/such/dir", "../../etc", ".."} {
		if _, err := New(tenant); !errors.Is(err, names.ErrInvalid) {
			t.Errorf("tenant %q: expected names.ErrInvalid, got %v", tenant, err)
		}
	}
}

// TestTmuxArg guards the protection of arguments ending with ';', which tmux would otherwise read
// as the end of its command.
func TestTmuxArg(t *testing.T) {
	for arg, expected := range map[string]string{
		"plain": "plain", "a;b": "a;b", ";": `\;`, ";;": `;\;`, "echo a;": `echo a\;`, `a\;`: `a\\;`,
	} {
		if got := tmuxArg(arg); got != expected {
			t.Errorf("tmuxArg(%q) = %q, expected %q", arg, got, expected)
		}
	}
}

// TestCommandStuckServer guards that a command on a server that does not answer (here stopped by
// SIGSTOP) returns once its context ends: the tmux client hands its stdout to the server, which
// keeps it open after the client is killed, until it reads its socket.
func TestCommandStuckServer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := startTestServer(t, "stuck")
	pid := c.server.cmd.Process.Pid
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	// before the server is stopped: cleanups run in reverse order
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGCONT) })
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	listed := make(chan error, 1)
	go func() {
		_, err := c.ListSessions(ctx)
		listed <- err
	}()
	select {
	case err := <-listed:
		if err == nil {
			t.Error("expected an error from a stuck server")
		}
	case <-time.After(200*time.Millisecond + commandWaitDelay + 2*time.Second):
		t.Fatal("the command did not return once its context ended")
	}
}

// TestSendTextStuckServer guards that a paste failing on a server that does not answer (here
// stopped by SIGSTOP) returns once its context ends, its cleanup included: the buffer left by the
// failed paste is deleted by a command of its own, which a stuck server would hold forever, and
// with it the server lock, which StopServer waits for.
func TestSendTextStuckServer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := startTestServer(t, "stuck-paste")
	if err := c.NewSession(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	pid := c.server.cmd.Process.Pid
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	// before the server is stopped: cleanups run in reverse order
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGCONT) })
	timeout := 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	sent := make(chan error, 1)
	go func() { sent <- c.SendText(ctx, "s", FirstWindow, "echo stuck", true) }()
	// the paste, then its cleanup, each given up on after a WaitDelay
	select {
	case err := <-sent:
		if err == nil {
			t.Error("expected an error from a stuck server")
		}
	case <-time.After(timeout + cleanupTimeout + 2*commandWaitDelay + 2*time.Second):
		t.Fatal("the paste did not return once its context ended")
	}
}

// TestCommandServerShuttingDown guards that a command whose server goes away before running it
// fails with ErrServerNotRunning, rather than succeeding empty or failing with a message: a server
// shutting down cleanly (SIGTERM) makes its clients exit with status 0 and no output, as if their
// commands succeeded, and a server killed (SIGKILL) makes them fail ("server exited
// unexpectedly"). The commands are held in flight by stopping the server first.
func TestCommandServerShuttingDown(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		t.Run(signal.String(), func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			c := startTestServer(t, "goingaway")
			ctx := context.Background()
			if err := c.NewSession(ctx, "s"); err != nil {
				t.Fatal(err)
			}
			pid := c.server.cmd.Process.Pid
			if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGCONT) })
			listed, captured := make(chan error, 1), make(chan error, 1)
			go func() {
				windows, err := c.ListWindows(ctx, "s")
				if err == nil && len(windows) == 0 {
					err = errors.New("no window, and no error")
				}
				listed <- err
			}()
			go func() {
				_, err := c.Capture(ctx, "s", FirstWindow, 0)
				captured <- err
			}()
			// both clients wait for the stopped server
			for _, command := range []string{"list-windows", "display-message"} {
				pattern := c.socketName() + " .*" + command
				for deadline := time.Now().Add(5 * time.Second); exec.Command("pgrep", "-f", pattern).Run() != nil; time.Sleep(50 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("no %s client waiting for the server", command)
					}
				}
			}
			if err := syscall.Kill(pid, signal); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(pid, syscall.SIGCONT); err != nil && signal != syscall.SIGKILL {
				t.Fatal(err)
			}
			for command, result := range map[string]chan error{"ListWindows": listed, "Capture": captured} {
				if err := <-result; !errors.Is(err, ErrServerNotRunning) {
					t.Errorf("%s: expected ErrServerNotRunning, got %v", command, err)
				}
			}
		})
	}
}
