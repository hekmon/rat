package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hekmon/rat/connect"
	"github.com/hekmon/rat/mtls"
)

// listenNotify plays the service manager: it listens on a socket named in NOTIFY_SOCKET, and
// returns a function returning the next state ratd sends containing part, the others being
// dropped, or "" if none comes within wait.
func listenNotify(t *testing.T) func(wait time.Duration, part string) string {
	t.Helper()
	// Not t.TempDir, named after the test: macOS limits the path of a socket to 104 bytes, which its
	// temporary directory and the name of a subtest go over.
	dir, err := os.MkdirTemp("", "rat")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "notify")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	t.Setenv("NOTIFY_SOCKET", path)
	return func(wait time.Duration, part string) string {
		t.Helper()
		if err := conn.SetReadDeadline(time.Now().Add(wait)); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 4096)
		for {
			n, err := conn.Read(buf)
			if err != nil {
				return ""
			}
			if state := string(buf[:n]); strings.Contains(state, part) {
				return state
			}
		}
	}
}

// TestRunNotifiesSystemd guards what ratd tells systemd: nothing when its startup fails, its last
// step included (listening), so that systemctl start reports the failure; ready once it serves,
// so that systemctl start returns on a ratd answering; stopping as soon as it is signaled, before
// the door closes, with the steps of the stop in the status. The terminals do not inherit the
// socket: systemd's own tools report their exit to it, which systemd drops with a warning each.
func TestRunNotifiesSystemd(t *testing.T) {
	requireTmux(t)
	testHome(t)
	next := listenNotify(t)
	// the first run takes the socket out of the environment
	socket := os.Getenv("NOTIFY_SOCKET")
	// the tenant named once: the socket of its tmux server is rat-<tenant>, which the look at the
	// environment of the terminals below reaches it by
	tenant := "test-ratd-notify"
	bundle := newBundle(t, tenant)

	err := run(context.Background(), slog.New(slog.DiscardHandler), mtls.ServerDir(bundle), defaultReadBudget,
		func() (net.Listener, error) { return nil, errors.New("address in use") })
	if err == nil {
		t.Fatal("expected the startup to fail")
	}
	if state := next(100*time.Millisecond, ""); state != "" {
		t.Errorf("expected nothing told of a failed startup, got %q", state)
	}

	t.Setenv("NOTIFY_SOCKET", socket)
	addr, logs, stop := runRatd(t, bundle)
	if state := next(15*time.Second, "READY"); state != "READY=1" {
		t.Fatalf("expected READY=1, got %q\n%s", state, logs)
	}
	environment, err := exec.Command("tmux", "-L", "rat-"+tenant, "show-environment", "-g").Output()
	if err != nil || strings.Contains(string(environment), "NOTIFY_SOCKET") || os.Getenv("NOTIFY_SOCKET") != "" {
		t.Errorf("expected NOTIFY_SOCKET out of the terminals' environment, got %v:\n%s", err, environment)
	}
	if resp, err := post(t, httpClient(t, bundle, "alice"), addr, addr, connect.Path); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("expected ratd to serve once ready, got %v, %v\n%s", resp, err, logs)
	}
	if err = stop(); err != nil {
		t.Fatal(err)
	}
	if state := next(time.Second, "STOPPING"); state != "STOPPING=1" {
		t.Errorf("expected STOPPING=1, got %q\n%s", state, logs)
	}
	for _, step := range []string{"STATUS=stopping: closing the door", "STATUS=stopping: stopping the terminals"} {
		if state := next(time.Second, "STATUS="); state != step {
			t.Errorf("expected %q, got %q", step, state)
		}
	}
}
