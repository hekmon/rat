package flags

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"
)

// parse runs a command with the flags on args, and returns what they name: the target of --server
// and --bundle, or the file of --servers, by the rule of Given.
func parse(args ...string) (Target, string, error) {
	var target Target
	var file string
	cmd := &cli.Command{
		Name:  "test",
		Flags: Flags(),
		Action: func(_ context.Context, cmd *cli.Command) error {
			named, path, err := Given(cmd)
			if err != nil {
				return err
			}
			if named != nil {
				target = *named
			}
			file = path
			return nil
		},
	}
	err := cmd.Run(context.Background(), append([]string{"test"}, args...))
	return target, file, err
}

// TestFlags guards the flags naming a ratd, long and short, an IPv6 address between brackets, and
// the flag naming a file of several servers.
func TestFlags(t *testing.T) {
	for _, tc := range []struct {
		args     []string
		expected Target
		file     string
	}{
		{[]string{"--server", "host:7281", "--bundle", "dir"}, Target{"host:7281", "dir"}, ""},
		{[]string{"-s", "[::1]:7281", "-b", "dir"}, Target{"[::1]:7281", "dir"}, ""},
		{[]string{"-s", "10.0.0.1:1", "-b", "dir"}, Target{"10.0.0.1:1", "dir"}, ""},
		{[]string{"--servers", "servers.toml"}, Target{}, "servers.toml"},
	} {
		if target, file, err := parse(tc.args...); err != nil || target != tc.expected || file != tc.file {
			t.Errorf("%v: expected %+v and %q, got %+v and %q, %v", tc.args, tc.expected, tc.file, target, file, err)
		}
	}
}

// TestFlagsRefused guards the addresses refused, with the expected form in the error: no port, no
// host, a port out of range or not a number, a URL, an IPv6 address without brackets. The address
// of --server is checked whether --servers is given or not.
func TestFlagsRefused(t *testing.T) {
	for _, server := range []string{"host", ":7281", "host:0", "host:65536", "host:https", "https://host:7281", "::1:7281"} {
		if _, _, err := parse("-s", server, "-b", "dir"); err == nil || !strings.Contains(err.Error(), "expected HOST:PORT") {
			t.Errorf("%s: expected an error telling HOST:PORT, got %v", server, err)
		}
	}
	// with --servers as well: the address is checked while the flags are parsed, before the rule
	// saying which of them go together refuses the combination
	if _, _, err := parse("-s", "host", "--servers", "servers.toml"); err == nil ||
		!strings.Contains(err.Error(), "expected HOST:PORT") {
		t.Errorf("--server with --servers: expected an error telling HOST:PORT, got %v", err)
	}
	for _, args := range [][]string{{"-s", "host:7281"}, {"-b", "dir"}} {
		if _, _, err := parse(args...); err == nil {
			t.Errorf("%v: expected a missing flag error", args)
		}
	}
}

// TestFlagsOnce guards that a flag given twice is refused, rather than the last value silently
// winning: a copied command line with two servers would check another ratd than the one meant, and
// one with two files would name other servers.
func TestFlagsOnce(t *testing.T) {
	for _, args := range [][]string{{"-s", "a:1", "-s", "b:2", "-b", "dir"}, {"-s", "a:1", "-b", "one", "--bundle", "two"},
		{"--servers", "one.toml", "--servers", "two.toml"}} {
		if _, _, err := parse(args...); err == nil || !strings.Contains(err.Error(), "can't duplicate this flag") {
			t.Errorf("%v: expected the repeated flag refused, got %v", args, err)
		}
	}
}

// TestFlagsOfRat guards the flags rat and rat-tool check share: --server and --bundle with their
// aliases and usage texts, --servers with its own, each given once, none of them required to the
// command line library, which can not tell that two go together only when a third is not given.
func TestFlagsOfRat(t *testing.T) {
	expected := []struct{ name, alias, usage string }{
		{ServerFlag, "s", "the address of ratd, HOST:PORT (an IPv6 address between brackets)"},
		{BundleFlag, "b", "the client directory of a bundle, which names the session (clients/NAME, from rat-tool bundle generate)"},
		{ServersFlag, "", "the path of a file naming several servers, in place of --server and --bundle"},
	}
	ratFlags := Flags()
	if len(ratFlags) != len(expected) {
		t.Fatalf("expected %d flags, got %d", len(expected), len(ratFlags))
	}
	for i, flag := range ratFlags {
		var aliases []string
		if expected[i].alias != "" {
			aliases = []string{expected[i].alias}
		}
		stringFlag, ok := flag.(*cli.StringFlag)
		if !ok || stringFlag.Name != expected[i].name || !slices.Equal(stringFlag.Aliases, aliases) ||
			stringFlag.Usage != expected[i].usage || stringFlag.Required || !stringFlag.OnlyOnce {
			t.Errorf("expected --%s, -%s, not required, given once, %q, got %+v", expected[i].name, expected[i].alias,
				expected[i].usage, flag)
		}
	}
}

// TestFlagsTogether guards the rule saying which flags go together: --server with --bundle, or
// --servers alone, anything else refused with an error of rat's own naming the flags, before a
// file is read or a ratd reached.
func TestFlagsTogether(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		names []string
	}{
		{[]string{"--servers", "servers.toml", "--server", "a:1"}, []string{ServersFlag, ServerFlag, BundleFlag}},
		{[]string{"--servers", "servers.toml", "--bundle", "dir"}, []string{ServersFlag, ServerFlag, BundleFlag}},
		{[]string{"--servers", "servers.toml", "-s", "a:1", "-b", "dir"}, []string{ServersFlag, ServerFlag, BundleFlag}},
		{[]string{"--server", "a:1"}, []string{ServerFlag, BundleFlag}},
		{[]string{"--bundle", "dir"}, []string{ServerFlag, BundleFlag}},
		{nil, []string{ServerFlag, BundleFlag, ServersFlag}},
	} {
		_, _, err := parse(tc.args...)
		if !errors.Is(err, ErrCombination) {
			t.Errorf("%v: expected ErrCombination, got %v", tc.args, err)
			continue
		}
		for _, flag := range tc.names {
			if !strings.Contains(err.Error(), "--"+flag) {
				t.Errorf("%v: expected --%s named in %q", tc.args, flag, err)
			}
		}
	}
}
