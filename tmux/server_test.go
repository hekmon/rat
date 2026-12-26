package tmux

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestServerLifecycle(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "lifecycle")
	if err := c.StartServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.StartServer(context.Background()); !errors.Is(err, ErrServerAlreadyStarted) {
		t.Fatalf("expected ErrServerAlreadyStarted, got %v", err)
	}
	if err := c.StopServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.StopServer(context.Background()); !errors.Is(err, ErrServerNotRunning) {
		t.Fatalf("expected ErrServerNotRunning, got %v", err)
	}
	// restart on the same controller
	if err := c.StartServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := c.StopServer(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// TestServerSocketInUse guards that StartServer refuses a socket another server answers on (another
// rat serving the same tenant): right away, as ErrServerSocketInUse naming that server, and
// leaving it untouched.
func TestServerSocketInUse(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "inuse")
	// another server already listening on our socket
	foreign := c.cmd(context.Background(), []string{"-D"})
	if err := foreign.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = c.cmd(context.Background(), []string{"kill-server"}).Run()
		_ = foreign.Wait()
	})
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	err := c.StartServer(context.Background())
	if err == nil {
		t.Fatal("expected an error")
	}
	if elapsed := time.Since(start); elapsed > serverStartTimeout/2 {
		t.Errorf("early exit detected after %s, expected the watcher to report it right away", elapsed)
	}
	if !errors.Is(err, ErrServerSocketInUse) {
		t.Errorf("expected ErrServerSocketInUse, got: %v", err)
	}
	if foreignPID := strconv.Itoa(foreign.Process.Pid); !strings.Contains(err.Error(), "pid "+foreignPID) {
		t.Errorf("expected the pid of the other server (%s) in the error, got: %v", foreignPID, err)
	}
	if !strings.Contains(err.Error(), "not a terminal") {
		t.Errorf("expected tmux stderr in the error, got: %v", err)
	}
	if c.server != nil {
		t.Error("server state not reset")
	}
	// the other server must be left untouched
	if err := c.cmd(context.Background(), []string{"display-message", "-p", "ok"}).Run(); err != nil {
		t.Errorf("foreign server affected: %v", err)
	}
}

func TestServerStartCanceled(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "canceled")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(5*time.Millisecond, cancel)
	if err := c.StartServer(ctx); err == nil {
		t.Fatal("expected an error")
	}
	if c.server != nil {
		t.Error("server state not reset")
	}
}

func TestServerExitedOnItsOwn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "exited")
	if err := c.StartServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	// StartServer notices the dead server and starts a new one
	_ = c.server.cmd.Process.Signal(syscall.SIGKILL)
	<-c.server.done
	if err := c.StartServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	// StopServer reports it was not running anymore
	_ = c.server.cmd.Process.Signal(syscall.SIGKILL)
	<-c.server.done
	if err := c.StopServer(context.Background()); !errors.Is(err, ErrServerNotRunning) {
		t.Fatalf("expected ErrServerNotRunning, got %v", err)
	}
}

// TestWaitServer guards what WaitServer reports: nil for an exit StopServer asked for, the reason
// for a server exiting on its own (killed, or kill-server typed in a terminal as an agent could),
// and that after StartServer replaces a dead server, the new one is the one waited for.
func TestWaitServer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "wait")
	ctx := context.Background()
	if err := c.WaitServer(ctx); !errors.Is(err, ErrServerNotRunning) {
		t.Fatalf("no server: expected ErrServerNotRunning, got %v", err)
	}
	// later runs event after WaitServer has started waiting
	later := func(event func() error) <-chan error {
		result := make(chan error, 1)
		go func() {
			time.Sleep(100 * time.Millisecond)
			result <- event()
		}()
		return result
	}
	for _, exit := range []struct {
		name  string
		event func() error
		check func(error) bool
	}{
		{"killed", func() error { return c.server.cmd.Process.Signal(syscall.SIGKILL) },
			func(err error) bool {
				return errors.Is(err, ErrServerNotRunning) && strings.Contains(err.Error(), "killed")
			}},
		{"kill-server typed in a terminal", func() error { _, _ = c.run(ctx, "kill-server"); return nil },
			func(err error) bool { return errors.Is(err, ErrServerNotRunning) }},
		{"stopped by StopServer", func() error { return c.StopServer(ctx) },
			func(err error) bool { return err == nil }},
	} {
		if err := c.StartServer(ctx); err != nil {
			t.Fatal(err)
		}
		short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		if err := c.WaitServer(short); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: expected the context to end first, got %v", exit.name, err)
		}
		cancel()
		eventErr := later(exit.event)
		if err := c.WaitServer(ctx); !exit.check(err) {
			t.Errorf("%s: unexpected WaitServer result %v", exit.name, err)
		}
		if err := <-eventErr; err != nil {
			t.Errorf("%s: %v", exit.name, err)
		}
	}
}

func TestServerStopTerminated(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "terminated")
	if err := c.StartServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.server.cancel() // what StopServer does when kill-server fails or the grace period is over
	<-c.server.done
	if err := c.server.forcedStopError(); !errors.Is(err, ErrServerTerminated) {
		t.Fatalf("expected ErrServerTerminated, got %v", err)
	}
}

func TestServerStopKilled(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "killed")
	if err := c.StartServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	// a frozen server can not handle kill-server nor SIGTERM: only SIGKILL gets rid of it
	_ = c.server.cmd.Process.Signal(syscall.SIGSTOP)
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := c.StopServer(ctx); !errors.Is(err, ErrServerKilled) {
		t.Fatalf("expected ErrServerKilled, got %v", err)
	}
}

// TestServerStopStuck guards that stopping a stuck server terminates it, then kills it, even with
// a context without deadline: kill-server, which a stuck server does not answer, is bounded by the
// grace period.
func TestServerStopStuck(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "stuck-stop")
	if err := c.StartServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = c.server.cmd.Process.Signal(syscall.SIGSTOP)
	stopped := make(chan error, 1)
	go func() { stopped <- c.StopServer(context.Background()) }()
	select {
	case err := <-stopped:
		if !errors.Is(err, ErrServerKilled) {
			t.Errorf("expected ErrServerKilled, got %v", err)
		}
	case <-time.After(serverStopGracePeriod + commandWaitDelay + serverKillDelay + 3*time.Second):
		t.Fatal("stopping a stuck server did not return")
	}
}

// TestServerStopExitingOnItsOwn guards that a server exiting on its own while being stopped, on a
// signal of its own (a service manager signals every process of a service at once), is reported
// as having exited on its own, not as terminated nor killed by StopServer. Here it is killed while
// kill-server waits for it, stopped.
func TestServerStopExitingOnItsOwn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "exiting-stop")
	if err := c.StartServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	pid := c.server.cmd.Process.Pid
	_ = syscall.Kill(pid, syscall.SIGSTOP)
	stopped := make(chan error, 1)
	go func() { stopped <- c.StopServer(context.Background()) }()
	pattern := c.socketName() + " .*kill-server"
	for deadline := time.Now().Add(5 * time.Second); exec.Command("pgrep", "-f", pattern).Run() != nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no kill-server client waiting for the server")
		}
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	if err := <-stopped; !errors.Is(err, ErrServerNotRunning) {
		t.Errorf("expected ErrServerNotRunning, got %v", err)
	}
}

func TestServerStartFailureStderr(t *testing.T) {
	requireTmux(t)
	t.Setenv("HOME", t.TempDir())
	// bypass New validation to make tmux fail creating its socket
	c := &Controller{tenant: "test/no/such/dir"}
	err := c.StartServer(context.Background())
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "No such file or directory") {
		t.Errorf("expected tmux stderr in the error, got: %v", err)
	}
}

// TestServerStartExitStatusZero guards that a server exiting with status 0 during its startup, as
// tmux does on SIGTERM (a service manager stopping the service while it starts), is told with
// that status, rather than with no error to wrap, and not as another server on the socket. A tmux
// wrapper exits at once in place of the server.
func TestServerStartExitStatusZero(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal("tmux is required to run the tests:", err)
	}
	wrapper := "#!/bin/sh\nfor arg; do [ \"$arg\" != -D ] || exit 0; done\nexec " + shellQuote(tmuxPath) + " \"$@\"\n"
	dir := t.TempDir()
	if err = os.WriteFile(filepath.Join(dir, "tmux"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "startexitzero")
	err = c.StartServer(context.Background())
	if err == nil || !strings.HasSuffix(err.Error(), "server exited during startup: exit status 0") {
		t.Errorf("expected the exit status told, got %v", err)
	}
}

// TestServerStartExitBeforeDeadline guards a server exiting during its startup while a probe takes
// all of the wait (a machine under load): told exiting, the cause it is, rather than not ready,
// select picking at random between the exit and the end of the wait once both came. A tmux wrapper
// exits at once in place of the server, telling it in a file, and holds the probes until they are
// killed; the wait ends once it exited, through a cancel of the context of StartServer, which ends
// it as its deadline does. Without the fix, a start told not ready half of the time: sixteen starts.
func TestServerStartExitBeforeDeadline(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal("tmux is required to run the tests:", err)
	}
	dir := t.TempDir()
	exited := filepath.Join(dir, "exited")
	wrapper := "#!/bin/sh\nfor arg; do\n\tcase $arg in\n\t-D) : > " + shellQuote(exited) + "; exit 0 ;;\n" +
		"\tdisplay-message) exec sleep 10 ;;\n\tesac\ndone\nexec " + shellQuote(tmuxPath) + " \"$@\"\n"
	if err = os.WriteFile(filepath.Join(dir, "tmux"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "exitbeforedeadline")
	for range 16 {
		if err = os.Remove(exited); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			// the wait ended once the server exited, its watcher given the time to see it
			for ctx.Err() == nil {
				if _, err := os.Stat(exited); err == nil {
					time.Sleep(100 * time.Millisecond)
					cancel()
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		err = c.StartServer(ctx)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "server exited during startup") {
			t.Fatalf("expected the exit told, got %v", err)
		}
	}
}

func TestLimitedBuffer(t *testing.T) {
	lb := &limitedBuffer{limit: 5}
	for _, p := range []string{"abc", "defgh", "ij"} {
		if n, err := lb.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", p, n, err)
		}
	}
	if got := lb.String(); got != "abcde" {
		t.Errorf("got %q, expected %q", got, "abcde")
	}
}

// TestServerIgnoresUserConfig guards that the server never loads the user tmux configuration,
// which could change its behavior (prefix, base-index, hooks, plugins...).
func TestServerIgnoresUserConfig(t *testing.T) {
	c := newTestController(t, "userconfig")
	home := t.TempDir()
	config := "set -g @rat-test loaded\nset -g history-limit 42\n"
	if err := os.WriteFile(filepath.Join(home, ".tmux.conf"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".config", "tmux"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".config", "tmux", "tmux.conf"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	if err := c.StartServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	if out, err := c.cmd(context.Background(), []string{"show-options", "-gv", "@rat-test"}).CombinedOutput(); err == nil {
		t.Errorf("user configuration loaded: @rat-test=%s", strings.TrimSpace(string(out)))
	}
}

// TestServerOptions guards the options and terminal environment rat relies on, set on top of
// the tmux defaults. The environment is the one a terminal gets, rather than what show-environment
// prints: tmux 3.4 escapes $ in it (\${…}).
func TestServerOptions(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "options")
	if err := c.StartServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	for option, expected := range map[string]string{
		"default-shell": bashPath,
		"history-limit": strconv.Itoa(serverHistoryLimit),
		"default-size":  serverDefaultSize,
		// tmux default: a global manual crashes tmux 3.3 to 3.6, windows get it one by one
		"window-size":  "latest",
		"allow-rename": "off",
		// forced off by tmux for a foreground server (-D): it survives its last session closing
		"exit-empty": "off",
	} {
		out, err := c.cmd(context.Background(), []string{"show-options", "-gv", option}).Output()
		if err != nil {
			t.Fatalf("%s: %v", option, err)
		}
		if got := strings.TrimSpace(string(out)); got != expected {
			t.Errorf("%s = %q, expected %q", option, got, expected)
		}
	}
	// a terminal writing its environment, without bash startup files (not a login shell), renamed
	// once whole
	dir := t.TempDir()
	environment, written := filepath.Join(dir, "environment"), filepath.Join(dir, "written")
	if _, err = c.run(context.Background(), "new-session", "-d", "-s", "environment",
		"env > "+shellQuote(written)+" && mv "+shellQuote(written)+" "+shellQuote(environment)); err != nil {
		t.Fatal(err)
	}
	var variables []string
	eventually(t, "environment written", func() (bool, string) {
		data, err := os.ReadFile(environment)
		variables = strings.Split(string(data), "\n")
		return err == nil, fmt.Sprint(err)
	})
	for variable, expected := range map[string]string{
		"LC_ALL":         "C.UTF-8",
		"PAGER":          "cat",
		"GIT_PAGER":      "cat",
		"MANPAGER":       "cat",
		"SYSTEMD_PAGER":  "cat",
		"PROMPT_COMMAND": promptCommand(tmuxPath),
	} {
		if !slices.Contains(variables, variable+"="+expected) {
			t.Errorf("expected %s=%s in the environment of terminals", variable, expected)
		}
	}
}

// TestServerUserBusHidden guards that the server process runs without the variables naming the user
// bus (userBusEnvironment), which terminals get all the same: tmux 3.4 and later built with systemd
// move each pane into a scope of the user manager when its server can reach that bus, out of the
// control group of rat's service, whose stop then leaves detached commands running. The variables
// are the real ones when set, for a tmux that moves panes to try (it fails then on the cgroup of
// the pane, without the fix), harmless ones otherwise. The server environment and the cgroup are
// read from /proc: Linux only, as is systemd.
func TestServerUserBusHidden(t *testing.T) {
	values := map[string]string{"DBUS_SESSION_BUS_ADDRESS": "unix:path=/nonexistent/bus", "XDG_RUNTIME_DIR": t.TempDir()}
	for _, name := range userBusEnvironment {
		if value, ok := os.LookupEnv(name); ok {
			values[name] = value
		}
		t.Setenv(name, values[name])
	}
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "userbus")
	if err := c.StartServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	// a terminal writing its environment, renamed once whole, then staying, for its cgroup
	dir := t.TempDir()
	environment, written := filepath.Join(dir, "environment"), filepath.Join(dir, "written")
	if _, err := c.run(context.Background(), "new-session", "-d", "-s", "userbus", "-n", "w",
		"env > "+shellQuote(written)+" && mv "+shellQuote(written)+" "+shellQuote(environment)+"; exec sleep 60"); err != nil {
		t.Fatal(err)
	}
	var variables []string
	eventually(t, "environment written", func() (bool, string) {
		data, err := os.ReadFile(environment)
		variables = strings.Split(string(data), "\n")
		return err == nil, fmt.Sprint(err)
	})
	for name, value := range values {
		if !slices.Contains(variables, name+"="+value) {
			t.Errorf("expected %s=%s in the environment of terminals", name, value)
		}
	}
	if runtime.GOOS != "linux" {
		return
	}
	server := strconv.Itoa(c.server.cmd.Process.Pid)
	data, err := os.ReadFile(filepath.Join("/proc", server, "environ"))
	if err != nil {
		t.Fatal(err)
	}
	for variable := range strings.SplitSeq(string(data), "\x00") {
		name, _, _ := strings.Cut(variable, "=")
		if slices.Contains(userBusEnvironment, name) {
			t.Errorf("expected no %s in the environment of the server process, got %s", name, variable)
		}
	}
	// tmux 3.4 and 3.5 move a pane once forked, from the server, its child running meanwhile
	time.Sleep(500 * time.Millisecond)
	out, err := c.run(context.Background(), "display-message", "-p", "-t", target("userbus", "w"), "#{pane_pid}")
	if err != nil {
		t.Fatal(err)
	}
	pane := strings.TrimSpace(out)
	serverGroup, err := os.ReadFile(filepath.Join("/proc", server, "cgroup"))
	if err != nil {
		t.Fatal(err)
	}
	paneGroup, err := os.ReadFile(filepath.Join("/proc", pane, "cgroup"))
	if err != nil {
		t.Fatal(err)
	}
	if string(paneGroup) != string(serverGroup) {
		t.Errorf("expected the pane in the control group of the server, %q, got %q", serverGroup, paneGroup)
	}
}

// TestServerRequiresBash guards that a missing bash is reported by StartServer,
// before any server is started, instead of failing on each new terminal.
func TestServerRequiresBash(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "nobash")
	t.Setenv("PATH", t.TempDir())
	err := c.StartServer(context.Background())
	if !errors.Is(err, exec.ErrNotFound) || !strings.Contains(err.Error(), "bash") {
		t.Fatalf("expected a missing bash error, got %v", err)
	}
	if c.server != nil {
		t.Error("server started without bash")
	}
}

// TestServerRequiresRecentBash guards that a bash older than bashMinVersion (such as the 3.2 of
// macOS) is reported by StartServer, before any server is started: pasted text would run line by
// line in its terminals.
func TestServerRequiresRecentBash(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := newTestController(t, "oldbash")
	t.Setenv("PATH", fakeBash(t, "3.2.57(1)-release (arm64-apple-darwin25)"))
	err := c.StartServer(context.Background())
	if !errors.Is(err, ErrUnsupportedBash) || !strings.Contains(err.Error(), "3.2") {
		t.Fatalf("expected ErrUnsupportedBash, got %v", err)
	}
	if c.server != nil {
		t.Error("server started with an unsupported bash")
	}
	for version, supported := range map[string]bool{
		"4.3.48(1)-release": false, "4.4.23(1)-release": true, "5.0.18(1)-release": true,
		"5.3.20(1)-release": true, "10.0.0(1)-release": true,
	} {
		dir := fakeBash(t, version)
		if err := checkBashVersion(context.Background(), filepath.Join(dir, "bash")); (err == nil) != supported {
			t.Errorf("bash %s: supported %v, got %v", version, supported, err)
		}
	}
}

// fakeBash returns a directory holding a bash that only prints version as bash --version does.
func fakeBash(t *testing.T, version string) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\necho 'GNU bash, version " + version + "'\necho 'Copyright (C) 2007 Free Software Foundation, Inc.'\n"
	if err := os.WriteFile(filepath.Join(dir, "bash"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestServerWindowSizeFixed guards that a client attaching, such as a human inspecting the
// terminals, does not resize them: neither while attached, nor once detached. This holds for the
// first window of a session as for the ones created after it, and for the windows and sessions
// created while the client is attached, to any session, which tmux creates at the size of that
// client.
func TestServerWindowSizeFixed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := startTestServer(t, "windowsize")
	ctx := context.Background()
	if err := c.NewSession(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	if err := c.NewWindow(ctx, "s", "w"); err != nil {
		t.Fatal(err)
	}
	// checkSize checks that the server holds windows (session:window), in order, each of the size
	// of terminals
	checkSize := func(when string, windows ...string) {
		t.Helper()
		out, err := c.run(ctx, "list-windows", "-a", "-F", "#{session_name}:#{window_name} #{window_width}x#{window_height}")
		if err != nil {
			t.Fatal(err)
		}
		expected := make([]string, 0, len(windows))
		for _, window := range windows {
			expected = append(expected, window+" "+serverDefaultSize)
		}
		if got := strings.TrimSpace(out); got != strings.Join(expected, "\n") {
			t.Errorf("%s: sizes are %q, expected %q", when, got, expected)
		}
	}
	checkSize("before attach", "s:"+FirstWindow, "s:w")
	// a control mode client acting as a human terminal of 100x30
	client := c.cmd(context.Background(), []string{"-C", "attach-session", "-t", "=s"})
	stdin, err := client.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = client.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(stdin, "refresh-client -C 100x30\n"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	checkSize("client attached", "s:"+FirstWindow, "s:w")
	if err = c.NewWindow(ctx, "s", "late"); err != nil {
		t.Fatal(err)
	}
	if err = c.NewSession(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	created := []string{"s:" + FirstWindow, "s:w", "s:late", "t:" + FirstWindow}
	checkSize("created while a client is attached", created...)
	if _, err = io.WriteString(stdin, "detach-client\n"); err != nil {
		t.Fatal(err)
	}
	_ = stdin.Close()
	_ = client.Wait()
	checkSize("client detached", created...)
}

// TestServerReadOnlyWindowKeys guards that a human watching read-only (attach -r), as the README
// recommends, moves between windows with the usual keys: tmux refuses a read-only client every key
// but those bound to switch-client or detach-client (see windowKeys). What the human types still
// reaches no terminal.
func TestServerReadOnlyWindowKeys(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := startTestServer(t, "readonly")
	ctx := context.Background()
	if err := c.NewSession(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	for _, window := range []string{"build", "tests"} {
		if err := c.NewWindow(ctx, "s", window); err != nil {
			t.Fatal(err)
		}
	}
	// the human: a read-only client in a terminal of its own, a window of another server, run by
	// its absolute path as the PATH of a terminal may not hold it (see promptCommand)
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	human := startTestServer(t, "readonly-human")
	if err = human.NewSession(ctx, "h"); err != nil {
		t.Fatal(err)
	}
	typeCommand(t, human, "h", FirstWindow, "env -u TMUX "+tmuxPath+" -L "+c.socketName()+" attach -r -t =s")
	eventually(t, "read-only client attached", func() (bool, string) {
		out, err := c.run(ctx, "list-clients", "-F", "#{client_flags}")
		return err == nil && strings.Contains(out, "read-only"), out
	})
	for _, step := range []struct{ key, window string }{
		{"n", "build"}, {"n", "tests"}, {"n", FirstWindow}, {"p", "tests"}, {"l", FirstWindow}, {"1", "build"},
	} {
		if err = human.SendKeys(ctx, "h", FirstWindow, "C-b", step.key); err != nil {
			t.Fatal(err)
		}
		eventually(t, "C-b "+step.key+" selecting "+step.window, func() (bool, string) {
			out, err := c.run(ctx, "display-message", "-p", "-t", "=s:", "#{window_name}")
			out = strings.TrimSpace(out)
			return err == nil && out == step.window, out
		})
	}
	typeCommand(t, human, "h", FirstWindow, "echo typed-by-human")
	time.Sleep(300 * time.Millisecond)
	for _, window := range []string{FirstWindow, "build", "tests"} {
		snapshot, err := c.Capture(ctx, "s", window, 0)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(snapshot.Content, "typed-by-human") {
			t.Errorf("%s: what the human typed reached the terminal:\n%s", window, snapshot.Content)
		}
	}
}
